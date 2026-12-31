package storage

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
)

// SegmentStorage is a append-only log store. Each
// compressed checksummed frame is one synchronous transaction: log records,
// source progress, or a deletion. The key index refers to frame/record offsets;
// decoded log values are not retained in memory. Compaction builds a new
// generation, then commits its READY marker before retiring old generations.
type SegmentStorage struct {
	mu                sync.RWMutex
	root, gen         string
	genID             uint64
	nextFile          uint64
	active            *os.File
	activeSize, size  int64
	frames            []segmentFrame
	index             map[string]segmentRef
	checkpoints       map[string][]byte
	encoder           *zstd.Encoder
	decoder           *zstd.Decoder
	lock              *os.File
	broken            error
	integrityFailure  atomic.Pointer[segmentIntegrityFailure]
	closed            bool
	targetBytes       int64
	retentionSize     int64
	retentionDays     int
	writes            int
	lastRetention     time.Time
	retentionRetryAt  time.Time
	retentionError    string
	spaceProbe        func(string) (int64, error)
	compactedSize     int64
	reclaimPending    bool // deletion transaction still needs physical reclamation
	retirementPending bool // verified generation published, old files still need cleanup
	decodeSlots       chan struct{}
	generationCreated bool
	compactHook       func(stage string) error // test-only injected lifecycle fault; nil in normal use
	stop              chan struct{}
	worker            sync.WaitGroup
}

type segmentRef struct {
	frame, ordinal int
	ts             int64
	level          string
}

const segmentLockName = "SEGMENTS_LOCK"
const segmentReady = "PEEK-SEGMENTS-V2\n"
const segmentStaging = "PEEK-STAGING-V2\n"
const segmentStagingName = "STAGING"

func NewSegmentStorage(cfg Config) (*SegmentStorage, error) {
	return newSegmentStorage(cfg, segmentTargetBytes)
}

func newSegmentStorage(cfg Config, target int64) (*SegmentStorage, error) {
	return newSegmentStorageWithProbe(cfg, target, segmentAvailableBytes)
}

func newSegmentStorageWithProbe(cfg Config, target int64, probe func(string) (int64, error)) (*SegmentStorage, error) {
	if target < segmentHeaderSize {
		return nil, errors.New("segment target too small")
	}
	root := expandPath(cfg.DBPath)
	if err := ensureSegmentRoot(root, syncSegmentDir); err != nil {
		return nil, err
	}
	// Reject a non-segment store before writing even the lock file.
	dirs, err := segmentGenerations(root)
	if err != nil {
		return nil, err
	}
	if err = requireReadyForData(dirs); err != nil {
		return nil, err
	}
	lock, err := lockSegmentRoot(filepath.Join(root, segmentLockName))
	if err != nil {
		return nil, fmt.Errorf("lock segment database: %w", err)
	}
	s := &SegmentStorage{root: root, lock: lock, targetBytes: target, retentionSize: cfg.RetentionSize, retentionDays: cfg.RetentionDays,
		index: map[string]segmentRef{}, checkpoints: map[string][]byte{}, stop: make(chan struct{}), decodeSlots: make(chan struct{}, 2), compactedSize: -1, spaceProbe: probe}
	defer func() {
		if err != nil {
			s.closeResources()
		}
	}()
	s.encoder, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	s.decoder, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20), zstd.WithDecodeAllCapLimit(true))
	if err != nil {
		return nil, err
	}
	if err = s.openGeneration(); err != nil {
		return nil, err
	}
	if err = s.enforceRetention(); err != nil {
		// Insufficient room for a copy-on-compact rewrite is recoverable.
		// Keep a verified, unbroken existing generation accessible so the
		// user can inspect/clean it or free unrelated disk space. Any age
		// tombstone already committed remains effective. Corruption and
		// ambiguous writes/publication must still fail closed.
		if !errors.Is(err, ErrSegmentSpacePressure) || s.broken != nil {
			return nil, err
		}
		s.noteRetentionFailure(err)
		err = nil
	}
	s.worker.Go(func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				s.mu.Lock()
				if !s.closed && s.broken == nil && s.integrityFailure.Load() == nil && (s.retentionSize > 0 || s.retentionDays > 0 || s.retirementPending) {
					s.runRetention()
				}
				s.mu.Unlock()
			}
		}
	})
	return s, nil
}

// If the default home store or a nested explicit directory is new, sync
// every newly-created directory entry up to the pre-existing ancestor.
// Syncing only the immediate parent would leave a new ~/.peek directory's
// own entry unpersisted on Unix. Windows retains its documented directory
// metadata limitations.
func ensureSegmentRoot(root string, syncDir func(string) error) error {
	if root == "" {
		return errors.New("empty segment database path")
	}
	root = filepath.Clean(root)
	var missing []string
	for p := root; ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("segment database ancestor is not a directory: %s", p)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, p)
		if filepath.Dir(p) == p {
			return err
		}
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	// Deepest parent first, then sync its own entry in the next ancestor.
	for _, p := range missing {
		if err := syncDir(filepath.Dir(p)); err != nil {
			return fmt.Errorf("sync new storage directory entry: %w", err)
		}
	}
	return nil
}

type generationDir struct {
	id       uint64
	path     string
	ready    bool
	retired  bool
	nonempty bool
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

// Recognize generation ownership before ever removing its contents. The
// authoritative generation is replayed separately; unrecognized names,
// symlinks, an invalid staging marker, and holes in segment numbering are
// never silently removed, even in a supposedly retired generation.
func inspectGeneration(path string, ready, retired bool) (bool, error) {
	items, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	var names []string
	nonempty := false
	stagingSeen, stagingExact := false, false
	for _, item := range items {
		name := item.Name()
		if !item.Type().IsRegular() {
			return false, fmt.Errorf("non-regular generation entry %s", name)
		}
		info, err := item.Info()
		if err != nil {
			return false, err
		}
		switch name {
		case "READY":
			if !ready {
				return false, errors.New("generation READY changed during inventory")
			}
		case segmentStagingName:
			if info.Size() > int64(len(segmentStaging)) {
				return false, errors.New("invalid STAGING marker")
			}
			data, err := os.ReadFile(filepath.Join(path, name))
			if err != nil {
				return false, err
			}
			if !strings.HasPrefix(segmentStaging, string(data)) {
				return false, errors.New("unrecognised STAGING marker")
			}
			stagingSeen, stagingExact = true, string(data) == segmentStaging
		case "READY.tmp":
			if (ready && !retired) || info.Size() > int64(len(segmentReady)) {
				return false, errors.New("unexpected generation staging marker")
			}
			data, err := os.ReadFile(filepath.Join(path, name))
			if err != nil {
				return false, err
			}
			if !strings.HasPrefix(segmentReady, string(data)) {
				return false, errors.New("unrecognised generation staging marker")
			}
		default:
			if _, ok := parseNumberName(name, "seg-", ".dat"); !ok {
				return false, fmt.Errorf("unknown generation entry %s", name)
			}
			names = append(names, name)
			nonempty = nonempty || info.Size() > 0
		}
	}
	if stagingSeen && !stagingExact && (ready || nonempty) {
		return false, errors.New("incomplete STAGING marker with segment data")
	}
	// The absence of READY alone cannot prove a nonempty generation was
	// abandoned; an acknowledged generation may have lost its marker.
	if !ready && !retired && nonempty && !stagingExact {
		return false, errors.New("nonempty generation missing READY and STAGING; data preserved")
	}
	sort.Strings(names)
	for i, name := range names {
		if id, _ := parseNumberName(name, "seg-", ".dat"); !retired && id != uint64(i)+1 {
			return false, errors.New("missing segment file")
		}
		info, err := os.Stat(filepath.Join(path, name))
		if err != nil {
			return false, err
		}
		if !retired && info.Size() == 0 && i < len(names)-1 {
			return false, errors.New("empty sealed segment")
		}
	}
	if ready && !retired && len(names) == 0 {
		return false, errors.New("ready generation has no segment files")
	}
	// A nonempty abandoned build is removable only if its exact names and
	// frame envelopes establish ownership. This pass never truncates a file.
	// It permits a recognized interrupted final frame, not arbitrary junk.
	if (!ready || retired) && nonempty {
		for i, name := range names {
			if err := inspectStagedFrames(filepath.Join(path, name), retired || i == len(names)-1); err != nil {
				return false, err
			}
		}
	}
	return nonempty, nil
}

func inspectStagedFrames(path string, last bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	for offset := int64(0); offset < size; {
		if size-offset < segmentHeaderSize {
			if !last {
				return errors.New("torn staged sealed segment")
			}
			prefix := make([]byte, min(int64(8), size-offset))
			if _, err = f.ReadAt(prefix, offset); err != nil {
				return err
			}
			if !bytes.Equal(prefix, frameHeader(1, 1, 0)[:len(prefix)]) {
				return errors.New("unrecognised staged frame prefix")
			}
			return nil
		}
		var h [segmentHeaderSize]byte
		if _, err = f.ReadAt(h[:], offset); err != nil {
			return err
		}
		n, _, checksum, err := parseFrameHeader(h[:])
		if err != nil {
			return err
		}
		end := offset + segmentHeaderSize + int64(n)
		if end > size {
			if !last {
				return errors.New("torn staged sealed frame")
			}
			return nil
		}
		crc := crc32.New(segmentCRC)
		if _, err = io.Copy(crc, io.NewSectionReader(f, offset+segmentHeaderSize, int64(n))); err != nil {
			return err
		}
		if crc.Sum32() != checksum {
			return errors.New("corrupt staged frame")
		}
		offset = end
	}
	return nil
}

func segmentGenerations(root string) ([]generationDir, error) {
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	out := make([]generationDir, 0, len(dirs))
	ids := make(map[uint64]bool)
	for _, d := range dirs {
		if d.Name() == segmentLockName {
			if !d.Type().IsRegular() {
				return nil, errors.New("invalid segment lock file")
			}
			continue
		}
		id, ok := parseNumberName(d.Name(), "gen-", "")
		retired := false
		if !ok {
			id, ok = parseNumberName(d.Name(), "retired-", "")
			retired = ok
		}
		if !ok || !d.IsDir() || ids[id] {
			return nil, fmt.Errorf("not an empty or recognised segment store: %s", d.Name())
		}
		ids[id] = true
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
		ready := err == nil
		nonempty, err := inspectGeneration(p, ready, retired)
		if err != nil {
			return nil, fmt.Errorf("inspect generation %s: %w", d.Name(), err)
		}
		out = append(out, generationDir{id: id, path: p, ready: ready && !retired, retired: retired, nonempty: nonempty})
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
	s.generationCreated = true
	// Before any nonempty segment can appear, durably establish that this
	// directory is a staging generation, not an acknowledged lost-marker store.
	if err := writeSegmentMarker(filepath.Join(s.gen, segmentStagingName), segmentStaging); err != nil {
		return err
	}
	if err := syncSegmentDir(s.gen); err != nil {
		return err
	}
	if err := syncSegmentDir(s.root); err != nil {
		return err
	}
	s.nextFile = 1
	return s.rotate()
}

func writeSegmentMarker(path, value string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(value)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (s *SegmentStorage) finishStaging() error {
	path := filepath.Join(s.gen, segmentStagingName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(len(segmentStaging)) {
		return errors.New("invalid STAGING marker")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(data) != segmentStaging {
		return errors.New("unrecognised STAGING marker")
	}
	if err = os.Remove(path); err != nil {
		return err
	}
	return syncSegmentDir(s.gen)
}

// READY publishes a complete synced generation. Removing STAGING after
// publication (and syncing that directory) distinguishes a writable committed
// generation from a genuinely abandoned build if READY later goes missing.
func (s *SegmentStorage) markReady() error {
	path := filepath.Join(s.gen, "READY.tmp")
	if err := writeSegmentMarker(path, segmentReady); err != nil {
		return err
	}
	if err := os.Rename(path, filepath.Join(s.gen, "READY")); err != nil {
		return err
	}
	if err := syncSegmentDir(s.gen); err != nil {
		return err
	}
	if err := syncSegmentDir(s.root); err != nil {
		return err
	}
	return s.finishStaging()
}

// Rename before removing individual old files. If the process dies partway
// through deletion, the retired name explicitly identifies non-authoritative
// data, even when its marker or numbered files have already been removed.
func (s *SegmentStorage) retireGeneration(d generationDir) error {
	path := d.path
	if !d.retired {
		path = filepath.Join(s.root, numberName("retired-", d.id, ""))
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return err
			}
			return errors.New("retired generation path already exists")
		}
		if err := os.Rename(d.path, path); err != nil {
			return err
		}
		if err := syncSegmentDir(s.root); err != nil {
			return err
		}
		if s.compactHook != nil {
			if err := s.compactHook("after-retire-rename"); err != nil {
				return err
			}
		}
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	return syncSegmentDir(s.root)
}

func requireReadyForData(dirs []generationDir) error {
	for _, d := range dirs {
		if d.ready {
			return nil
		}
	}
	for _, d := range dirs {
		if d.nonempty {
			return errors.New("no READY generation; nonempty segment data preserved for recovery")
		}
	}
	return nil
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
		// No published generation and nonempty data may mean a lost READY
		// marker. Never replace or erase it with an empty database.
		if err := requireReadyForData(dirs); err != nil {
			return err
		}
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
		// If publication crashed between syncing READY and removing STAGING,
		// verify the selected generation before enabling writable state.
		if err = s.finishStaging(); err != nil {
			return err
		}
	}
	// The selected generation was opened and verified before cleaning up any
	// older committed generation or abandoned incomplete compaction.
	for _, d := range dirs {
		if d.id != s.genID {
			if err = s.retireGeneration(d); err != nil {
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
	// A READY generation with STAGING still present has never accepted
	// post-publication writes; all replacement frames must be complete.
	// Truncating its final frame would discard previously acknowledged
	// records/checkpoints and then retire the intact old generation.
	_, stageErr := os.Lstat(filepath.Join(s.gen, segmentStagingName))
	if stageErr != nil && !errors.Is(stageErr, os.ErrNotExist) {
		return stageErr
	}
	allowTailRepair := errors.Is(stageErr, os.ErrNotExist)
	files, err := os.ReadDir(s.gen)
	if err != nil {
		return err
	}
	var names []string
	for _, f := range files {
		if f.Name() == "READY" || f.Name() == segmentStagingName {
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
		end, err := s.replayFile(f, path, last && allowTailRepair)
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

func (s *SegmentStorage) replayFile(f *os.File, path string, allowRepair bool) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	offset := int64(0)
	truncate := func() (int64, error) {
		if !allowRepair {
			return 0, errors.New("incomplete frame in sealed or unpublished-write generation")
		}
		if err := f.Truncate(offset); err != nil {
			return 0, err
		}
		return offset, f.Sync()
	}
	var scratch segmentReplayScratch
	for offset < size {
		if size-offset < segmentHeaderSize {
			// Only a recognizable partial final header is a torn append.
			// Arbitrary extra bytes may be corruption: preserve and fail closed.
			prefix := make([]byte, min(int64(8), size-offset))
			if _, err = f.ReadAt(prefix, offset); err != nil {
				return 0, err
			}
			if !bytes.Equal(prefix, frameHeader(1, 1, 0)[:len(prefix)]) {
				return 0, errors.New("unrecognised torn frame prefix")
			}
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
		tx, err := readSegmentFrameWithScratch(f, meta, s.decoder, &scratch)
		if err != nil {
			return 0, err
		}
		s.apply(tx, meta)
		offset = end
	}
	return offset, nil
}

// Refuse a complete encoded frame before rotation or WriteAt if the disk
// cannot safely accommodate it. This is a best-effort preflight, not an
// operating-system reservation; unexpected write/sync errors remain fatal.
// When automatic retention is active, new log records also preserve room
// for a compacted generation. Metadata/deletion frames retain the smaller
// floor so an explicit logical cleanup is possible under pressure.
func (s *SegmentStorage) appendPreflight(n int64, hasRecords bool) error {
	free, err := s.measureFreeSpace()
	if err != nil {
		return err
	}
	required := n + (1 << 20)
	if hasRecords && (s.retentionSize > 0 || s.retentionDays > 0) {
		if s.size > math.MaxInt64-n {
			return ErrSegmentSpacePressure
		}
		projected := s.size + n
		headroom := max(int64(8<<20), projected/10)
		if projected > math.MaxInt64-headroom-n {
			return ErrSegmentSpacePressure
		}
		required = max(required, n+projected+headroom)
	}
	if free < required {
		return fmt.Errorf("%w: append requires %d available bytes (including safety headroom), have %d; free disk space and retry", ErrSegmentSpacePressure, required, free)
	}
	return nil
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
	if err = s.appendPreflight(n, len(tx.records) > 0); err != nil {
		return err
	}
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

// Readers detect corruption while holding the generation read lock. Store
// an immutable first integrity failure atomically before releasing that
// lock; a waiting writer then fails its availability check before writing.
// Do not try to upgrade the read lock, which can deadlock queued writers.
type segmentIntegrityFailure struct{ err error }

func (s *SegmentStorage) failIntegrity(err error) error {
	s.integrityFailure.CompareAndSwap(nil, &segmentIntegrityFailure{err: err})
	return fmt.Errorf("segment integrity failure; reopen database: %w", err)
}

func (s *SegmentStorage) available() error {
	if s.closed {
		return errors.New("segment database closed")
	}
	if s.broken != nil {
		return fmt.Errorf("segment database needs reopening: %w", s.broken)
	}
	if failure := s.integrityFailure.Load(); failure != nil {
		return fmt.Errorf("segment integrity failure; reopen database: %w", failure.err)
	}
	return nil
}

// apply retains owned strings and cloned checkpoint state only; replay may
// reuse the raw decoded frame bytes immediately after this returns.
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
			s.reclaimPending = true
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
	// Byte pressure prompts maintenance before the 1,000-write or periodic
	// trigger; throttle early checks so a tight target does not compact on
	// every write. The target remains soft, including compaction overlap.
	urgent := s.retentionSize > 0 && len(s.index) > 0 && s.size > s.retentionSize && s.size-s.retentionSize > max(s.targetBytes, s.retentionSize/4) && time.Since(s.lastRetention) >= 100*time.Millisecond
	if s.writes/1000 != before/1000 || urgent {
		s.runRetention()
	}
}

// Keep retention failure visible without repeatedly rebuilding or emitting
// the same error on every ingestion under sustained pressure.
func (s *SegmentStorage) runRetention() {
	if time.Now().Before(s.retentionRetryAt) {
		return
	}
	if err := s.enforceRetention(); err != nil {
		s.noteRetentionFailure(err)
		return
	}
	s.retentionError = ""
	s.retentionRetryAt = time.Time{}
}

func (s *SegmentStorage) noteRetentionFailure(err error) {
	if err.Error() != s.retentionError {
		log.Printf("segment retention: %v", err)
	}
	s.retentionError = err.Error()
	s.retentionRetryAt = time.Now().Add(5 * time.Second)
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.available(); err != nil {
		return err
	}
	if !bytes.Equal(s.checkpoints[path], previous) {
		return ErrStaleCheckpoint
	}
	records := make([]segmentRecord, 0, len(entries))
	for _, e := range entries {
		r, err := makeSegmentRecord(e)
		if err != nil {
			return err
		}
		records = append(records, r)
	}
	tx := segmentTxn{records: records, checkpoints: []segmentCheckpoint{{path: path, state: next}}}
	if err := s.append(tx); err != nil {
		return err
	}
	s.afterWrites(max(1, len(entries)))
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
	if err := s.append(segmentTxn{checkpoints: []segmentCheckpoint{{path: path}}}); err != nil {
		return err
	}
	s.afterWrites(1)
	return nil
}

func (s *SegmentStorage) GetDBPath() string { return s.root }
func (s *SegmentStorage) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.available(); err != nil {
		return err
	}
	if err := s.active.Sync(); err != nil {
		s.broken = err
		return fmt.Errorf("segment sync uncertain; reopen database: %w", err)
	}
	return nil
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
