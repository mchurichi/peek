package storage

import (
	"container/heap"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"time"
)

type rankedSegmentEntry struct {
	key   string
	value *LogEntry
}
type segmentPage []rankedSegmentEntry

func (h segmentPage) Len() int           { return len(h) }
func (h segmentPage) Less(i, j int) bool { return h[i].key > h[j].key } // latest key at heap top
func (h segmentPage) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *segmentPage) Push(v any)        { *h = append(*h, v.(rankedSegmentEntry)) }
func (h *segmentPage) Pop() any {
	a := *h
	i := len(a) - 1
	v := a[i]
	a[i] = rankedSegmentEntry{}
	*h = a[:i]
	return v
}

func inSegmentRange(ts int64, tr *TimeRange) bool {
	return tr == nil || ((tr.Start.IsZero() || ts >= tr.Start.UnixNano()) && (tr.End.IsZero() || ts <= tr.End.UnixNano()))
}
func overlapsSegmentRange(f segmentFrame, tr *TimeRange) bool {
	return tr == nil || ((tr.Start.IsZero() || f.maxTS >= tr.Start.UnixNano()) && (tr.End.IsZero() || f.minTS <= tr.End.UnixNano()))
}

// scanLive walks compressed frames once, in physical order. The index excludes
// overwritten/deleted records and prunes frames outside the requested range.
// Callers requiring chronological key order must order their result pages.
func (s *SegmentStorage) scanLive(tr *TimeRange, callback func(segmentRecord) error) error {
	// A frame may contain far-apart timestamps (e.g. current plain text
	// mixed with replayed structured history). Coarse frame min/max alone
	// then over-selects. Form the exact candidate-frame set from lightweight
	// live refs for bounded ranges without decoding any log values.
	var candidates map[int]struct{}
	if tr != nil && (!tr.Start.IsZero() || !tr.End.IsZero()) {
		candidates = make(map[int]struct{})
		for _, ref := range s.index {
			if inSegmentRange(ref.ts, tr) {
				candidates[ref.frame] = struct{}{}
			}
		}
	}
	var f *os.File
	var path string
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	for frameID, m := range s.frames {
		if m.live == 0 || !overlapsSegmentRange(m, tr) {
			continue
		}
		if candidates != nil {
			if _, ok := candidates[frameID]; !ok {
				continue
			}
		}
		if path != m.file {
			if f != nil {
				f.Close()
				f = nil
			}
			var err error
			f, err = os.Open(m.file)
			if err != nil {
				return err
			}
			path = m.file
		}
		tx, err := readSegmentFrame(f, m, s.decoder)
		if err != nil {
			return err
		}
		for ordinal, r := range tx.records {
			ref, ok := s.index[r.key]
			if !ok || ref.frame != frameID || ref.ordinal != ordinal || !inSegmentRange(r.ts, tr) {
				continue
			}
			if err = callback(r); err != nil {
				return err
			}
		}
	}
	return nil
}
func decodeIndexedRecord(r segmentRecord) (*LogEntry, error) {
	e, err := FromJSON(r.raw)
	if err != nil {
		return nil, err
	}
	if e.Timestamp.UnixNano() != r.ts || e.Level != r.level || segmentLogKey(r.ts, e.ID) != r.key {
		return nil, errors.New("log record does not match its index")
	}
	return e, nil
}

func (s *SegmentStorage) Query(filter Filter, limit, offset int) ([]*LogEntry, int, error) {
	return s.QueryWithTimeRange(filter, nil, limit, offset)
}
func (s *SegmentStorage) QueryWithTimeRange(filter Filter, tr *TimeRange, limit, offset int) ([]*LogEntry, int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.available(); err != nil {
		return nil, 0, err
	}
	if offset < 0 {
		offset = 0
	}
	if limit < 0 {
		limit = 0
	}
	k := len(s.index)
	if offset >= k || limit == 0 {
		k = 0
	} else if limit < k-offset {
		k = offset + limit
	}
	page := segmentPage{}
	total := 0
	err := s.scanLive(tr, func(r segmentRecord) error {
		e, err := decodeIndexedRecord(r)
		if err != nil {
			return err
		}
		if !filter.Match(e) {
			return nil
		}
		total++
		if k == 0 || limit == 0 {
			return nil
		}
		v := rankedSegmentEntry{key: r.key, value: e}
		if len(page) < k {
			heap.Push(&page, v)
		} else if r.key < page[0].key {
			heap.Pop(&page)
			heap.Push(&page, v)
		}
		return nil
	})
	if err != nil {
		return nil, total, err
	}
	if offset >= len(page) {
		return nil, total, nil
	}
	sort.Slice(page, func(i, j int) bool { return page[i].key < page[j].key })
	end := len(page)
	if limit < end-offset {
		end = offset + limit
	}
	out := make([]*LogEntry, 0, end-offset)
	for _, p := range page[offset:end] {
		out = append(out, p.value)
	}
	return out, total, nil
}

func (s *SegmentStorage) GetStats() (Stats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stats := Stats{Levels: map[string]int{}}
	if err := s.available(); err != nil {
		return stats, err
	}
	stats.TotalLogs = len(s.index)
	stats.DBSizeMB = float64(s.size) / (1024 * 1024)
	for _, r := range s.index {
		level := r.level
		if level == "" {
			level = "Unknown"
		}
		stats.Levels[level]++
	}
	return stats, nil
}
func (s *SegmentStorage) GetOldestNewest() (time.Time, time.Time, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.available(); err != nil {
		return time.Time{}, time.Time{}, err
	}
	var low, high string
	for k := range s.index {
		if low == "" || k < low {
			low = k
		}
		if high == "" || k > high {
			high = k
		}
	}
	if low == "" {
		return time.Time{}, time.Time{}, nil
	}
	return time.Unix(0, s.index[low].ts).UTC(), time.Unix(0, s.index[high].ts).UTC(), nil
}
func (s *SegmentStorage) GetFields(start, end time.Time) ([]FieldInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.available(); err != nil {
		return nil, err
	}
	values := map[string]map[string]int{"level": {}, "message": {}, "timestamp": {}}
	err := s.scanLive(&TimeRange{Start: start, End: end}, func(r segmentRecord) error {
		e, err := decodeIndexedRecord(r)
		if err != nil {
			return err
		}
		if e.Level != "" {
			values["level"][e.Level]++
		}
		for k, v := range e.QueryFields() {
			if values[k] == nil {
				values[k] = map[string]int{}
			}
			if k != "@source.offset" && k != "@source.end" {
				values[k][fmt.Sprintf("%v", v)]++
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := make([]FieldInfo, 0, len(values))
	for name, counts := range values {
		result = append(result, FieldInfo{Name: name, Type: "string", TopValues: topN(counts, 10)})
	}
	return result, nil
}

func sortedSegmentKeys(index map[string]segmentRef) []string {
	keys := make([]string, 0, len(index))
	for k := range index {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Scan is ordered by the same lexical timestamp:id key as Badger. Keep just
// one decoded frame cached; arbitrary ingest-time reordering can make this
// less efficient than the physical scan used for queries.
func (s *SegmentStorage) Scan(callback func(*LogEntry) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.available(); err != nil {
		return err
	}
	frame := -1
	var records []segmentRecord
	var f *os.File
	var path string
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	for _, k := range sortedSegmentKeys(s.index) {
		ref := s.index[k]
		if ref.frame != frame {
			m := s.frames[ref.frame]
			if path != m.file {
				if f != nil {
					f.Close()
					f = nil
				}
				var err error
				f, err = os.Open(m.file)
				if err != nil {
					return err
				}
				path = m.file
			}
			tx, err := readSegmentFrame(f, m, s.decoder)
			if err != nil {
				return err
			}
			records = tx.records
			frame = ref.frame
		}
		if ref.ordinal >= len(records) {
			return errors.New("invalid record ordinal")
		}
		e, err := decodeIndexedRecord(records[ref.ordinal])
		if err != nil {
			return err
		}
		if err = callback(e); err != nil {
			return err
		}
	}
	return nil
}

func (s *SegmentStorage) deleteLocked(d segmentDelete) (int, error) {
	if err := s.available(); err != nil {
		return 0, err
	}
	n := 0
	switch d.kind {
	case 1:
		n = len(s.index)
	case 2:
		for _, r := range s.index {
			if r.ts < d.cutoff {
				n++
			}
		}
	case 3:
		for _, r := range s.index {
			if r.level == d.level {
				n++
			}
		}
	case 4:
		for _, k := range d.keys {
			if _, ok := s.index[k]; ok {
				n++
			}
		}
	default:
		return 0, errors.New("invalid deletion")
	}
	if n == 0 {
		return 0, nil
	}
	if err := s.append(segmentTxn{delete: d}); err != nil {
		return 0, err
	}
	return n, nil
}
func (s *SegmentStorage) DeleteAll() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocked(segmentDelete{kind: 1})
}
func (s *SegmentStorage) DeleteByLevel(level string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocked(segmentDelete{kind: 3, level: level})
}
func (s *SegmentStorage) DeleteOlderThan(cutoff time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocked(segmentDelete{kind: 2, cutoff: cutoff.UnixNano()})
}

// compactLocked writes live records and the latest checkpoints to a fresh
// generation. Only a durable READY marker publishes it; readers/writers are
// excluded by the lifecycle lock. A crash before publication leaves the
// original generation authoritative. After publication the original files may
// still exist but recovery selects the newer verified generation.
func (s *SegmentStorage) compactLocked() (res CompactionResult, result error) {
	if err := s.available(); err != nil {
		return res, err
	}
	res.BeforeBytes = s.size
	dirs, err := segmentGenerations(s.root)
	if err != nil {
		return res, err
	}
	nextID := s.genID
	for _, d := range dirs {
		if d.id > nextID {
			nextID = d.id
		}
	}
	if nextID == ^uint64(0) {
		return res, errors.New("generation ID exhausted")
	}
	builder := &SegmentStorage{root: s.root, targetBytes: s.targetBytes, encoder: s.encoder, decoder: s.decoder,
		index: map[string]segmentRef{}, checkpoints: map[string][]byte{}}
	if err = builder.newGeneration(nextID + 1); err != nil {
		return res, err
	}
	published := false
	defer func() {
		if !published && builder.active != nil {
			result = errors.Join(result, builder.active.Close())
		}
	}()
	batch := make([]segmentRecord, 0, 256)
	bytesInBatch := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := builder.append(segmentTxn{records: batch})
		batch = make([]segmentRecord, 0, 256)
		bytesInBatch = 0
		return err
	}
	err = s.scanLive(nil, func(r segmentRecord) error {
		size := len(r.raw) + len(r.key) + len(r.level) + 32
		if len(batch) >= 256 || bytesInBatch+size > 1<<20 {
			if err := flush(); err != nil {
				return err
			}
		}
		r.raw = append([]byte(nil), r.raw...)
		batch = append(batch, r)
		bytesInBatch += size
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil {
		return res, err
	}
	for p, state := range s.checkpoints {
		if err = builder.append(segmentTxn{checkpoints: []segmentCheckpoint{{path: p, state: state}}}); err != nil {
			return res, err
		}
	}
	if len(builder.index) != len(s.index) || len(builder.checkpoints) != len(s.checkpoints) {
		return res, errors.New("compaction index mismatch")
	}
	// A marker-publication error is potentially ambiguous; stop accepting
	// writes and recover the selected generation by reopening.
	if err = builder.markReady(); err != nil {
		s.broken = err
		return res, err
	}
	published = true
	old := s.active
	s.gen, s.genID, s.nextFile = builder.gen, builder.genID, builder.nextFile
	s.active, s.activeSize, s.size = builder.active, builder.activeSize, builder.size
	s.frames, s.index, s.checkpoints = builder.frames, builder.index, builder.checkpoints
	res.Passes = 1
	res.AfterBytes = s.size
	if res.AfterBytes < res.BeforeBytes {
		res.ReclaimedBytes = res.BeforeBytes - res.AfterBytes
	}
	err = old.Close()
	for _, d := range dirs {
		if d.id != s.genID {
			err = errors.Join(err, os.RemoveAll(d.path))
		}
	}
	err = errors.Join(err, syncSegmentDir(s.root))
	return res, err
}
func (s *SegmentStorage) CompactDatabaseFully() (CompactionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.compactLocked()
}
func (s *SegmentStorage) CompactDatabase() error { _, err := s.CompactDatabaseFully(); return err }

// Retention semantics are a logical age and soft size budget, not a hard
// filesystem quota. Transactions are never acknowledged before Sync; compaction
// can temporarily require both generations. Time expiry and size pressure are
// handled independently. Retention is disabled in comparative ingestion runs.
func (s *SegmentStorage) enforceRetention() error {
	if s.retentionDays > 0 {
		n, err := s.deleteLocked(segmentDelete{kind: 2, cutoff: time.Now().AddDate(0, 0, -s.retentionDays).UnixNano()})
		if err != nil {
			return err
		}
		if n > 0 {
			if _, err = s.compactLocked(); err != nil {
				return err
			}
		}
	}
	// Compact first: individual synchronous stdin frames and obsolete
	// records can be much larger than compacted live data. Reclaim without
	// deleting any logs where possible. Never erase an entire large live set
	// based on a coarse estimate alone.
	if s.retentionSize > 0 && s.size > s.retentionSize && len(s.index) > 0 {
		if _, err := s.compactLocked(); err != nil {
			return err
		}
	}
	for s.retentionSize > 0 && s.size > s.retentionSize && len(s.index) > 0 {
		n := max(1, int(math.Ceil(float64(len(s.index))*float64(s.size-s.retentionSize)/float64(s.size))))
		n = min(n, max(1, len(s.index)/2), 10000)
		keys := sortedSegmentKeys(s.index)
		if _, err := s.deleteLocked(segmentDelete{kind: 4, keys: keys[:n]}); err != nil {
			return err
		}
		if _, err := s.compactLocked(); err != nil {
			return err
		}
	}
	return nil
}
