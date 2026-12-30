package storage

import (
	"bytes"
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
	if tr == nil {
		return true
	}
	t := time.Unix(0, ts)
	return (tr.Start.IsZero() || !t.Before(tr.Start)) && (tr.End.IsZero() || !t.After(tr.End))
}
func overlapsSegmentRange(f segmentFrame, tr *TimeRange) bool {
	return tr == nil || ((tr.Start.IsZero() || !time.Unix(0, f.maxTS).Before(tr.Start)) && (tr.End.IsZero() || !time.Unix(0, f.minTS).After(tr.End)))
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
				return s.failIntegrity(err)
			}
			path = m.file
		}
		tx, err := readSegmentFrame(f, m, s.decoder)
		if err != nil {
			return s.failIntegrity(err)
		}
		matched := 0
		for ordinal, r := range tx.records {
			ref, ok := s.index[r.key]
			if !ok || ref.frame != frameID || ref.ordinal != ordinal {
				continue
			}
			matched++
			if r.ts != ref.ts || r.level != ref.level {
				return s.failIntegrity(errors.New("live frame metadata does not match index"))
			}
			if !inSegmentRange(r.ts, tr) {
				continue
			}
			if err = callback(r); err != nil {
				return err
			}
		}
		if matched != m.live {
			return s.failIntegrity(errors.New("live frame record count does not match index"))
		}
	}
	return nil
}
func decodeIndexedRecord(r segmentRecord) (*LogEntry, error) {
	e, err := FromJSON(r.raw)
	if err != nil {
		return nil, err
	}
	if !time.Unix(0, r.ts).Equal(e.Timestamp) || e.Level != r.level || segmentLogKey(r.ts, e.ID) != r.key {
		return nil, errors.New("log record does not match its index")
	}
	return e, nil
}

func (s *SegmentStorage) Query(filter Filter, limit, offset int) ([]*LogEntry, int, error) {
	return s.QueryWithTimeRange(filter, nil, limit, offset)
}
func (s *SegmentStorage) QueryWithTimeRange(filter Filter, tr *TimeRange, limit, offset int) ([]*LogEntry, int, error) {
	s.decodeSlots <- struct{}{}
	defer func() { <-s.decodeSlots }()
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
			return s.failIntegrity(err)
		}
		if !filter.Match(e) {
			return nil
		}
		total++
		if k == 0 || limit == 0 {
			return nil
		}
		// Deep pagination must retain only keys for skipped rows, not
		// entire decoded log values. For the common first page the output
		// values are required anyway, so avoid a second decode.
		v := rankedSegmentEntry{key: r.key}
		if offset == 0 {
			v.value = e
		}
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
	if offset != 0 {
		out, err := s.readRankedPage(page[offset:end])
		return out, total, err
	}
	out := make([]*LogEntry, 0, end-offset)
	for _, p := range page[offset:end] {
		out = append(out, p.value)
	}
	return out, total, nil
}

// Decode only the requested deep-page entries, once per referenced frame;
// preserve lexical key order in output even when physical ingest differs.
func (s *SegmentStorage) readRankedPage(page segmentPage) ([]*LogEntry, error) {
	type position struct {
		ordinal, output int
		key             string
	}
	frames := make(map[int][]position)
	ids := make([]int, 0)
	for i, p := range page {
		ref, ok := s.index[p.key]
		if !ok || ref.frame < 0 || ref.frame >= len(s.frames) {
			return nil, s.failIntegrity(errors.New("missing indexed page entry"))
		}
		if _, exists := frames[ref.frame]; !exists {
			ids = append(ids, ref.frame)
		}
		frames[ref.frame] = append(frames[ref.frame], position{ref.ordinal, i, p.key})
	}
	sort.Ints(ids)
	var f *os.File
	var path string
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	out := make([]*LogEntry, len(page))
	for _, id := range ids {
		m := s.frames[id]
		if path != m.file {
			if f != nil {
				_ = f.Close()
				f = nil
			}
			var err error
			f, err = os.Open(m.file)
			if err != nil {
				return nil, s.failIntegrity(err)
			}
			path = m.file
		}
		tx, err := readSegmentFrame(f, m, s.decoder)
		if err != nil {
			return nil, s.failIntegrity(err)
		}
		for _, p := range frames[id] {
			if p.ordinal < 0 || p.ordinal >= len(tx.records) || tx.records[p.ordinal].key != p.key {
				return nil, s.failIntegrity(errors.New("invalid indexed page ordinal"))
			}
			e, err := decodeIndexedRecord(tx.records[p.ordinal])
			if err != nil {
				return nil, s.failIntegrity(err)
			}
			out[p.output] = e
		}
	}
	return out, nil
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
	if len(s.index) == 0 {
		return time.Time{}, time.Time{}, nil
	}
	low, high := int64(math.MaxInt64), int64(math.MinInt64)
	for _, ref := range s.index {
		low = min(low, ref.ts)
		high = max(high, ref.ts)
	}
	return time.Unix(0, low).UTC(), time.Unix(0, high).UTC(), nil
}
func (s *SegmentStorage) GetFields(start, end time.Time) ([]FieldInfo, error) {
	s.decodeSlots <- struct{}{}
	defer func() { <-s.decodeSlots }()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.available(); err != nil {
		return nil, err
	}
	values := map[string]map[string]int{"level": {}, "message": {}, "timestamp": {}}
	err := s.scanLive(&TimeRange{Start: start, End: end}, func(r segmentRecord) error {
		e, err := decodeIndexedRecord(r)
		if err != nil {
			return s.failIntegrity(err)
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

// Scan is ordered by the signed chronological timestamp/ID key. Keep just
// one decoded frame cached; arbitrary ingest-time reordering can make this
// less efficient than the physical scan used for queries.
func (s *SegmentStorage) Scan(callback func(*LogEntry) error) error {
	s.decodeSlots <- struct{}{}
	defer func() { <-s.decodeSlots }()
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
		if ref.frame < 0 || ref.frame >= len(s.frames) {
			return s.failIntegrity(errors.New("invalid indexed frame"))
		}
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
					return s.failIntegrity(err)
				}
				path = m.file
			}
			tx, err := readSegmentFrame(f, m, s.decoder)
			if err != nil {
				return s.failIntegrity(err)
			}
			records = tx.records
			frame = ref.frame
		}
		if ref.ordinal < 0 || ref.ordinal >= len(records) || records[ref.ordinal].key != k || records[ref.ordinal].ts != ref.ts || records[ref.ordinal].level != ref.level {
			return s.failIntegrity(errors.New("invalid record ordinal"))
		}
		e, err := decodeIndexedRecord(records[ref.ordinal])
		if err != nil {
			return s.failIntegrity(err)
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
	return s.deleteBeforeLocked(cutoff)
}

// UnixNano wraps outside the signed-nanosecond range. Interpret such user
// cutoffs against actual event time, not a wrapped integer.
func (s *SegmentStorage) deleteBeforeLocked(cutoff time.Time) (int, error) {
	if err := s.available(); err != nil {
		return 0, err
	}
	if !cutoff.After(time.Unix(0, math.MinInt64)) {
		return 0, nil
	}
	if cutoff.After(time.Unix(0, math.MaxInt64)) {
		return s.deleteLocked(segmentDelete{kind: 1})
	}
	return s.deleteLocked(segmentDelete{kind: 2, cutoff: cutoff.UnixNano()})
}

var ErrSegmentSpacePressure = errors.New("segment storage space pressure")

func (s *SegmentStorage) measureFreeSpace() (int64, error) {
	probe := s.spaceProbe
	if probe == nil {
		probe = segmentAvailableBytes
	}
	free, err := probe(s.root)
	if err != nil {
		return 0, fmt.Errorf("%w: cannot measure available bytes: %v", ErrSegmentSpacePressure, err)
	}
	return free, nil
}

// Compaction publishes a new generation only after its files are complete,
// so require room for approximately another whole current generation plus
// modest headroom. This is a conservative preflight, not an OS disk-space
// reservation; external writers and compression differences can still race.
func (s *SegmentStorage) compactPreflight() error {
	free, err := s.measureFreeSpace()
	if err != nil {
		return err
	}
	headroom := max(int64(8<<20), s.size/10)
	if s.size > math.MaxInt64-headroom || free < s.size+headroom {
		return fmt.Errorf("%w: current segment bytes %d, available %d; free disk space and retry", ErrSegmentSpacePressure, s.size, free)
	}
	return nil
}

// Verify each newly written and synced compaction frame from its actual
// segment file before publication, comparing the logical transaction to the
// input. Keep only one decoded frame in memory; do not build another index.
// A readback can detect rewrite/encoding errors but is not power-loss proof.
func (s *SegmentStorage) verifyLatestTxn(want segmentTxn) error {
	if len(s.frames) == 0 || s.active == nil {
		return errors.New("missing compacted frame")
	}
	meta := s.frames[len(s.frames)-1]
	if meta.file != s.active.Name() {
		return errors.New("compaction verification file mismatch")
	}
	got, err := readSegmentFrame(s.active, meta, s.decoder)
	if err != nil {
		return fmt.Errorf("verify compacted frame: %w", err)
	}
	if len(got.records) != len(want.records) || len(got.checkpoints) != len(want.checkpoints) {
		return errors.New("compacted frame count mismatch")
	}
	for i, r := range want.records {
		v := got.records[i]
		if v.key != r.key || v.ts != r.ts || v.level != r.level || !bytes.Equal(v.raw, r.raw) || !bytes.Equal(v.extension, r.extension) {
			return errors.New("compacted frame record mismatch")
		}
	}
	for i, c := range want.checkpoints {
		v := got.checkpoints[i]
		if v.path != c.path || !bytes.Equal(v.state, c.state) {
			return errors.New("compacted frame checkpoint mismatch")
		}
	}
	if got.delete.kind != want.delete.kind || got.delete.cutoff != want.delete.cutoff || got.delete.level != want.delete.level || len(got.delete.keys) != len(want.delete.keys) {
		return errors.New("compacted frame deletion mismatch")
	}
	for i, k := range want.delete.keys {
		if got.delete.keys[i] != k {
			return errors.New("compacted frame deletion key mismatch")
		}
	}
	return nil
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
	if s.retirementPending {
		if err := s.retryRetirement(); err != nil {
			return res, err
		}
	}
	res.BeforeBytes = s.size
	if s.size == 0 {
		return res, nil
	}
	if err := s.compactPreflight(); err != nil {
		return res, err
	}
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
	published, markerAttempted := false, false
	defer func() {
		if published {
			return
		}
		if builder.active != nil {
			result = errors.Join(result, builder.active.Close())
		}
		// No marker attempt: old generation is unquestionably authoritative.
		// Clean up a failed build immediately instead of accumulating temporary
		// generations on repeated errors. Ambiguous marker errors must remain
		// for reopen to choose the newest verified READY generation.
		if !markerAttempted && builder.generationCreated {
			if err := s.retireGeneration(generationDir{id: builder.genID, path: builder.gen}); err != nil {
				s.retirementPending = true
				result = errors.Join(result, err)
			}
		}
	}()
	if err = builder.newGeneration(nextID + 1); err != nil {
		return res, err
	}
	batch := make([]segmentRecord, 0, 256)
	bytesInBatch := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		tx := segmentTxn{records: batch}
		err := builder.append(tx)
		if err == nil {
			err = builder.verifyLatestTxn(tx)
		}
		batch = make([]segmentRecord, 0, 256)
		bytesInBatch = 0
		return err
	}
	err = s.scanLive(nil, func(r segmentRecord) error {
		size := len(r.raw) + len(r.key) + len(r.level) + len(r.extension) + 32
		if len(batch) >= 256 || bytesInBatch+size > 1<<20 {
			if err := flush(); err != nil {
				return err
			}
		}
		r.raw = bytes.Clone(r.raw)
		r.extension = bytes.Clone(r.extension)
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
		tx := segmentTxn{checkpoints: []segmentCheckpoint{{path: p, state: state}}}
		if err = builder.append(tx); err != nil {
			return res, err
		}
		if err = builder.verifyLatestTxn(tx); err != nil {
			return res, err
		}
	}
	if len(builder.index) != len(s.index) || len(builder.checkpoints) != len(s.checkpoints) {
		return res, errors.New("compaction index count mismatch")
	}
	for k, ref := range s.index {
		dst, ok := builder.index[k]
		if !ok || dst.ts != ref.ts || dst.level != ref.level {
			return res, errors.New("compaction index identity mismatch")
		}
	}
	for path, state := range s.checkpoints {
		dst, ok := builder.checkpoints[path]
		if !ok || !bytes.Equal(dst, state) {
			return res, errors.New("compaction checkpoint mismatch")
		}
	}
	if s.compactHook != nil {
		if err = s.compactHook("before-ready"); err != nil {
			return res, err
		}
	}
	// A marker-publication error is potentially ambiguous; stop accepting
	// writes and recover the selected generation by reopening.
	markerAttempted = true
	if err = builder.markReady(); err != nil {
		s.broken = err
		return res, err
	}
	if s.compactHook != nil {
		if err = s.compactHook("after-ready"); err != nil {
			s.broken = err
			return res, err
		}
	}
	published = true
	old := s.active
	s.gen, s.genID, s.nextFile = builder.gen, builder.genID, builder.nextFile
	s.active, s.activeSize, s.size = builder.active, builder.activeSize, builder.size
	s.frames, s.index, s.checkpoints = builder.frames, builder.index, builder.checkpoints
	s.compactedSize = s.size
	s.reclaimPending = false
	res.Passes = 1
	res.AfterBytes = s.size
	if res.AfterBytes < res.BeforeBytes {
		res.ReclaimedBytes = res.BeforeBytes - res.AfterBytes
	}
	err = old.Close()
	for _, d := range dirs {
		if d.id != s.genID {
			err = errors.Join(err, s.retireGeneration(d))
		}
	}
	err = errors.Join(err, syncSegmentDir(s.root))
	s.retirementPending = err != nil
	return res, err
}
func (s *SegmentStorage) CompactDatabaseFully() (CompactionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.compactLocked()
}
func (s *SegmentStorage) CompactDatabase() error { _, err := s.CompactDatabaseFully(); return err }

type oldestSegmentKey struct {
	key string
	ts  int64
}
type oldestSegmentHeap []oldestSegmentKey

func (h oldestSegmentHeap) Len() int           { return len(h) }
func (h oldestSegmentHeap) Less(i, j int) bool { return olderSegment(h[j], h[i]) }
func (h oldestSegmentHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *oldestSegmentHeap) Push(v any)        { *h = append(*h, v.(oldestSegmentKey)) }
func (h *oldestSegmentHeap) Pop() any {
	a := *h
	i := len(a) - 1
	v := a[i]
	a[i] = oldestSegmentKey{}
	*h = a[:i]
	return v
}
func olderSegment(a, b oldestSegmentKey) bool {
	if a.ts != b.ts {
		return a.ts < b.ts
	}
	return a.key < b.key
}

// Bound the selection to the deletion batch. Chronological eviction must
// compare numeric event timestamps, not lexical keys of varying widths.
func oldestSegmentKeys(index map[string]segmentRef, n int) []string {
	if n <= 0 {
		return nil
	}
	h := oldestSegmentHeap{}
	for k, r := range index {
		v := oldestSegmentKey{k, r.ts}
		if len(h) < n {
			heap.Push(&h, v)
		} else if olderSegment(v, h[0]) {
			h[0] = v
			heap.Fix(&h, 0)
		}
	}
	keys := make([]string, 0, len(h))
	for _, v := range h {
		keys = append(keys, v.key)
	}
	return keys
}

// A successfully published generation stays authoritative if old-file
// retirement failed. Retry retirement independently of another rewrite.
func (s *SegmentStorage) retryRetirement() error {
	dirs, err := segmentGenerations(s.root)
	if err != nil {
		s.broken = err
		return err
	}
	var currentReady bool
	for _, d := range dirs {
		if d.ready && d.id > s.genID {
			s.broken = errors.New("unexpected newer committed generation; reopen database")
			return s.broken
		}
		if d.id == s.genID && d.ready && d.path == s.gen {
			currentReady = true
		}
	}
	if !currentReady {
		s.broken = errors.New("current committed generation missing; reopen database")
		return s.broken
	}
	for _, d := range dirs {
		if d.id != s.genID {
			if err := s.retireGeneration(d); err != nil {
				return err
			}
		}
	}
	s.retirementPending = false
	return nil
}

// Retention semantics are a logical age and soft size budget, not a hard
// filesystem quota. Transactions are never acknowledged before Sync; compaction
// can temporarily require both generations. Time expiry and size pressure are
// handled independently. The selected generation is always authoritative.
func (s *SegmentStorage) enforceRetention() error {
	s.lastRetention = time.Now()
	if s.retirementPending {
		if err := s.retryRetirement(); err != nil {
			return err
		}
	}
	if s.retentionDays > 0 {
		_, err := s.deleteBeforeLocked(time.Now().AddDate(0, 0, -s.retentionDays))
		if err != nil {
			return err
		}
		// Logical deletion may have succeeded before a previous compaction
		// failed for space. Retry reclaim even if no new rows have expired.
		if s.reclaimPending {
			if _, err = s.compactLocked(); err != nil {
				return err
			}
		}
	}
	// Compact first: individual synchronous stdin frames and obsolete
	// records can be much larger than compacted live data. Reclaim without
	// deleting any logs where possible. Never erase an entire large live set
	// based on a coarse estimate alone.
	if s.retentionSize > 0 && s.size > s.retentionSize && s.size != s.compactedSize {
		if _, err := s.compactLocked(); err != nil {
			return err
		}
	}
	// Bound repeated full-generation rewrites per maintenance call. The
	// next tick continues if more history must be removed.
	for pass := 0; pass < 8 && s.retentionSize > 0 && s.size > s.retentionSize && len(s.index) > 0; pass++ {
		// Avoid further logical eviction when the corresponding compaction
		// cannot even start due to known disk pressure.
		if err := s.compactPreflight(); err != nil {
			return err
		}
		n := max(1, int(math.Ceil(float64(len(s.index))*float64(s.size-s.retentionSize)/float64(s.size))))
		n = min(n, max(1, len(s.index)/2), 10000)
		keys := oldestSegmentKeys(s.index, n)
		if _, err := s.deleteLocked(segmentDelete{kind: 4, keys: keys}); err != nil {
			return err
		}
		if _, err := s.compactLocked(); err != nil {
			return err
		}
	}
	return nil
}
