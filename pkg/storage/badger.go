package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/badger/v4"
)

const (
	logPrefix = "log:"
)

// BadgerStorage implements log storage with Badger
type BadgerStorage struct {
	db            *badger.DB
	retentionSize int64 // in bytes
	retentionDays int
	mu            sync.RWMutex
	maintenanceMu sync.Mutex
	retention     *retentionState
	cleanupChan   chan struct{}
	doneChan      chan struct{}
	workers       sync.WaitGroup
}

// CompactionResult describes a compaction run.
type CompactionResult struct {
	Passes         int
	BeforeBytes    int64
	AfterBytes     int64
	ReclaimedBytes int64
}

// Config holds storage configuration
type Config struct {
	DBPath        string
	RetentionSize int64 // in bytes (e.g., 1GB = 1073741824)
	RetentionDays int
}

// NewBadgerStorage creates a new Badger storage instance
func NewBadgerStorage(cfg Config) (*BadgerStorage, error) {
	// Expand home directory
	dbPath := expandPath(cfg.DBPath)

	// Create directory if it doesn't exist
	if err := os.MkdirAll(dbPath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create db directory: %w", err)
	}

	// Open Badger database
	opts := retentionOptions(dbPath, cfg.RetentionSize)
	r := newRetention(cfg.RetentionSize, cfg.RetentionDays, opts, nil)
	// Opening a writable Badger store itself can allocate mmap extents.
	// Refuse an already depleted filesystem before the engine opens it.
	if err := checkStartupSpace(dbPath, r.status.ReserveBytes, availableDiskBytes); err != nil {
		return nil, err
	}

	db, err := badger.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("failed to open badger db: %w", err)
	}

	s := &BadgerStorage{
		db:            db,
		retentionSize: cfg.RetentionSize,
		retentionDays: cfg.RetentionDays,
		cleanupChan:   make(chan struct{}, 1),
		doneChan:      make(chan struct{}),
	}

	r.gc = db.RunValueLogGC
	s.retention = r
	// One bounded startup pass, then continue in background. Measurement
	// failures are observable and block admission rather than destroying data
	// or preventing the user from inspecting/cleaning an existing database.
	_ = s.enforceRetention()
	s.workers.Go(s.cleanupWorker)
	s.wakeCleanup()

	return s, nil
}

// encodedEntry preserves the existing key and JSON value format. Encoding
// before admission avoids a second serialization solely to measure write size.
type encodedEntry struct{ key, value []byte }

func encodeEntry(entry *LogEntry) (encodedEntry, error) {
	key := []byte(fmt.Sprintf("%s%d:%s", logPrefix, entry.Timestamp.UnixNano(), entry.ID))
	data, err := entry.ToJSON()
	if err != nil {
		return encodedEntry{}, fmt.Errorf("failed to serialize entry: %w", err)
	}
	return encodedEntry{key: key, value: data}, nil
}
func (e encodedEntry) bytes() int64 { return int64(len(e.key) + len(e.value) + 64) }
func (s *BadgerStorage) Store(entry *LogEntry) error {
	e, err := encodeEntry(entry)
	if err != nil {
		return err
	}
	n := e.bytes()
	if err := s.reserveWrite(n); err != nil {
		return err
	}
	err = s.db.Update(func(tx *badger.Txn) error { return tx.Set(e.key, e.value) })
	s.finishWrite(n, err == nil)
	if err != nil {
		return fmt.Errorf("failed to store entry: %w", err)
	}
	return nil
}

// Query retrieves log entries based on filters
func (s *BadgerStorage) Query(filter Filter, limit, offset int) ([]*LogEntry, int, error) {
	return s.QueryWithTimeRange(filter, nil, limit, offset)
}

// QueryWithTimeRange retrieves log entries using key-prefix seeking for time bounds.
// When tr is non-nil, iteration starts at tr.Start and stops after tr.End,
// avoiding a full scan of the log keyspace.
func (s *BadgerStorage) QueryWithTimeRange(filter Filter, tr *TimeRange, limit, offset int) ([]*LogEntry, int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var entries []*LogEntry
	total := 0
	skipped := 0

	err := s.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()

		prefix := []byte(logPrefix)

		// Seek directly to the start of the requested time range when provided.
		var seekKey []byte
		if tr != nil && !tr.Start.IsZero() {
			seekKey = []byte(fmt.Sprintf("%s%d:", logPrefix, tr.Start.UnixNano()))
		} else {
			seekKey = prefix
		}

		endNano := int64(0)
		if tr != nil && !tr.End.IsZero() {
			endNano = tr.End.UnixNano()
		}

		for it.Seek(seekKey); it.ValidForPrefix(prefix); it.Next() {
			// Early exit when entry exceeds end time.
			if endNano > 0 {
				key := string(it.Item().Key())
				parts := strings.SplitN(key[len(logPrefix):], ":", 2)
				if len(parts) >= 1 {
					var ts int64
					if _, err := fmt.Sscanf(parts[0], "%d", &ts); err == nil && ts > endNano {
						break
					}
				}
			}

			item := it.Item()
			err := item.Value(func(val []byte) error {
				entry, err := FromJSON(val)
				if err != nil {
					return nil // Skip invalid entries
				}

				// Apply filter
				if !filter.Match(entry) {
					return nil
				}

				total++

				// Handle pagination
				if skipped < offset {
					skipped++
					return nil
				}

				if len(entries) < limit {
					entries = append(entries, entry)
				}

				return nil
			})
			if err != nil {
				return err
			}
		}

		return nil
	})

	return entries, total, err
}
func (s *BadgerStorage) GetStats() (Stats, error) {
	// Copy DB pointer under lock, then release so stats scan doesn't block writers.
	s.mu.RLock()
	db := s.db
	s.mu.RUnlock()

	stats := Stats{
		Levels: make(map[string]int),
	}

	// Count total logs and by level from primary log entries
	err := db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()

		prefix := []byte(logPrefix)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			stats.TotalLogs++
			err := it.Item().Value(func(val []byte) error {
				entry, err := FromJSON(val)
				if err != nil {
					return nil // skip invalid entries
				}
				level := entry.Level
				if level == "" {
					level = "Unknown"
				}
				stats.Levels[level]++
				return nil
			})
			if err != nil {
				return err
			}
		}

		return nil
	})

	if err != nil {
		return stats, err
	}

	// Get DB size
	lsm, vlog := s.db.Size()
	stats.DBSizeMB = float64(lsm+vlog) / (1024 * 1024)
	stats.Retention = s.RetentionStatus()

	return stats, nil
}

// GetOldestNewest returns the oldest and newest timestamps in the database
func (s *BadgerStorage) GetOldestNewest() (oldest, newest time.Time, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	err = s.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()

		prefix := []byte(logPrefix)

		// Get oldest (first entry)
		it.Seek(prefix)
		if it.ValidForPrefix(prefix) {
			err := it.Item().Value(func(val []byte) error {
				entry, err := FromJSON(val)
				if err != nil {
					return err
				}
				oldest = entry.Timestamp
				return nil
			})
			if err != nil {
				return err
			}
		}

		// Get newest (last entry)
		opts.Reverse = true
		it2 := txn.NewIterator(opts)
		defer it2.Close()

		// Seek to the end of the log prefix
		it2.Seek(append(prefix, 0xFF))
		if it2.ValidForPrefix(prefix) {
			err := it2.Item().Value(func(val []byte) error {
				entry, err := FromJSON(val)
				if err != nil {
					return err
				}
				newest = entry.Timestamp
				return nil
			})
			if err != nil {
				return err
			}
		}

		return nil
	})

	return oldest, newest, err
}

// deleteMatching scans and removes bounded batches under the maintenance
// mutex. Ordinary queries and ingestion use Badger's own transactions.
func (s *BadgerStorage) deleteMatching(match func(*badger.Item) (bool, error)) (int, error) {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	var cursor []byte
	count := 0
	for {
		var keys []retentionKey
		var matchErr error
		next, more, err := s.scanChunk(cursor, func(item *badger.Item) bool {
			ok, e := match(item)
			if e != nil {
				matchErr = e
				return false
			}
			if ok {
				keys = append(keys, retentionKey{key: item.KeyCopy(nil)})
			}
			return len(keys) < deleteLimit
		})
		if err != nil {
			return count, err
		}
		if matchErr != nil {
			return count, matchErr
		}
		c, b, err := s.deleteKeys(keys)
		count += c
		s.retention.debt += b
		if b > 0 {
			s.retention.resetSizeScan()
		}
		if err != nil {
			return count, err
		}
		if !more {
			return count, nil
		}
		cursor = next
	}
}

func (s *BadgerStorage) DeleteAll() (int, error) {
	return s.deleteMatching(func(*badger.Item) (bool, error) { return true, nil })
}

func (s *BadgerStorage) DeleteByLevel(level string) (int, error) {
	return s.deleteMatching(func(item *badger.Item) (matched bool, err error) {
		err = item.Value(func(val []byte) error {
			entry, e := FromJSON(val)
			if e == nil {
				matched = entry.Level == level
			}
			return nil
		})
		return
	})
}

func (s *BadgerStorage) DeleteOlderThan(cutoff time.Time) (int, error) {
	n := cutoff.UnixNano()
	return s.deleteMatching(func(item *badger.Item) (bool, error) {
		ts, ok := timestampFromLogKey(item.Key())
		return ok && ts < n, nil
	})
}

// CompactDatabase runs garbage collection to reclaim disk space
func (s *BadgerStorage) CompactDatabase() error {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	return s.db.RunValueLogGC(0.5)
}

// CompactDatabaseFully runs value-log GC until there is nothing left to rewrite.
func (s *BadgerStorage) CompactDatabaseFully() (CompactionResult, error) {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()

	var res CompactionResult
	lsmBefore, vlogBefore := s.db.Size()
	res.BeforeBytes = lsmBefore + vlogBefore

	for {
		err := s.db.RunValueLogGC(0.5)
		if err == nil {
			res.Passes++
			continue
		}
		if errors.Is(err, badger.ErrNoRewrite) {
			break
		}
		lsmNow, vlogNow := s.db.Size()
		res.AfterBytes = lsmNow + vlogNow
		if res.AfterBytes < res.BeforeBytes {
			res.ReclaimedBytes = res.BeforeBytes - res.AfterBytes
		}
		return res, err
	}

	lsmAfter, vlogAfter := s.db.Size()
	res.AfterBytes = lsmAfter + vlogAfter
	if res.AfterBytes < res.BeforeBytes {
		res.ReclaimedBytes = res.BeforeBytes - res.AfterBytes
	}

	return res, nil
}

// GetDBPath returns the database path
func (s *BadgerStorage) GetDBPath() string {
	return s.db.Opts().Dir
}

// Close closes the database
func (s *BadgerStorage) Close() error {
	close(s.doneChan)
	s.workers.Wait()
	return s.db.Close()
}

// Sync syncs the database to disk
func (s *BadgerStorage) Sync() error {
	return s.db.Sync()
}

// Stats represents storage statistics
type Stats struct {
	TotalLogs int             `json:"total_logs"`
	DBSizeMB  float64         `json:"db_size_mb"`
	Levels    map[string]int  `json:"levels"`
	Retention RetentionStatus `json:"retention"`
}

// Filter represents a query filter
type Filter interface {
	Match(entry *LogEntry) bool
}

// expandPath expands ~ to home directory
func expandPath(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// AllFilter matches all entries
type AllFilter struct{}

func (f AllFilter) Match(entry *LogEntry) bool {
	return true
}

// LevelFilter matches entries by level
type LevelFilter struct {
	Level string
}

func (f LevelFilter) Match(entry *LogEntry) bool {
	return entry.Level == f.Level
}

// Scan iterates over all log entries
func (s *BadgerStorage) Scan(callback func(*LogEntry) error) error {
	return s.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()

		prefix := []byte(logPrefix)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()
			err := item.Value(func(val []byte) error {
				entry, err := FromJSON(val)
				if err != nil {
					return nil // Skip invalid entries
				}
				return callback(entry)
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// GetFields returns distinct field names and their top values from stored log entries.
// start and end are optional; zero values mean no bound.
func (s *BadgerStorage) GetFields(start, end time.Time) ([]FieldInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	const maxTopValues = 10

	// fieldValues maps field name → value → count
	fieldValues := make(map[string]map[string]int)

	// Initialize built-in fields so they always appear in the result.
	for _, b := range []string{"level", "message", "timestamp"} {
		fieldValues[b] = make(map[string]int)
	}

	err := s.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()

		prefix := []byte(logPrefix)

		// Seek directly to the start of the requested time range when provided.
		// Keys are "log:{timestamp_nano}:{id}" in ascending order; nanosecond
		// timestamps since 2001 are always 19 digits, so lexicographic order
		// matches chronological order.
		var seekKey []byte
		if !start.IsZero() {
			seekKey = []byte(fmt.Sprintf("%s%d:", logPrefix, start.UnixNano()))
		} else {
			seekKey = prefix
		}

		endNano := int64(0)
		if !end.IsZero() {
			endNano = end.UnixNano()
		}

		for it.Seek(seekKey); it.ValidForPrefix(prefix); it.Next() {
			// Early exit when entry exceeds end time.
			if endNano > 0 {
				key := string(it.Item().Key())
				parts := strings.SplitN(key[len(logPrefix):], ":", 2)
				if len(parts) >= 1 {
					var ts int64
					fmt.Sscanf(parts[0], "%d", &ts)
					if ts > endNano {
						break
					}
				}
			}

			err := it.Item().Value(func(val []byte) error {
				entry, err := FromJSON(val)
				if err != nil {
					return nil // skip
				}
				// Built-in field values
				if entry.Level != "" {
					fieldValues["level"][entry.Level]++
				}
				// Dynamic fields
				for k, v := range entry.QueryFields() {
					if fieldValues[k] == nil {
						fieldValues[k] = make(map[string]int)
					}
					// Byte offsets are high-cardinality. Advertise their names
					// without accumulating a value for every record in storage.
					if k != "@source.offset" && k != "@source.end" {
						fieldValues[k][fmt.Sprintf("%v", v)]++
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("get fields: %w", err)
	}

	// Build result slice.
	result := make([]FieldInfo, 0, len(fieldValues))
	for name, valCounts := range fieldValues {
		result = append(result, FieldInfo{
			Name:      name,
			Type:      "string",
			TopValues: topN(valCounts, maxTopValues),
		})
	}

	return result, nil
}

// topN returns up to n keys from counts, ordered by descending count.
func topN(counts map[string]int, n int) []string {
	type kv struct {
		key   string
		count int
	}
	items := make([]kv, 0, len(counts))
	for k, c := range counts {
		items = append(items, kv{k, c})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].count > items[j].count })
	result := make([]string, 0, n)
	for i, item := range items {
		if i >= n {
			break
		}
		result = append(result, item.key)
	}
	return result
}

// Subscribe creates a channel for real-time log updates
func (s *BadgerStorage) Subscribe(filter Filter) (<-chan *LogEntry, func()) {
	ch := make(chan *LogEntry, 100)
	done := make(chan struct{})

	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		defer close(ch)

		lastCheck := time.Now()

		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				// Query for new entries since last check
				now := time.Now()
				err := s.db.View(func(txn *badger.Txn) error {
					opts := badger.DefaultIteratorOptions
					opts.Reverse = true
					it := txn.NewIterator(opts)
					defer it.Close()

					// Start from newest
					prefix := []byte(logPrefix)
					for it.Seek(append(prefix, 0xFF)); it.ValidForPrefix(prefix); it.Next() {
						item := it.Item()
						err := item.Value(func(val []byte) error {
							entry, err := FromJSON(val)
							if err != nil {
								return nil
							}

							// Only send entries newer than last check
							if entry.Timestamp.After(lastCheck) && filter.Match(entry) {
								select {
								case ch <- entry:
								default:
									// Channel full, skip
								}
							}

							return nil
						})
						if err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					// Log error but continue
				}
				lastCheck = now
			}
		}
	}()

	cancel := func() {
		close(done)
	}

	return ch, cancel
}
