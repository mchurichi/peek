package storage

import (
	"bytes"
	"container/heap"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/dgraph-io/badger/v4"
)

const (
	mib               = int64(1 << 20)
	retentionTick     = time.Second
	minSampleInterval = 100 * time.Millisecond
	ageInterval       = 5 * time.Second
	maintenanceYield  = 40 * time.Millisecond
	scanLimit         = 4096
	deleteLimit       = 256
	deleteKeyBytes    = 64 << 10
)

var ErrStoragePressure = errors.New("storage pressure: write not committed")

type diskUsage struct{ allocated, apparent, available, largestVlog int64 }

// RetentionStatus separates measured filesystem allocation from Badger's
// cached LSM/value-log estimate. The high-water mark gates admission; it is
// not a hard filesystem quota because background compaction can allocate.
type RetentionStatus struct {
	TargetBytes           int64     `json:"target_bytes"`
	AgeDays               int       `json:"age_days"`
	PhysicalBytes         int64     `json:"physical_bytes"`
	ApparentBytes         int64     `json:"apparent_bytes"`
	FreeBytes             int64     `json:"free_bytes"`
	LargestVlogBytes      int64     `json:"largest_vlog_bytes"`
	AdmissionHighBytes    int64     `json:"admission_high_bytes"`
	ResumeBytes           int64     `json:"resume_bytes"`
	ReserveBytes          int64     `json:"reserve_bytes"`
	PendingReclaimBytes   int64     `json:"pending_reclaim_bytes"`
	EstimatedLiveLogBytes int64     `json:"estimated_live_log_bytes"`
	Pressure              bool      `json:"pressure"`
	Reason                string    `json:"reason,omitempty"`
	LastSample            time.Time `json:"last_sample"`
	MeasurementError      string    `json:"measurement_error,omitempty"`
	CleanupError          string    `json:"cleanup_error,omitempty"`
	GCError               string    `json:"gc_error,omitempty"`
	GCState               string    `json:"gc_state"`
}

type retentionState struct {
	mu                                                           sync.Mutex
	status                                                       RetentionStatus
	committed, sampledCommitted, pending, notifyAt               int64
	notifyEvery                                                  int64
	maintenancePending, maintenanceCommitted, sampledMaintenance int64
	deleteBudget, gcBudget                                       int64
	// Below is owned by maintenanceMu, never held by queries or writes.
	probe                   func(string) (diskUsage, error)
	gc                      func(float64) error
	ageCursor, sizeCursor   []byte
	ageCutoff               int64
	nextAge, nextGC, lastGC time.Time
	gcBackoff               time.Duration
	debt, previousPhysical  int64
	sizeKeys                oldestHeap
	sizeLiveBytes           int64
	sizeScannedCommit       int64
	sizeScanStartCommit     int64
	sizeScanComplete        bool
}

// Smaller Badger segments reduce active mmap/log and compaction overhead for
// small configured budgets. A minimum 8 MiB table preserves the existing
// maximum file-record/checkpoint transaction budget; route large values
// through native Badger value pointers on smaller tables.
func retentionOptions(path string, target int64) badger.Options {
	opts := badger.DefaultOptions(path).WithLogger(nil).WithSyncWrites(true)
	// NTFS expands mmap file length into allocated extents. Even with size
	// trimming disabled, bound value-log segments so the free-space reserve
	// can cover the next rewrite/rotation; the setting still disables eviction.
	if runtime.GOOS == "windows" {
		opts = opts.WithValueLogFileSize(64 * mib)
	}
	if target > 0 {
		opts = opts.WithMemTableSize(max(8*mib, min(opts.MemTableSize, target/4))).
			WithValueLogFileSize(max(4*mib, min(64*mib, target/4))).
			WithBaseLevelSize(max(2*mib, min(opts.BaseLevelSize, target/2)))
		if opts.MemTableSize < 32*mib {
			opts = opts.WithValueThreshold(128 << 10).WithNumLevelZeroTables(2).WithNumLevelZeroTablesStall(4)
		}
	}
	return opts
}

func newRetention(target int64, days int, opts badger.Options, gc func(float64) error) *retentionState {
	overhead := max(16*mib, 2*opts.MemTableSize+min(opts.ValueLogFileSize, 64*mib))
	reserve := max(64*mib, 2*opts.MemTableSize+2*min(opts.ValueLogFileSize, 64*mib))
	if runtime.GOOS == "windows" {
		// Badger maps twice the configured segment size on Windows. NTFS
		// can allocate all of that space up front, even on empty stores.
		// Allow the active and next rotating memtable/value-log extents.
		overhead = max(overhead, 4*opts.MemTableSize+4*opts.ValueLogFileSize)
		reserve = max(reserve, overhead)
	}
	high, resume := int64(0), int64(0)
	if target > 0 {
		high = min(target, math.MaxInt64-overhead) + overhead
		resume = high - max(mib, overhead/8)
	}
	notify := int64(4 * mib)
	if target > 0 {
		notify = max(256<<10, min(4*mib, target/8))
	}
	deleteBudget, gcBudget := mib, mib
	if runtime.GOOS == "windows" {
		deleteBudget = 2*opts.MemTableSize + mib
		gcBudget = 2*opts.ValueLogFileSize + mib
	}
	return &retentionState{deleteBudget: deleteBudget, gcBudget: gcBudget, status: RetentionStatus{TargetBytes: target, AgeDays: days, AdmissionHighBytes: high,
		ResumeBytes: resume, ReserveBytes: reserve, GCState: "waiting"},
		notifyEvery: notify, probe: measureDisk, gc: gc}
}

// A writable Badger open can allocate before the worker exists. This preflight
// cannot reserve disk space against other processes, but refuses a known
// depleted filesystem rather than allocating into it.
func checkStartupSpace(path string, reserve int64, probe func(string) (int64, error)) error {
	free, err := probe(path)
	if err != nil {
		return fmt.Errorf("%w: cannot measure free space before database open: %v", ErrStoragePressure, err)
	}
	if free < reserve {
		return fmt.Errorf("%w: database open requires free-space reserve of %d bytes (available %d); free disk space and retry", ErrStoragePressure, reserve, free)
	}
	return nil
}

// No recursive walks or per-record filesystem calls. Badger uses a flat data
// directory. Concurrent compaction can remove a file during sampling.
func measureDisk(path string) (diskUsage, error) {
	var usage diskUsage
	dir, err := os.Open(path)
	if err != nil {
		return usage, err
	}
	defer dir.Close()
	for {
		files, readErr := dir.ReadDir(128)
		for _, file := range files {
			if file.IsDir() {
				continue
			}
			info, err := file.Info()
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return usage, err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			n, err := allocatedFileBytes(filepath.Join(path, file.Name()), info)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return usage, err
			}
			usage.allocated += n
			usage.apparent += info.Size()
			if filepath.Ext(file.Name()) == ".vlog" {
				usage.largestVlog = max(usage.largestVlog, n)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return usage, readErr
		}
	}
	usage.available, err = availableDiskBytes(path)
	return usage, err
}

func (s *BadgerStorage) RetentionStatus() RetentionStatus {
	r := s.retention
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

func (r *retentionState) setPressure(why string) {
	old := r.status.Reason
	r.status.Pressure = why != ""
	r.status.Reason = why
	if old != why {
		if why != "" {
			log.Printf("Storage paused: %s (writes not committed; retrying inputs)", why)
		} else if old != "" {
			log.Print("Storage pressure cleared; writes can resume")
		}
	}
}

// Estimate new write bytes from the already serialized record(s) before
// acknowledging the transaction. Include key/timestamp/WAL framing slack.
// Sampling doesn't hold this lock; conservatively count commits made while a
// directory scan runs and all outstanding reservations.
func (r *retentionState) admissionReason(extra int64) string {
	if r.status.MeasurementError != "" {
		return "disk measurement unavailable: " + r.status.MeasurementError
	}
	delta := r.committed - r.sampledCommitted + r.pending + extra
	if delta+r.maintenancePending+r.maintenanceCommitted-r.sampledMaintenance+r.status.ReserveBytes > r.status.FreeBytes {
		return "filesystem free-space reserve"
	}
	high := r.status.AdmissionHighBytes
	if r.status.Pressure {
		high = r.status.ResumeBytes
	}
	if high > 0 && r.status.PhysicalBytes+delta > high {
		return "database allocation above admission watermark"
	}
	return ""
}

func (s *BadgerStorage) reserveWrite(n int64) error {
	r := s.retention
	r.mu.Lock()
	why := r.admissionReason(n)
	r.setPressure(why)
	if why != "" {
		r.mu.Unlock()
		s.wakeCleanup()
		return fmt.Errorf("%w: %s", ErrStoragePressure, why)
	}
	r.pending += n
	r.mu.Unlock()
	return nil
}

func (s *BadgerStorage) finishWrite(n int64, committed bool) {
	r := s.retention
	r.mu.Lock()
	r.pending -= n
	wake := false
	if committed {
		r.committed += n
		if r.committed >= r.notifyAt {
			r.notifyAt = r.committed + r.notifyEvery
			wake = true
		}
	}
	r.mu.Unlock()
	if wake {
		s.wakeCleanup()
	}
}

// Maintenance can allocate tombstones, a rotating WAL or rewritten values.
// Reserve those bytes against the same free-space ledger as incoming writes;
// do not apply the size watermark to cleanup itself or it could never reclaim.
// Charge attempted allocations until a fresh sample, even if an operation fails.
func (s *BadgerStorage) reserveMaintenance(n int64) error {
	r := s.retention
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status.MeasurementError != "" {
		return fmt.Errorf("%w: maintenance disk measurement unavailable: %s", ErrStoragePressure, r.status.MeasurementError)
	}
	used := r.pending + r.committed - r.sampledCommitted + r.maintenancePending + r.maintenanceCommitted - r.sampledMaintenance
	if used+n+r.status.ReserveBytes > r.status.FreeBytes {
		return fmt.Errorf("%w: filesystem reserve for maintenance", ErrStoragePressure)
	}
	r.maintenancePending += n
	return nil
}

func (s *BadgerStorage) finishMaintenance(n int64, attemptedAllocation bool) {
	r := s.retention
	r.mu.Lock()
	r.maintenancePending -= n
	if attemptedAllocation {
		r.maintenanceCommitted += n
	}
	r.mu.Unlock()
}

// Called under maintenanceMu by automatic and explicit cleanup. Disk scans
// remain throttled; outstanding reservations bridge the interval.
func (s *BadgerStorage) guardedGC() error {
	if err := s.sampleDisk(time.Now(), false); err != nil {
		return err
	}
	n := max(s.retention.gcBudget, s.RetentionStatus().LargestVlogBytes)
	if err := s.reserveMaintenance(n); err != nil {
		return err
	}
	err := s.retention.gc(0.5)
	s.finishMaintenance(n, !errors.Is(err, badger.ErrNoRewrite))
	return err
}

func (s *BadgerStorage) wakeCleanup() {
	select {
	case s.cleanupChan <- struct{}{}:
	default:
	}
}

func (s *BadgerStorage) sampleDisk(now time.Time, force bool) error {
	r := s.retention
	r.mu.Lock()
	if !force && now.Sub(r.status.LastSample) < minSampleInterval {
		message := r.status.MeasurementError
		r.mu.Unlock()
		if message != "" {
			return errors.New(message)
		}
		return nil
	}
	startCommit := r.committed
	startMaintenance := r.maintenanceCommitted
	r.mu.Unlock()
	u, err := r.probe(s.GetDBPath())
	if err == nil {
		if reclaimed := r.previousPhysical - u.allocated; reclaimed > 0 {
			r.debt = max(0, r.debt-reclaimed)
		}
		r.previousPhysical = u.allocated
		// Once below target there's no observed excess awaiting reclamation.
		if s.retentionSize <= 0 || u.allocated <= s.retentionSize {
			r.debt = 0
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.LastSample = now
	r.status.TargetBytes = s.retentionSize
	r.status.AgeDays = s.retentionDays
	r.status.PendingReclaimBytes = r.debt
	if err != nil {
		r.status.MeasurementError = err.Error()
		r.setPressure(r.admissionReason(0))
		return err
	}
	r.status.MeasurementError = ""
	r.status.PhysicalBytes = u.allocated
	r.status.ApparentBytes = u.apparent
	r.status.FreeBytes = u.available
	r.status.LargestVlogBytes = u.largestVlog
	r.sampledCommitted = startCommit
	r.sampledMaintenance = startMaintenance
	r.setPressure(r.admissionReason(0))
	return nil
}

type retentionKey struct {
	key  []byte
	at   int64
	size int64
}

func lessKey(a, b retentionKey) bool {
	if a.at != b.at {
		return a.at < b.at
	}
	return bytes.Compare(a.key, b.key) < 0
}

type oldestHeap []retentionKey

func (h oldestHeap) Len() int { return len(h) }

// Max-heap retains just the oldest bounded candidate set.
func (h oldestHeap) Less(i, j int) bool { return lessKey(h[j], h[i]) }
func (h oldestHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *oldestHeap) Push(v any)        { *h = append(*h, v.(retentionKey)) }
func (h *oldestHeap) Pop() any {
	a := *h
	v := a[len(a)-1]
	a[len(a)-1] = retentionKey{}
	*h = a[:len(a)-1]
	return v
}

func timestampFromLogKey(key []byte) (int64, bool) {
	if !bytes.HasPrefix(key, []byte(logPrefix)) {
		return 0, false
	}
	part := key[len(logPrefix):]
	idx := bytes.IndexByte(part, ':')
	if idx <= 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(string(part[:idx]), 10, 64)
	return n, err == nil
}

// Scan a bounded chunk, resuming strictly after the prior key. No long
// application lock or unbounded key collection. Persisted numeric timestamps
// (including pre-epoch and varying-width keys) are compared explicitly.
func (s *BadgerStorage) scanChunk(cursor []byte, visit func(*badger.Item) bool) (next []byte, more bool, err error) {
	err = s.db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		prefix := []byte(logPrefix)
		if cursor == nil {
			it.Seek(prefix)
		} else {
			it.Seek(cursor)
			if it.Valid() && bytes.Equal(it.Item().Key(), cursor) {
				it.Next()
			}
		}
		for i := 0; it.ValidForPrefix(prefix); i++ {
			item := it.Item()
			next = item.KeyCopy(next[:0])
			keep := visit(item)
			if !keep || i+1 >= scanLimit {
				it.Next()
				more = it.ValidForPrefix(prefix)
				break
			}
			it.Next()
		}
		return nil
	})
	if !more {
		next = nil
	}
	return
}

// One bounded delete transaction at a time, independent of readers. Check
// present keys inside the write transaction to avoid charging missing keys.
func (s *BadgerStorage) deleteKeys(keys []retentionKey) (count int, removed int64, err error) {
	for len(keys) > 0 {
		n, bytes := 0, 0
		for n < len(keys) && n < deleteLimit {
			k := len(keys[n].key)
			if n > 0 && bytes+k > deleteKeyBytes {
				break
			}
			bytes += k
			n++
		}
		if err = s.sampleDisk(time.Now(), false); err != nil {
			return count, removed, err
		}
		budget := s.retention.deleteBudget
		if err = s.reserveMaintenance(budget); err != nil {
			return count, removed, err
		}
		var c int
		var b int64
		err = s.db.Update(func(tx *badger.Txn) error {
			for _, k := range keys[:n] {
				item, e := tx.Get(k.key)
				if errors.Is(e, badger.ErrKeyNotFound) {
					continue
				}
				if e != nil {
					return e
				}
				b += item.EstimatedSize()
				if e = tx.Delete(k.key); e != nil {
					return e
				}
				c++
			}
			return nil
		})
		s.finishMaintenance(budget, true)
		if err != nil {
			return count, removed, err
		}
		count += c
		removed += b
		keys = keys[n:]
	}
	return
}

func (s *BadgerStorage) ageStep(now time.Time, force bool) (bool, error) {
	r := s.retention
	if s.retentionDays <= 0 {
		r.ageCursor = nil
		return false, nil
	}
	if r.ageCursor == nil {
		if !force && now.Before(r.nextAge) {
			return false, nil
		}
		r.ageCutoff = now.AddDate(0, 0, -s.retentionDays).UnixNano()
	}
	var keys []retentionKey
	next, more, err := s.scanChunk(r.ageCursor, func(item *badger.Item) bool {
		ts, ok := timestampFromLogKey(item.Key())
		if ok && ts < r.ageCutoff {
			keys = append(keys, retentionKey{key: item.KeyCopy(nil), at: ts})
		}
		return len(keys) < deleteLimit
	})
	if err != nil {
		return false, err
	}
	_, removed, err := s.deleteKeys(keys)
	r.debt += removed
	if removed > 0 {
		r.resetSizeScan()
	}
	if err != nil {
		return false, err
	}
	r.ageCursor = next
	if !more {
		r.nextAge = now.Add(ageInterval)
	}
	return more, nil
}

func (s *BadgerStorage) collectOldestStep(cursor []byte, keys *oldestHeap, live *int64) ([]byte, bool, error) {
	return s.scanChunk(cursor, func(item *badger.Item) bool {
		ts, ok := timestampFromLogKey(item.Key())
		if !ok {
			return true
		}
		k := retentionKey{key: item.Key(), at: ts, size: item.EstimatedSize()}
		if live != nil {
			*live += k.size
		}
		if keys.Len() < deleteLimit {
			k.key = item.KeyCopy(nil)
			heap.Push(keys, k)
		} else if lessKey(k, (*keys)[0]) {
			k.key = item.KeyCopy(nil)
			(*keys)[0] = k
			heap.Fix(keys, 0)
		}
		return true
	})
}

func (s *BadgerStorage) evictCandidates(keys oldestHeap, target int64) (int64, error) {
	sort.Slice(keys, func(i, j int) bool { return lessKey(keys[i], keys[j]) })
	n := 0
	var planned int64
	for n < len(keys) && planned < target {
		planned += keys[n].size
		n++
	}
	_, removed, err := s.deleteKeys(keys[:n])
	return removed, err
}

func (r *retentionState) resetSizeScan() {
	r.sizeCursor = nil
	r.sizeKeys = nil
	r.sizeLiveBytes = 0
	r.sizeScanComplete = false
}

// Physical excess triggers size retention, not raw/uncompressed bytes alone.
// The bounded full scan both selects the oldest keys and estimates *live*
// values. Never trim repeatedly below the target's live value estimate merely
// because tombstones, active WAL or compaction duplicates still consume disk.
// This is a conservative eviction floor, not a second independent size cap.
func (s *BadgerStorage) sizeStep() (bool, error) {
	r := s.retention
	physical := s.RetentionStatus().PhysicalBytes
	if s.retentionSize <= 0 || physical <= s.retentionSize {
		r.resetSizeScan()
		return false, nil
	}
	excess := physical - s.retentionSize
	target := excess + min(excess/5, s.retentionSize/10) - r.debt
	if target <= 0 {
		r.resetSizeScan()
		return false, nil
	}
	r.mu.Lock()
	committed := r.committed
	r.mu.Unlock()
	if r.sizeCursor == nil {
		if r.sizeScanComplete && r.sizeScannedCommit == committed {
			return false, nil
		}
		r.sizeScanStartCommit = committed
		r.sizeLiveBytes = 0
	}
	next, more, err := s.collectOldestStep(r.sizeCursor, &r.sizeKeys, &r.sizeLiveBytes)
	if err != nil {
		r.resetSizeScan()
		return false, err
	}
	r.sizeCursor = next
	if more {
		return true, nil
	}
	live := r.sizeLiveBytes
	r.sizeScannedCommit = r.sizeScanStartCommit
	r.sizeScanComplete = true
	r.mu.Lock()
	r.status.EstimatedLiveLogBytes = live
	r.mu.Unlock()
	// Ignore apparent excess from transient engine overhead once the
	// approximate live log footprint is already within the user's target.
	target = min(target, live-s.retentionSize)
	if target <= 0 {
		r.sizeKeys = nil
		return false, nil
	}
	removed, err := s.evictCandidates(r.sizeKeys, target)
	r.sizeKeys = nil
	r.debt += removed
	r.mu.Lock()
	r.status.EstimatedLiveLogBytes = max(0, live-removed)
	r.mu.Unlock()
	if removed > 0 {
		r.sizeScanComplete = false
	}
	return removed > 0 && removed < target, err
}

// Retained for internal tests; all key selection and transactions are bounded.
func (s *BadgerStorage) deleteOldestEntries(targetBytes int) error {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	var cursor []byte
	var keys oldestHeap
	for {
		next, more, err := s.collectOldestStep(cursor, &keys, nil)
		if err != nil {
			return err
		}
		if !more {
			break
		}
		cursor = next
	}
	removed, err := s.evictCandidates(keys, int64(targetBytes))
	s.retention.debt += removed
	if removed > 0 {
		s.retention.resetSizeScan()
	}
	return err
}

func (s *BadgerStorage) runGC(now time.Time) {
	r := s.retention
	status := s.RetentionStatus()
	if now.Before(r.nextGC) && !(r.gcBackoff == 0 && (status.Pressure || r.debt > 0) && now.Sub(r.lastGC) >= 5*time.Second) {
		return
	}
	r.lastGC = now
	err := s.guardedGC()
	if errors.Is(err, ErrStoragePressure) {
		r.mu.Lock()
		r.status.GCState = "waiting for free-space reserve"
		r.mu.Unlock()
		r.nextGC = now.Add(5 * time.Second)
		return
	}
	state, reason := "rewritten", ""
	wait := 5 * time.Second
	if errors.Is(err, badger.ErrNoRewrite) {
		state = "nothing eligible"
		r.gcBackoff = 0
		if !s.RetentionStatus().Pressure && r.debt == 0 {
			wait = 30 * time.Second
		}
	} else if err != nil {
		state = "retrying"
		reason = err.Error()
		r.gcBackoff = max(5*time.Second, min(time.Minute, 2*r.gcBackoff))
		wait = r.gcBackoff
	} else {
		r.gcBackoff = 0
	}
	r.nextGC = now.Add(wait)
	r.mu.Lock()
	if reason != "" && r.status.GCError != reason {
		log.Printf("Storage value-log GC: %v", err)
	}
	r.status.GCState = state
	r.status.GCError = reason
	r.mu.Unlock()
}

func (s *BadgerStorage) maintenancePass(forceAge bool) (bool, error) {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	now := time.Now()
	diskErr := s.sampleDisk(now, forceAge)
	var ageMore, sizeMore bool
	var ageErr, sizeErr error
	// Individual tombstone batches and GC reserve free space atomically
	// with intake. Do not write blindly if the filesystem probe failed.
	if diskErr == nil {
		ageMore, ageErr = s.ageStep(now, forceAge)
		// Numeric oldest-first selection also prioritizes expired entries
		// not yet reached by the age scan.
		sizeMore, sizeErr = s.sizeStep()
	}
	err := errors.Join(diskErr, ageErr, sizeErr)
	r := s.retention
	r.mu.Lock()
	message := ""
	if err != nil {
		message = err.Error()
	}
	if message != "" && message != r.status.CleanupError {
		log.Printf("Storage retention: %v", err)
	}
	r.status.CleanupError = message
	r.status.PendingReclaimBytes = r.debt
	r.mu.Unlock()
	if diskErr == nil && !forceAge {
		s.runGC(now)
	}
	return ageMore || sizeMore, err
}

// Startup and explicit tests run one bounded pass; the worker continues.
func (s *BadgerStorage) enforceRetention() error {
	more, err := s.maintenancePass(true)
	if more {
		s.wakeCleanup()
	}
	return err
}

func (s *BadgerStorage) cleanupWorker() {
	ticker := time.NewTicker(retentionTick)
	defer ticker.Stop()
	var retry <-chan time.Time
	for {
		select {
		case <-s.cleanupChan:
		case <-ticker.C:
		case <-retry:
		case <-s.doneChan:
			return
		}
		select {
		case <-s.doneChan:
			return
		default:
		}
		more, err := s.maintenancePass(false)
		if more && err == nil {
			retry = time.After(maintenanceYield)
		} else {
			retry = nil
		}
	}
}
