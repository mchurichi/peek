package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func TestSegmentFrameVersionCodecAndMetadata(t *testing.T) {
	h := frameHeader(100, 200, 12345)
	n, raw, crc, err := parseFrameHeader(h)
	if err != nil || n != 100 || raw != 200 || crc != 12345 {
		t.Fatalf("header roundtrip: %d %d %d %v", n, raw, crc, err)
	}
	for _, tc := range []struct {
		name   string
		at     int
		value  byte
		fixCRC bool
	}{
		{"magic", 0, 0, true},
		{"version", 4, 2, true},
		{"codec", 5, 99, true},
		{"flags", 6, 1, true},
		{"header length bitflip", 8, 101, false},
		{"header payload checksum bitflip", 16, 0, false},
		{"header crc bitflip", 20, h[20] ^ 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := bytes.Clone(h)
			v[tc.at] = tc.value
			if tc.fixCRC {
				binary.LittleEndian.PutUint32(v[20:24], crc32.Checksum(v[:20], segmentCRC))
			}
			if _, _, _, err := parseFrameHeader(v); err == nil {
				t.Fatal("accepted unsupported/corrupted header")
			}
		})
	}
	if _, _, _, err := parseFrameHeader(frameHeader(segmentMaxEncoded+1, 200, 0)); err == nil {
		t.Fatal("accepted oversized encoded payload")
	}
	if _, _, _, err := parseFrameHeader(frameHeader(100, segmentMaxFrame+1, 0)); err == nil {
		t.Fatal("accepted oversized decoded payload")
	}
	if _, _, _, err := parseFrameHeader(h[:len(h)-1]); err == nil {
		t.Fatal("accepted incomplete header")
	}
}

func TestSegmentTypedRecordsAndLogExtensions(t *testing.T) {
	log, err := makeSegmentRecord(&LogEntry{
		ID: "unique", Timestamp: time.Unix(1_700_000_000, 0).UTC(),
		Level: "INFO", Message: "test", Fields: map[string]any{"extra": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	// unknown optional extension tag 7 with 3 opaque bytes
	log.extension = []byte{7, 0, 3, 0, 0, 0, 17, 42, 99}
	tx := segmentTxn{records: []segmentRecord{log}, checkpoints: []segmentCheckpoint{{path: "source", state: []byte("offset")}}}
	data, err := encodeSegmentTxn(tx)
	if err != nil {
		t.Fatal(err)
	}
	round, err := decodeSegmentTxn(data)
	if err != nil || len(round.records) != 1 || len(round.checkpoints) != 1 || !bytes.Equal(round.records[0].extension, log.extension) {
		t.Fatalf("roundtrip: %+v %v", round, err)
	}
	encodedAgain, err := encodeSegmentTxn(round)
	if err != nil || !bytes.Equal(data, encodedAgain) {
		t.Fatalf("encoded round-trip: %v", err)
	}
	// transaction version + uint32 count, then record type/version/flags/len
	for _, tc := range []struct {
		name  string
		at    int
		value byte
	}{
		{"transaction version", 0, 2},
		{"metrics reserved", 5, 2},
		{"trace reserved", 5, 3},
		{"future type", 5, 99},
		{"future record version", 6, 2},
		{"record flags", 7, 1},
		{"record length", 9, 0xff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := bytes.Clone(data)
			bad[tc.at] = tc.value
			if _, err := decodeSegmentTxn(bad); err == nil {
				t.Fatal("accepted invalid format")
			}
		})
	}
	for _, ext := range [][]byte{{7, 0x80, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0}, {7, 0, 5, 0, 0, 0, 1}} {
		bad := log
		bad.extension = ext
		if _, err := encodeSegmentTxn(segmentTxn{records: []segmentRecord{bad}}); err == nil {
			t.Fatal("accepted unsupported/truncated extension")
		}
	}
	for i := 0; i < len(data); i++ {
		if _, err := decodeSegmentTxn(data[:i]); err == nil {
			t.Fatalf("accepted truncated transaction of %d bytes", i)
		}
	}
	// Future optional data must survive on-disk compaction and restart.
	path := t.TempDir()
	s, err := NewSegmentStorage(Config{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.mu.Lock()
	err = s.append(tx)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CompactDatabaseFully(); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewSegmentStorage(Config{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var seen bool
	s.mu.RLock()
	err = s.scanLive(nil, func(r segmentRecord) error {
		seen = true
		if !bytes.Equal(r.extension, log.extension) {
			t.Fatalf("extension lost: %x", r.extension)
		}
		return nil
	})
	s.mu.RUnlock()
	if err != nil || !seen {
		t.Fatalf("reopened record: %v seen=%t", err, seen)
	}
}

func TestSegmentRejectsUnsupportedGenerationMarkerWithoutMutation(t *testing.T) {
	root := t.TempDir()
	gen := filepath.Join(root, numberName("gen-", 1, ""))
	if err := os.Mkdir(gen, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(gen, "READY")
	contents := []byte("PEEK-SEGMENTS-V1\n")
	if err := os.WriteFile(marker, contents, 0600); err != nil {
		t.Fatal(err)
	}
	if s, err := NewSegmentStorage(Config{DBPath: root}); err == nil {
		s.Close()
		t.Fatal("opened incompatible generation")
	}
	out, err := os.ReadFile(marker)
	if err != nil || !bytes.Equal(out, contents) {
		t.Fatalf("marker altered: %q %v", out, err)
	}
	if _, err = os.Stat(filepath.Join(root, segmentLockName)); !os.IsNotExist(err) {
		t.Fatalf("lock created in incompatible directory: %v", err)
	}
}

func TestSegmentEncodedPayloadLengthBound(t *testing.T) {
	// Valid compressed payload bigger than its declared decoded length:
	// the decoder's cap prevents expansion past the declared bound.
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20), zstd.WithDecodeAllCapLimit(true))
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	raw := bytes.Repeat([]byte{42}, 1<<20)
	block := enc.EncodeAll(raw, nil)
	sum := crc32.Checksum(block, segmentCRC)
	f, err := os.CreateTemp(t.TempDir(), "frame")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.Write(append(frameHeader(len(block), 5, sum), block...)); err != nil {
		t.Fatal(err)
	}
	if _, err = readSegmentFrame(f, segmentFrame{encoded: len(block), raw: 5, checksum: sum}, dec); err == nil {
		t.Fatal("accepted mismatching declared decoded length")
	}
}

func FuzzSegmentTypedRecordDecoder(f *testing.F) {
	r, err := makeSegmentRecord(&LogEntry{ID: "seed", Timestamp: time.Unix(1_700_000_000, 0), Message: "seed"})
	if err != nil {
		f.Fatal(err)
	}
	data, err := encodeSegmentTxn(segmentTxn{records: []segmentRecord{r}})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(data)
	f.Add([]byte{1, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > segmentMaxFrame {
			t.Skip()
		}
		tx, err := decodeSegmentTxn(data)
		if err != nil {
			return
		}
		round, err := encodeSegmentTxn(tx)
		if err != nil {
			t.Fatalf("accepted transaction cannot be written: %v", err)
		}
		if _, err = decodeSegmentTxn(round); err != nil {
			t.Fatalf("roundtrip: %v", err)
		}
	})
}

func TestSegmentLogKeySignedChronology(t *testing.T) {
	times := []int64{-1 << 63, -1_000_000_000_000, -1, 0, 9, 10, 999_999_999_999_999_999, 1_000_000_000_000_000_000, 1<<63 - 1}
	for i := 1; i < len(times); i++ {
		if a, b := segmentLogKey(times[i-1], "zzz"), segmentLogKey(times[i], "aaa"); a >= b {
			t.Fatalf("wrong signed-order %d,%d: %q >= %q", times[i-1], times[i], a, b)
		}
	}
	if segmentLogKey(0, "A") >= segmentLogKey(0, "B") {
		t.Fatal("tie ID order wrong")
	}
	if _, err := makeSegmentRecord(&LogEntry{ID: "out-of-range", Timestamp: time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC)}); err == nil {
		t.Fatal("accepted wrapped timestamp")
	}
}

func TestSegmentCorruptedHeaderMustNotTruncateAcknowledgedData(t *testing.T) {
	path := t.TempDir()
	s, err := NewSegmentStorage(Config{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	entry := &LogEntry{ID: "acked", Timestamp: time.Unix(1_700_000_000, 0).UTC(), Message: "persisted"}
	if err = s.Store(entry); err != nil {
		t.Fatal(err)
	}
	active := s.active.Name()
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(active)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) < segmentHeaderSize {
		t.Fatal("missing frame")
	}
	// Simulate a corrupted length in a complete, acknowledged frame. A
	// reader that trusts the length might mistake the payload for torn tail.
	damaged := bytes.Clone(before)
	binary.LittleEndian.PutUint32(damaged[8:12], uint32(len(before)+1000))
	if err = os.WriteFile(active, damaged, 0600); err != nil {
		t.Fatal(err)
	}
	if reopened, err := NewSegmentStorage(Config{DBPath: path}); err == nil {
		reopened.Close()
		t.Fatal("opened corrupt acknowledged header")
	}
	observed, err := os.ReadFile(active)
	if err != nil || !bytes.Equal(observed, damaged) {
		t.Fatalf("corrupt frame silently altered: %d %v", len(observed), err)
	}
}

func TestSegmentLostNewestMarkerWithOlderReadyFailsClosed(t *testing.T) {
	root := t.TempDir()
	_, oldID := seedCompactionFixture(t, root)
	runInterruptedCompaction(t, root, "after-ready")
	dirs, err := segmentGenerations(root)
	if err != nil || len(dirs) != 2 || !dirs[1].ready {
		t.Fatalf("expected two ready generations: %+v %v", dirs, err)
	}
	newest := dirs[1].path
	if _, err = os.Stat(filepath.Join(newest, segmentStagingName)); !os.IsNotExist(err) {
		t.Fatalf("published generation still staging: %v", err)
	}
	if err = os.Remove(filepath.Join(newest, "READY")); err != nil {
		t.Fatal(err)
	}
	if reopened, err := NewSegmentStorage(Config{DBPath: root}); err == nil {
		reopened.Close()
		t.Fatal("fell back to older READY and risked acknowledged data")
	}
	if _, err = os.Stat(newest); err != nil {
		t.Fatal("newer unready generation removed")
	}
	if _, err = os.Stat(filepath.Join(root, numberName("gen-", oldID, ""), "READY")); err != nil {
		t.Fatal("older generation changed")
	}
}

func TestSegmentReadyWithStagingIsFinalizedBeforeWrites(t *testing.T) {
	root := t.TempDir()
	_, _ = seedCompactionFixture(t, root)
	runInterruptedCompaction(t, root, "after-ready")
	dirs, err := segmentGenerations(root)
	if err != nil || len(dirs) != 2 {
		t.Fatalf("expected committed replacement: %+v %v", dirs, err)
	}
	newest := dirs[1].path
	if err = os.WriteFile(filepath.Join(newest, segmentStagingName), []byte(segmentStaging), 0600); err != nil {
		t.Fatal(err)
	}
	s := openSegmentTest(t, root, 600)
	defer s.Close()
	if s.gen != newest {
		t.Fatal("did not select newest READY")
	}
	if _, err = os.Stat(filepath.Join(newest, segmentStagingName)); !os.IsNotExist(err) {
		t.Fatal("STAGING not cleared before writable")
	}
	segmentIDs(t, s, "b", "c")
	if err = s.CommitSource("app", []byte("offset-30"), []byte("offset-40"), []*LogEntry{segmentTestEntry("d", time.Date(2026, 1, 1, 0, 0, 3, 0, time.UTC), "WARN")}); err != nil {
		t.Fatal(err)
	}
}

func TestSegmentInterruptedRetiredDeletionAllowsRecovery(t *testing.T) {
	root := t.TempDir()
	_, oldID := seedCompactionFixture(t, root)
	runInterruptedCompaction(t, root, "after-retire-rename")
	retired := filepath.Join(root, numberName("retired-", oldID, ""))
	// A partial RemoveAll can leave a gap in sequence and no READY;
	// the explicit retired name cannot supersede the verified current READY.
	if err := os.Remove(filepath.Join(retired, "READY")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(retired, numberName("seg-", 1, ".dat"))); err != nil {
		t.Fatal(err)
	}
	s := openSegmentTest(t, root, 600)
	defer s.Close()
	segmentIDs(t, s, "b", "c")
	if _, err := os.Stat(retired); !os.IsNotExist(err) {
		t.Fatalf("retired partial directory not cleaned: %v", err)
	}
}

func TestSegmentAgeReclaimResumesAfterPressureAndRestart(t *testing.T) {
	root := t.TempDir()
	s := openSegmentTest(t, root, 600)
	now := time.Now().UTC()
	if err := s.CommitSource("app", nil, []byte("offset"), []*LogEntry{segmentTestEntry("old", now.Add(-48*time.Hour), "INFO"), segmentTestEntry("new", now, "INFO")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	low := func(string) (int64, error) { return 2 << 20, nil }
	cfg := Config{DBPath: root, RetentionDays: 1}
	for i := 0; i < 2; i++ {
		var err error
		s, err = newSegmentStorageWithProbe(cfg, 600, low)
		if err != nil {
			t.Fatal(err)
		}
		segmentIDs(t, s, "new")
		s.mu.RLock()
		pending, pressure := s.reclaimPending, s.retentionError
		s.mu.RUnlock()
		if !pending || pressure == "" {
			t.Fatal("pending age reclaim lost when pressure/restart")
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	free := func(string) (int64, error) { return 1 << 30, nil }
	s, err := newSegmentStorageWithProbe(cfg, 600, free)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	segmentIDs(t, s, "new")
	s.mu.RLock()
	pending, gen := s.reclaimPending, s.genID
	s.mu.RUnlock()
	if pending || gen <= 1 {
		t.Fatal("expired frames were not reclaimed after space recovered")
	}
	if cp, err := s.SourceCheckpoint("app"); err != nil || !bytes.Equal(cp, []byte("offset")) {
		t.Fatalf("checkpoint lost %q %v", cp, err)
	}
}

func TestSegmentAppendPressureDoesNotAdvanceOrPoison(t *testing.T) {
	root := t.TempDir()
	s := openSegmentTest(t, root, 600)
	defer s.Close()
	now := time.Now()
	if err := s.CommitSource("source", nil, []byte(" offset1"), []*LogEntry{segmentTestEntry("first", now, "INFO")}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	before, active, gen := s.size, s.active.Name(), s.genID
	s.spaceProbe = func(string) (int64, error) { return 0, nil }
	s.mu.Unlock()
	entry := segmentTestEntry("second", now.Add(time.Second), "INFO")
	if err := s.CommitSource("source", []byte(" offset1"), []byte(" offset2"), []*LogEntry{entry}); !errors.Is(err, ErrSegmentSpacePressure) {
		t.Fatalf("expected recoverable append pressure: %v", err)
	}
	if err := s.Store(entry); !errors.Is(err, ErrSegmentSpacePressure) {
		t.Fatalf("expected space pressure from stdin-style store: %v", err)
	}
	s.mu.RLock()
	size, path, newGen, broken := s.size, s.active.Name(), s.genID, s.broken
	s.mu.RUnlock()
	if size != before || path != active || gen != newGen || broken != nil {
		t.Fatal("space refusal changed storage or poisoned it")
	}
	segmentIDs(t, s, "first")
	if cp, err := s.SourceCheckpoint("source"); err != nil || !bytes.Equal(cp, []byte(" offset1")) {
		t.Fatalf("checkpoint changed %q %v", cp, err)
	}
	s.mu.Lock()
	s.spaceProbe = func(string) (int64, error) { return 1 << 30, nil }
	s.mu.Unlock()
	if err := s.CommitSource("source", []byte(" offset1"), []byte(" offset2"), []*LogEntry{entry}); err != nil {
		t.Fatal(err)
	}
	segmentIDs(t, s, "first", "second")
	if cp, err := s.SourceCheckpoint("source"); err != nil || !bytes.Equal(cp, []byte(" offset2")) {
		t.Fatalf("checkpoint not advanced after retry %q %v", cp, err)
	}
}

func TestSegmentRetentionAppendReservesCompactionRoom(t *testing.T) {
	root := t.TempDir()
	s := openSegmentTest(t, root, 600)
	defer s.Close()
	s.mu.Lock()
	s.retentionSize = 100 << 20
	s.spaceProbe = func(string) (int64, error) { return 2 << 20, nil }
	s.mu.Unlock()
	if err := s.Store(segmentTestEntry("keep", time.Now(), "INFO")); !errors.Is(err, ErrSegmentSpacePressure) {
		t.Fatalf("append bypassed retention rewrite reserve: %v", err)
	}
	if err := s.CommitSource("source", nil, []byte("metadata"), nil); err != nil {
		t.Fatalf("small checkpoint should fit fixed floor: %v", err)
	}
	segmentIDs(t, s)
}

func TestSegmentRetirementFailureRetriesWithoutAnotherRewrite(t *testing.T) {
	root := t.TempDir()
	_, oldID := seedCompactionFixture(t, root)
	s := openSegmentTest(t, root, 600)
	defer s.Close()
	s.compactHook = func(stage string) error {
		if stage == "after-retire-rename" {
			return errors.New("injected retirement interruption")
		}
		return nil
	}
	if _, err := s.CompactDatabaseFully(); err == nil {
		t.Fatal("expected partial cleanup failure")
	}
	retired := filepath.Join(root, numberName("retired-", oldID, ""))
	s.mu.Lock()
	gen := s.genID
	pending := s.retirementPending
	s.compactHook = nil
	s.retentionRetryAt = time.Time{}
	s.mu.Unlock()
	if !pending || gen <= oldID {
		t.Fatal("current generation not published or pending cleanup lost")
	}
	if _, err := os.Stat(retired); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.runRetention()
	pending = s.retirementPending
	after := s.genID
	s.mu.Unlock()
	if pending || after != gen {
		t.Fatal("cleanup retried by rewrite or remained pending")
	}
	if _, err := os.Stat(retired); !os.IsNotExist(err) {
		t.Fatalf("retired physical files remain: %v", err)
	}
	segmentIDs(t, s, "b", "c")
}

func TestSegmentPublishedStagingCannotTruncateIncompleteCheckpoint(t *testing.T) {
	root := t.TempDir()
	_, oldID := seedCompactionFixture(t, root)
	runInterruptedCompaction(t, root, "after-ready")
	dirs, err := segmentGenerations(root)
	if err != nil || len(dirs) != 2 || !dirs[1].ready {
		t.Fatalf("expected two ready generations: %+v %v", dirs, err)
	}
	newest := dirs[1].path
	if err = os.WriteFile(filepath.Join(newest, segmentStagingName), []byte(segmentStaging), 0600); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(newest)
	if err != nil {
		t.Fatal(err)
	}
	var final string
	for _, f := range files {
		if _, ok := parseNumberName(f.Name(), "seg-", ".dat"); ok {
			final = filepath.Join(newest, f.Name())
		}
	}
	if final == "" {
		t.Fatal("missing frame")
	}
	original, err := os.ReadFile(final)
	if err != nil || len(original) <= segmentHeaderSize {
		t.Fatalf("final checkpoint frame %v", err)
	}
	damaged := original[:len(original)-1]
	if err = os.Truncate(final, int64(len(damaged))); err != nil {
		t.Fatal(err)
	}
	if s, err := NewSegmentStorage(Config{DBPath: root}); err == nil {
		s.Close()
		t.Fatal("repaired a published replacement and lost acknowledged checkpoint")
	}
	observed, err := os.ReadFile(final)
	if err != nil || !bytes.Equal(observed, damaged) {
		t.Fatal("damaged frame altered")
	}
	if _, err = os.Stat(filepath.Join(newest, segmentStagingName)); err != nil {
		t.Fatal("STAGING cleared on corrupt replacement")
	}
	if _, err = os.Stat(filepath.Join(root, numberName("gen-", oldID, ""), "READY")); err != nil {
		t.Fatal("intact older generation retired")
	}
}

func corruptSegmentLiveFrame(t *testing.T, s *SegmentStorage) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.frames[len(s.frames)-1]
	f, err := os.OpenFile(m.file, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var b [1]byte
	if _, err = f.ReadAt(b[:], m.offset+segmentHeaderSize); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x40
	if _, err = f.WriteAt(b[:], m.offset+segmentHeaderSize); err != nil {
		t.Fatal(err)
	}
	if err = f.Sync(); err != nil {
		t.Fatal(err)
	}
}

func TestSegmentKnownLiveCorruptionPoisonsAllReadsAndWrites(t *testing.T) {
	for _, op := range []string{"query", "fields", "scan", "compaction"} {
		t.Run(op, func(t *testing.T) {
			root := t.TempDir()
			s := openSegmentTest(t, root, 600)
			defer s.Close()
			if err := s.CommitSource("app", nil, []byte("offset1"), []*LogEntry{segmentTestEntry("acked", time.Now(), "INFO")}); err != nil {
				t.Fatal(err)
			}
			corruptSegmentLiveFrame(t, s)
			var err error
			switch op {
			case "query":
				_, _, err = s.Query(AllFilter{}, 10, 0)
			case "fields":
				_, err = s.GetFields(time.Time{}, time.Time{})
			case "scan":
				err = s.Scan(func(*LogEntry) error { return nil })
			case "compaction":
				_, err = s.CompactDatabaseFully()
			}
			if err == nil || s.integrityFailure.Load() == nil {
				t.Fatalf("%s failed to poison: %v", op, err)
			}
			s.mu.RLock()
			before := s.size
			s.mu.RUnlock()
			if err = s.CommitSource("app", []byte("offset1"), []byte("offset2"), []*LogEntry{segmentTestEntry("lost", time.Now(), "WARN")}); err == nil {
				t.Fatal("acknowledged write behind known corruption")
			}
			if err = s.Store(segmentTestEntry("also-lost", time.Now(), "INFO")); err == nil {
				t.Fatal("stdin write behind corruption")
			}
			s.mu.RLock()
			after := s.size
			cp := bytes.Clone(s.checkpoints["app"])
			s.mu.RUnlock()
			if before != after || !bytes.Equal(cp, []byte("offset1")) {
				t.Fatalf("checkpoint or bytes changed: %d %d %q", before, after, cp)
			}
			if _, err = s.GetStats(); err == nil {
				t.Fatal("poisoned store reported available")
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			if reopened, err := NewSegmentStorage(Config{DBPath: root}); err == nil {
				reopened.Close()
				t.Fatal("corrupt committed data reopened")
			}
		})
	}
}

func TestSegmentIntegrityPoisonPrecedesQueuedWriter(t *testing.T) {
	s := openSegmentTest(t, t.TempDir(), 600)
	defer s.Close()
	now := time.Now()
	if err := s.CommitSource("app", nil, []byte("one"), []*LogEntry{segmentTestEntry("first", now, "INFO")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store(segmentTestEntry("corrupt", now.Add(time.Second), "INFO")); err != nil {
		t.Fatal(err)
	}
	corruptSegmentLiveFrame(t, s)
	f := &gatedSegmentFilter{entered: make(chan struct{}), release: make(chan struct{})}
	defer func() {
		select {
		case <-f.release:
		default:
			close(f.release)
		}
	}()
	queryDone := make(chan error, 1)
	writerDone := make(chan error, 1)
	go func() { _, _, err := s.Query(f, 10, 0); queryDone <- err }()
	select {
	case <-f.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("query did not begin")
	}
	go func() {
		writerDone <- s.CommitSource("app", []byte("one"), []byte("two"), []*LogEntry{segmentTestEntry("later", now.Add(2*time.Second), "INFO")})
	}()
	close(f.release)
	select {
	case err := <-queryDone:
		if err == nil {
			t.Fatal("query ignored corruption")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("query deadlocked")
	}
	select {
	case err := <-writerDone:
		if err == nil {
			t.Fatal("queued writer acknowledged behind known corruption")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("writer deadlocked")
	}
	s.mu.RLock()
	cp := bytes.Clone(s.checkpoints["app"])
	s.mu.RUnlock()
	if !bytes.Equal(cp, []byte("one")) {
		t.Fatal("queued writer advanced checkpoint")
	}
}

func TestSegmentNewNestedRootSyncsAllNewParentEntries(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "new-home", "new-peek", "segments")
	var synced []string
	if err := ensureSegmentRoot(root, func(p string) error { synced = append(synced, p); return nil }); err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(parent, "new-home", "new-peek"), filepath.Join(parent, "new-home"), parent}
	if !reflect.DeepEqual(synced, want) {
		t.Fatalf("synced directories %v want %v", synced, want)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatal(err)
	}
	synced = nil
	if err := ensureSegmentRoot(root, func(p string) error { synced = append(synced, p); return nil }); err != nil || len(synced) != 0 {
		t.Fatalf("existing root needlessly recreated/synced: %v %v", synced, err)
	}
}

func TestSegmentExplicitSyncFailureRequiresReopen(t *testing.T) {
	root := t.TempDir()
	s := openSegmentTest(t, root, 600)
	now := time.Now()
	if err := s.Store(segmentTestEntry("acked", now, "INFO")); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	if err := s.active.Close(); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()
	if err := s.Sync(); err == nil {
		t.Fatal("expected ambiguous sync failure")
	}
	if err := s.Store(segmentTestEntry("must-not-ack", now.Add(time.Second), "INFO")); err == nil {
		t.Fatal("accepted write behind sync failure")
	}
	_ = s.Close() // the test deliberately closed the active descriptor
	s = openSegmentTest(t, root, 600)
	defer s.Close()
	segmentIDs(t, s, "acked")
}
