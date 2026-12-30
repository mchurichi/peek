package storage

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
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
	low := func(string) (int64, error) { return 0, nil }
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
