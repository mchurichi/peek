package storage

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// SegmentStorage is a standalone experimental append-only log store. Each
// compressed checksummed frame is one synchronous transaction: log records,
// source progress, or a deletion. The key index refers to frame/record offsets;
// decoded log values are not retained in memory. Compaction builds a new
// generation, then commits its READY marker before retiring old generations.
type SegmentStorage struct {
	mu               sync.RWMutex
	root, gen        string
	genID            uint64
	nextFile         uint64
	active           *os.File
	activeSize, size int64
	frames           []segmentFrame
	index            map[string]segmentRef
	checkpoints      map[string][]byte
	encoder          *zstd.Encoder
	decoder          *zstd.Decoder
	lock             *os.File
	broken           error
	closed           bool
	targetBytes      int64
	retentionSize    int64
	retentionDays    int
	writes           int
	stop             chan struct{}
	worker           sync.WaitGroup
}

type segmentRef struct {
	frame, ordinal int
	ts             int64
	level          string
}

const segmentLockName = "SEGMENTS_LOCK"
const segmentReady = "PEEK-SEGMENTS-V1\n"

func NewSegmentStorage(cfg Config) (*SegmentStorage, error) {
	return newSegmentStorage(cfg, segmentTargetBytes)
}

func newSegmentStorage(cfg Config, target int64) (*SegmentStorage, error) {
	if target < segmentHeaderSize {
		return nil, errors.New("segment target too small")
	}
	root := expandPath(cfg.DBPath)
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := syncSegmentDir(filepath.Dir(root)); err != nil {
		return nil, err
	}
	// Reject a non-segment store before writing even the lock file.
	if _, err := segmentGenerations(root); err != nil {
		return nil, err
	}
	lock, err := lockSegmentRoot(filepath.Join(root, segmentLockName))
	if err != nil {
		return nil, fmt.Errorf("lock segment database: %w", err)
	}
	s := &SegmentStorage{root: root, lock: lock, targetBytes: target, retentionSize: cfg.RetentionSize, retentionDays: cfg.RetentionDays,
		index: map[string]segmentRef{}, checkpoints: map[string][]byte{}, stop: make(chan struct{})}
	defer func() {
		if err != nil {
			s.closeResources()
		}
	}()
	s.encoder, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	s.decoder, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
	if err != nil {
		return nil, err
	}
	if err = s.openGeneration(); err != nil {
		return nil, err
	}
	if err = s.enforceRetention(); err != nil {
		return nil, err
	}
	if cfg.RetentionSize > 0 || cfg.RetentionDays > 0 {
		s.worker.Go(func() {
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for {
				select {
				case <-s.stop:
					return
				case <-t.C:
					s.mu.Lock()
					if !s.closed && s.broken == nil {
						if err := s.enforceRetention(); err != nil {
							log.Printf("segment retention: %v", err)
						}
					}
					s.mu.Unlock()
				}
			}
		})
	}
	return s, nil
}

type generationDir struct {
	id    uint64
	path  string
	ready bool
}

func numberName(prefix string, id uint64, suffix string) string {
	return fmt.Sprintf("%s%020d%s", prefix, id, suffix)
}
func parseNumberName(name, prefix, suffix string) (uint64, bool) {
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
		return 0, false
	}
	middle := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
	if len(middle) != 20 {
		return 0, false
	}
	n, err := strconv.ParseUint(middle, 10, 64)
	return n, err == nil && n > 0 && numberName(prefix, n, suffix) == name
}

func segmentGenerations(root string) ([]generationDir, error) {
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	out := make([]generationDir, 0, len(dirs))
	for _, d := range dirs {
		if d.Name() == segmentLockName {
			if !d.Type().IsRegular() {
				return nil, errors.New("invalid segment lock file")
			}
			continue
		}
		id, ok := parseNumberName(d.Name(), "gen-", "")
		if !ok || !d.IsDir() {
			return nil, fmt.Errorf("not an empty or recognised segment store: %s", d.Name())
		}
		p := filepath.Join(root, d.Name())
		markerPath := filepath.Join(p, "READY")
		info, err := os.Lstat(markerPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			if !info.Mode().IsRegular() || info.Size() != int64(len(segmentReady)) {
				return nil, fmt.Errorf("invalid READY marker in %s", p)
			}
			marker, readErr := os.ReadFile(markerPath)
			if readErr != nil {
				return nil, readErr
			}
			if string(marker) != segmentReady {
				return nil, fmt.Errorf("invalid READY marker in %s", p)
			}
		}
		out = append(out, generationDir{id: id, path: p, ready: err == nil})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out, nil
}

func (s *SegmentStorage) newGeneration(id uint64) error {
	s.genID = id
	s.gen = filepath.Join(s.root, numberName("gen-", id, ""))
	if err := os.Mkdir(s.gen, 0700); err != nil {
		return err
	}
	if err := syncSegmentDir(s.root); err != nil {
		return err
	}
	s.nextFile = 1
	return s.rotate()
}

// READY is written only after all new files are synced. A crash before rename
// leaves an incomplete generation which is ignored on startup; after rename
// the new generation already represents the entire committed logical store.
func (s *SegmentStorage) markReady() error {
	path := filepath.Join(s.gen, "READY.tmp")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(segmentReady)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(path, filepath.Join(s.gen, "READY")); err != nil {
		return err
	}
	if err = syncSegmentDir(s.gen); err != nil {
		return err
	}
	return syncSegmentDir(s.root)
}

func (s *SegmentStorage) openGeneration() error {
	dirs, err := segmentGenerations(s.root)
	if err != nil {
		return err
	}
	var ready *generationDir
	var maxID uint64
	for i := range dirs {
		d := &dirs[i]
		maxID = d.id
		if d.ready {
			ready = d
		}
	}
	if ready == nil {
		if maxID == ^uint64(0) {
			return errors.New("generation ID exhausted")
		}
		if err = s.newGeneration(maxID + 1); err != nil {
			return err
		}
		if err = s.markReady(); err != nil {
			return err
		}
	} else {
		s.genID, s.gen = ready.id, ready.path
		if err = s.replay(); err != nil {
			return err
		}
	}
	// The selected generation was opened and verified before cleaning up any
	// older committed generation or abandoned incomplete compaction.
	for _, d := range dirs {
		if d.id != s.genID {
			if err = os.RemoveAll(d.path); err != nil {
				return fmt.Errorf("remove retired segment generation: %w", err)
			}
		}
	}
	return syncSegmentDir(s.root)
}

func (s *SegmentStorage) rotate() error {
	if s.nextFile == 0 {
		return errors.New("segment ID exhausted")
	}
	if s.active != nil {
		if err := s.active.Close(); err != nil {
			return err
		}
		s.active = nil
	}
	path := filepath.Join(s.gen, numberName("seg-", s.nextFile, ".dat"))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = syncSegmentDir(s.gen); err != nil {
		f.Close()
		return err
	}
	s.active = f
	s.activeSize = 0
	s.nextFile++
	return nil
}

func (s *SegmentStorage) replay() error {
	files, err := os.ReadDir(s.gen)
	if err != nil {
		return err
	}
	var names []string
	for _, f := range files {
		if f.Name() == "READY" {
			if !f.Type().IsRegular() {
				return errors.New("invalid READY")
			}
			continue
		}
		if _, ok := parseNumberName(f.Name(), "seg-", ".dat"); !ok || !f.Type().IsRegular() {
			return fmt.Errorf("unexpected segment file %s", f.Name())
		}
		names = append(names, f.Name())
	}
	sort.Strings(names)
	if len(names) == 0 {
		return errors.New("ready generation has no segment files")
	}
	for i, name := range names {
		id, _ := parseNumberName(name, "seg-", ".dat")
		if id != uint64(i)+1 {
			return errors.New("missing segment file")
		}
		path := filepath.Join(s.gen, name)
		last := i == len(names)-1
		f, err := os.OpenFile(path, os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		end, err := s.replayFile(f, path, last)
		if err != nil {
			f.Close()
			return fmt.Errorf("replay %s: %w", name, err)
		}
		s.size += end
		if last {
			s.active = f
			s.activeSize = end
			s.nextFile = id + 1
		} else if err = f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func (s *SegmentStorage) replayFile(f *os.File, path string, last bool) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	offset := int64(0)
	truncate := func() (int64, error) {
		if !last {
			return 0, errors.New("incomplete frame in sealed segment")
		}
		if err := f.Truncate(offset); err != nil {
			return 0, err
		}
		return offset, f.Sync()
	}
	for offset < size {
		if size-offset < segmentHeaderSize {
			return truncate()
		}
		var h [segmentHeaderSize]byte
		if _, err = f.ReadAt(h[:], offset); err != nil {
			return 0, err
		}
		n, raw, checksum, err := parseFrameHeader(h[:])
		if err != nil {
			return 0, err
		}
		end := offset + segmentHeaderSize + int64(n)
		if end > size {
			return truncate()
		}
		meta := segmentFrame{file: path, offset: offset, encoded: n, raw: raw, checksum: checksum}
		tx, err := readSegmentFrame(f, meta, s.decoder)
		if err != nil {
			return 0, err
		}
		s.apply(tx, meta)
		offset = end
	}
	return offset, nil
}

// append commits exactly one transaction before updating in-memory state.
// An ambiguous write/sync failure poisons the open handle. Recovery can
// determine whether a complete frame reached disk; no new writes may follow
// an uncertain tail until the database is reopened.
func (s *SegmentStorage) append(tx segmentTxn) error {
	if err := s.available(); err != nil {
		return err
	}
	raw, err := encodeSegmentTxn(tx)
	if err != nil {
		return err
	}
	encoded := s.encoder.EncodeAll(raw, nil)
	if len(encoded) > segmentMaxEncoded {
		return errors.New("compressed transaction exceeds frame bound")
	}
	n := int64(segmentHeaderSize + len(encoded))
	if s.activeSize > 0 && s.activeSize+n > s.targetBytes {
		if err = s.rotate(); err != nil {
			s.broken = err
			return err
		}
	}
	checksum := crc32.Checksum(encoded, segmentCRC)
	data := append(frameHeader(len(encoded), len(raw), checksum), encoded...)
	offset := s.activeSize
	written, err := s.active.WriteAt(data, offset)
	if err == nil && written != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = s.active.Sync()
	}
	if err != nil {
		s.broken = err
		return fmt.Errorf("segment transaction uncertain; reopen database: %w", err)
	}
	s.apply(tx, segmentFrame{file: s.active.Name(), offset: offset, encoded: len(encoded), raw: len(raw), checksum: checksum})
	s.activeSize += n
	s.size += n
	return nil
}

func (s *SegmentStorage) available() error {
	if s.closed {
		return errors.New("segment database closed")
	}
	if s.broken != nil {
		return fmt.Errorf("segment database needs reopening: %w", s.broken)
	}
	return nil
}

func (s *SegmentStorage) apply(tx segmentTxn, meta segmentFrame) {
	frameID := len(s.frames)
	s.frames = append(s.frames, meta)
	for i, r := range tx.records {
		if i == 0 || r.ts < s.frames[frameID].minTS {
			s.frames[frameID].minTS = r.ts
		}
		if i == 0 || r.ts > s.frames[frameID].maxTS {
			s.frames[frameID].maxTS = r.ts
		}
		if prev, ok := s.index[r.key]; ok {
			s.frames[prev.frame].live--
		}
		s.index[r.key] = segmentRef{frame: frameID, ordinal: i, ts: r.ts, level: r.level}
		s.frames[frameID].live++
	}
	for _, c := range tx.checkpoints {
		if c.state == nil {
			delete(s.checkpoints, c.path)
		} else {
			s.checkpoints[c.path] = bytes.Clone(c.state)
		}
	}
	d := tx.delete
	remove := func(k string) {
		if ref, ok := s.index[k]; ok {
			s.frames[ref.frame].live--
			delete(s.index, k)
		}
	}
	switch d.kind {
	case 1:
		for k := range s.index {
			remove(k)
		}
	case 2:
		for k, r := range s.index {
			if r.ts < d.cutoff {
				remove(k)
			}
		}
	case 3:
		for k, r := range s.index {
			if r.level == d.level {
				remove(k)
			}
		}
	case 4:
		for _, k := range d.keys {
			remove(k)
		}
	}
}

func (s *SegmentStorage) afterWrites(n int) {
	before := s.writes
	s.writes += n
	if s.writes/1000 != before/1000 {
		if err := s.enforceRetention(); err != nil {
			log.Printf("segment retention: %v", err)
		}
	}
}

func (s *SegmentStorage) Store(e *LogEntry) error {
	record, err := makeSegmentRecord(e)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = s.append(segmentTxn{records: []segmentRecord{record}}); err != nil {
		return err
	}
	s.afterWrites(1)
	return nil
}
func (s *SegmentStorage) SourceCheckpoint(path string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.available(); err != nil {
		return nil, err
	}
	return bytes.Clone(s.checkpoints[path]), nil
}
func (s *SegmentStorage) CommitSource(path string, previous, next []byte, entries []*LogEntry) error {
	if len(next) == 0 {
		return errors.New("empty source checkpoint")
	}
	records := make([]segmentRecord, 0, len(entries))
	for _, e := range entries {
		r, err := makeSegmentRecord(e)
		if err != nil {
			return err
		}
		records = append(records, r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.available(); err != nil {
		return err
	}
	if !bytes.Equal(s.checkpoints[path], previous) {
		return ErrStaleCheckpoint
	}
	tx := segmentTxn{records: records, checkpoints: []segmentCheckpoint{{path: path, state: next}}}
	if err := s.append(tx); err != nil {
		return err
	}
	s.afterWrites(len(entries))
	return nil
}
func (s *SegmentStorage) ResetSource(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.available(); err != nil {
		return err
	}
	if _, ok := s.checkpoints[path]; !ok {
		return fmt.Errorf("checkpoint not found for %q", path)
	}
	return s.append(segmentTxn{checkpoints: []segmentCheckpoint{{path: path}}})
}

func (s *SegmentStorage) GetDBPath() string { return s.root }
func (s *SegmentStorage) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.available(); err != nil {
		return err
	}
	return s.active.Sync()
}
func (s *SegmentStorage) closeResources() error {
	var result error
	if s.active != nil {
		result = errors.Join(result, s.active.Close())
		s.active = nil
	}
	if s.encoder != nil {
		result = errors.Join(result, s.encoder.Close())
		s.encoder = nil
	}
	if s.decoder != nil {
		s.decoder.Close()
		s.decoder = nil
	}
	if s.lock != nil {
		result = errors.Join(result, s.lock.Close())
		s.lock = nil
	}
	return result
}
func (s *SegmentStorage) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.stop)
	s.mu.Unlock()
	s.worker.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeResources()
}
