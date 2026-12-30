package storage

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func segmentTestEntry(id string, ts time.Time, level string) *LogEntry {
	return &LogEntry{ID: id, Timestamp: ts, Level: level, Message: "message " + id,
		Fields: map[string]any{"service": "edge", "nested": map[string]any{"ok": true, "values": []any{"café", float64(42)}}},
		Raw:    "raw " + id}
}
func openSegmentTest(t *testing.T, path string, target int64) *SegmentStorage {
	t.Helper()
	s, err := newSegmentStorage(Config{DBPath: path}, target)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func segmentIDs(t *testing.T, s interface {
	Query(Filter, int, int) ([]*LogEntry, int, error)
}, want ...string) {
	t.Helper()
	entries, n, err := s.Query(AllFilter{}, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.ID)
	}
	if n != len(want) || len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
		t.Fatalf("got %d %v want %v", n, got, want)
	}
}
func TestSegmentParityCheckpointOrderAndMaintenance(t *testing.T) {
	root := t.TempDir()
	s := openSegmentTest(t, root, 500)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	first := segmentTestEntry("a", base, "DEBUG")
	second := segmentTestEntry("b", base, "INFO")
	third := segmentTestEntry("c", base.Add(time.Second), "ERROR")
	source := filepath.Join(t.TempDir(), "app.log")
	second.Source = &FileSource{Name: "app.log", Path: source, Generation: "generation", Offset: 0, End: 10}
	if err := s.Store(third); err != nil {
		t.Fatal(err)
	}
	if err := s.Store(first); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitSource(source, nil, []byte("checkpoint-1"), []*LogEntry{second}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitSource(source, nil, []byte("stale"), []*LogEntry{third}); !errors.Is(err, ErrStaleCheckpoint) {
		t.Fatalf("stale checkpoint: %v", err)
	}
	duplicate := segmentTestEntry("b", base, "WARN")
	duplicate.Source = second.Source
	if err := s.CommitSource(source, []byte("checkpoint-1"), []byte("checkpoint-2"), []*LogEntry{duplicate}); err != nil {
		t.Fatal(err)
	}
	segmentIDs(t, s, "a", "b", "c")
	got, n, err := s.QueryWithTimeRange(AllFilter{}, &TimeRange{Start: base, End: base}, 1, 1)
	if err != nil || n != 2 || len(got) != 1 || !reflect.DeepEqual(got[0], duplicate) {
		t.Fatalf("bound/order/value: %v %d %#v", err, n, got)
	}
	got, n, err = s.Query(LevelFilter{Level: "WARN"}, 1, 0)
	if err != nil || n != 1 || len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("filter: %v %d %#v", err, n, got)
	}
	var ordered []string
	if err = s.Scan(func(e *LogEntry) error { ordered = append(ordered, e.ID); return nil }); err != nil || !reflect.DeepEqual(ordered, []string{"a", "b", "c"}) {
		t.Fatalf("scan %v %v", ordered, err)
	}
	stats, err := s.GetStats()
	if err != nil || stats.TotalLogs != 3 || stats.Levels["WARN"] != 1 || stats.Levels["INFO"] != 0 {
		t.Fatalf("stats %#v %v", stats, err)
	}
	fields, err := s.GetFields(base, base)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, f := range fields {
		have[f.Name] = true
	}
	for _, k := range []string{"level", "message", "timestamp", "service", "nested", "@source.name", "@source.offset"} {
		if !have[k] {
			t.Fatalf("missing %s: %v", k, fields)
		}
	}
	state, err := s.SourceCheckpoint(source)
	if err != nil {
		t.Fatal(err)
	}
	state[0] = 'x'
	state, _ = s.SourceCheckpoint(source)
	if string(state) != "checkpoint-2" {
		t.Fatal("checkpoint alias")
	}
	if len(s.frames) < 4 || s.nextFile <= 2 {
		t.Fatalf("rotation not exercised: frames=%d files=%d", len(s.frames), s.nextFile)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openSegmentTest(t, root, 500)
	segmentIDs(t, s, "a", "b", "c")
	state, _ = s.SourceCheckpoint(source)
	if string(state) != "checkpoint-2" {
		t.Fatalf("replayed state %q", state)
	}
	if n, err = s.DeleteByLevel("DEBUG"); err != nil || n != 1 {
		t.Fatalf("delete level: %d %v", n, err)
	}
	if n, err = s.DeleteOlderThan(base.Add(time.Second)); err != nil || n != 1 {
		t.Fatalf("delete older: %d %v", n, err)
	}
	segmentIDs(t, s, "c")
	compaction, err := s.CompactDatabaseFully()
	if err != nil || compaction.Passes != 1 {
		t.Fatalf("compact %#v %v", compaction, err)
	}
	if s.genID <= 1 {
		t.Fatal("generation did not advance")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openSegmentTest(t, root, 500)
	segmentIDs(t, s, "c")
	state, _ = s.SourceCheckpoint(source)
	if string(state) != "checkpoint-2" {
		t.Fatal("compaction lost checkpoint")
	}
	if n, err = s.DeleteAll(); err != nil || n != 1 {
		t.Fatalf("clear: %v %v", n, err)
	}
	segmentIDs(t, s)
	state, _ = s.SourceCheckpoint(source)
	if string(state) != "checkpoint-2" {
		t.Fatal("delete all lost checkpoint")
	}
	if err = s.ResetSource(source); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openSegmentTest(t, root, 500)
	defer s.Close()
	segmentIDs(t, s)
	state, err = s.SourceCheckpoint(source)
	if err != nil || state != nil {
		t.Fatalf("reset replay %q %v", state, err)
	}
}

func TestSegmentTornTailAndCorruption(t *testing.T) {
	root := t.TempDir()
	s := openSegmentTest(t, root, 500)
	ts := time.Now().UTC()
	e := segmentTestEntry("a", ts, "INFO")
	if err := s.Store(e); err != nil {
		t.Fatal(err)
	}
	path := s.active.Name()
	end := s.activeSize
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate interruption after a partial frame header/payload.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	h := frameHeader(100, 200, 12345)
	if _, err = f.Write(append(h, []byte("partial")...)); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	s = openSegmentTest(t, root, 500)
	segmentIDs(t, s, "a")
	if s.activeSize != end {
		t.Fatalf("partial tail not truncated %d want %d", s.activeSize, end)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	// A complete bad checksum is corruption, not a recoverable incomplete
	// transaction. Fail closed instead of silently losing an acknowledged row.
	f, err = os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err = f.ReadAt(b[:], end-1); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x80
	if _, err = f.WriteAt(b[:], end-1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if s, err := newSegmentStorage(Config{DBPath: root}, 500); err == nil {
		s.Close()
		t.Fatal("accepted corrupted frame")
	}
}

func TestSegmentLockAndFormatBoundary(t *testing.T) {
	root := t.TempDir()
	s := openSegmentTest(t, root, 500)
	if other, err := newSegmentStorage(Config{DBPath: root}, 500); err == nil {
		other.Close()
		t.Fatal("second writer acquired same storage")
	}
	s.Close()
	other := t.TempDir()
	// Recognizable foreign-store files. Never invoke the old engine just
	// to verify format refusal; reject without changing any legacy bytes.
	legacy := map[string][]byte{"MANIFEST": []byte("foreign Badger manifest"), "000001.sst": []byte("foreign table contents")}
	for name, data := range legacy {
		if err := os.WriteFile(filepath.Join(other, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := newSegmentStorage(Config{DBPath: other}, 500); err == nil {
		s.Close()
		t.Fatal("opened existing Badger directory")
	}
	if _, err := os.Stat(filepath.Join(other, segmentLockName)); !os.IsNotExist(err) {
		t.Fatalf("format refusal mutated directory: %v", err)
	}
	files, err := os.ReadDir(other)
	if err != nil || len(files) != len(legacy) {
		t.Fatalf("foreign filenames changed: %v %v", files, err)
	}
	for name, want := range legacy {
		got, err := os.ReadFile(filepath.Join(other, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("foreign file %s changed: %v", name, err)
		}
	}
}

func TestSegmentAbandonedCompactionAndRetention(t *testing.T) {
	root := t.TempDir()
	s := openSegmentTest(t, root, 500)
	old := segmentTestEntry("old", time.Now().Add(-48*time.Hour), "INFO")
	recent := segmentTestEntry("recent", time.Now(), "INFO")
	if err := s.Store(old); err != nil {
		t.Fatal(err)
	}
	if err := s.Store(recent); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitSource("app", nil, []byte("progress"), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	abandoned := filepath.Join(root, numberName("gen-", 2, ""))
	if err := os.Mkdir(abandoned, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abandoned, segmentStagingName), []byte(segmentStaging), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abandoned, numberName("seg-", 1, ".dat")), frameHeader(100, 200, 12345)[:8], 0600); err != nil {
		t.Fatal(err)
	}
	s = openSegmentTest(t, root, 500)
	segmentIDs(t, s, "old", "recent")
	s.Close()
	s, err := newSegmentStorage(Config{DBPath: root, RetentionDays: 1}, 500)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	segmentIDs(t, s, "recent")
	state, err := s.SourceCheckpoint("app")
	if err != nil || string(state) != "progress" {
		t.Fatalf("lost checkpoint: %s %v", state, err)
	}
}

func TestSegmentCrashReplay(t *testing.T) {
	if os.Getenv("PEEK_SEGMENT_CRASH_CHILD") == "1" {
		s, err := newSegmentStorage(Config{DBPath: os.Getenv("PEEK_SEGMENT_CRASH_PATH")}, 500)
		if err != nil {
			os.Exit(4)
		}
		e := segmentTestEntry("committed", time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), "INFO")
		if err = s.CommitSource("source", nil, []byte("offset-10"), []*LogEntry{e}); err != nil {
			os.Exit(5)
		}
		// Exit without Close/Sync, after the acknowledged per-frame sync.
		os.Exit(0)
	}
	root := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSegmentCrashReplay$")
	cmd.Env = append(os.Environ(), "PEEK_SEGMENT_CRASH_CHILD=1", "PEEK_SEGMENT_CRASH_PATH="+root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v %s", err, out)
	}
	s := openSegmentTest(t, root, 500)
	defer s.Close()
	segmentIDs(t, s, "committed")
	state, err := s.SourceCheckpoint("source")
	if err != nil || !bytes.Equal(state, []byte("offset-10")) {
		t.Fatalf("atomic checkpoint replay: %s %v", state, err)
	}
}

func TestSegmentSizeRetention(t *testing.T) {
	root := t.TempDir()
	s, err := newSegmentStorage(Config{DBPath: root, RetentionSize: 8192}, 2048)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewPCG(118, 1))
	for i := 0; i < 200; i++ {
		e := segmentTestEntry(numberName("", uint64(i+1), ""), base.Add(time.Duration(i)*time.Second), "INFO")
		payload := make([]byte, 256)
		for j := range payload {
			payload[j] = byte(rng.Uint32())
		}
		e.Raw = hex.EncodeToString(payload)
		if err = s.Store(e); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	err = s.enforceRetention()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	stats, err := s.GetStats()
	if err != nil || stats.TotalLogs >= 200 || stats.TotalLogs == 0 || s.size > 8192 {
		t.Fatalf("retention size=%d stats=%#v err=%v", s.size, stats, err)
	}
	_, last, err := s.GetOldestNewest()
	if err != nil || !last.Equal(base.Add(199*time.Second)) {
		t.Fatalf("newest %s %v", last, err)
	}
}

func TestSegmentIdleExpiry(t *testing.T) {
	root := t.TempDir()
	s, err := newSegmentStorage(Config{DBPath: root, RetentionDays: 1}, 2048)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := segmentTestEntry("old", time.Now().Add(-48*time.Hour), "INFO")
	recent := segmentTestEntry("recent", time.Now(), "INFO")
	if err = s.Store(old); err != nil {
		t.Fatal(err)
	}
	if err = s.Store(recent); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		entries, n, err := s.Query(AllFilter{}, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if n == 1 && len(entries) == 1 && entries[0].ID == "recent" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("idle time retention did not expire old log")
}
