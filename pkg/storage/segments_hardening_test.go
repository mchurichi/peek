package storage

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func seedCompactionFixture(t *testing.T, root string) ([]*LogEntry, uint64) {
	t.Helper()
	s := openSegmentTest(t, root, 600)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := segmentTestEntry("a", base, "INFO")
	b := segmentTestEntry("b", base.Add(time.Second), "WARN")
	c := segmentTestEntry("c", base.Add(2*time.Second), "ERROR")
	b.Source = &FileSource{Name: "app.log", Path: "app.log", Generation: "g-1", Offset: 10, End: 20}
	if err := s.CommitSource("app", nil, []byte("offset-20"), []*LogEntry{a, b, c}); err != nil {
		t.Fatal(err)
	}
	b2 := segmentTestEntry("b", b.Timestamp, "DEBUG")
	b2.Source = b.Source
	if err := s.CommitSource("app", []byte("offset-20"), []byte("offset-30"), []*LogEntry{b2}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitSource("reset-me", nil, []byte("gone"), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetSource("reset-me"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteOlderThan(b.Timestamp); err != nil || n != 1 {
		t.Fatalf("delete %d %v", n, err)
	}
	id := s.genID
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return []*LogEntry{b2, c}, id
}

func runInterruptedCompaction(t *testing.T, root, stage string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSegmentCompactionCrashBoundaries$")
	cmd.Env = append(os.Environ(), "PEEK_COMPACT_TEST_CHILD=1", "PEEK_COMPACT_TEST_ROOT="+root, "PEEK_COMPACT_TEST_STAGE="+stage)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 73 {
		t.Fatalf("compaction child did not exit at boundary: %v %s", err, out)
	}
}

func TestSegmentCompactionCrashBoundaries(t *testing.T) {
	if os.Getenv("PEEK_COMPACT_TEST_CHILD") == "1" {
		s, err := newSegmentStorage(Config{DBPath: os.Getenv("PEEK_COMPACT_TEST_ROOT")}, 600)
		if err != nil {
			os.Exit(74)
		}
		s.compactHook = func(stage string) error {
			if stage == os.Getenv("PEEK_COMPACT_TEST_STAGE") {
				os.Exit(73)
			}
			return nil
		}
		_, _ = s.CompactDatabaseFully()
		os.Exit(75)
	}
	for _, stage := range []string{"before-ready", "after-ready", "after-retire-rename"} {
		t.Run(stage, func(t *testing.T) {
			root := t.TempDir()
			want, oldID := seedCompactionFixture(t, root)
			runInterruptedCompaction(t, root, stage)
			dirs, err := segmentGenerations(root)
			if err != nil || len(dirs) != 2 || dirs[0].ready != (stage != "after-retire-rename") || dirs[0].retired != (stage == "after-retire-rename") || dirs[1].ready != (stage != "before-ready") {
				t.Fatalf("wrong persisted boundary: %+v %v", dirs, err)
			}
			selected := oldID
			if stage != "before-ready" {
				selected = dirs[1].id
			}
			s := openSegmentTest(t, root, 600)
			defer s.Close()
			got, n, err := s.Query(AllFilter{}, 10, 0)
			if err != nil || n != len(want) || !reflect.DeepEqual(got, want) {
				t.Fatalf("recovered records differ: %#v %d %v", got, n, err)
			}
			cp, err := s.SourceCheckpoint("app")
			if err != nil || !bytes.Equal(cp, []byte("offset-30")) {
				t.Fatalf("checkpoint %q %v", cp, err)
			}
			if cp, err = s.SourceCheckpoint("reset-me"); err != nil || cp != nil {
				t.Fatal("deleted checkpoint resurrected")
			}
			if s.genID != selected {
				t.Fatalf("selected gen %d want %d", s.genID, selected)
			}
			dirs, err = segmentGenerations(root)
			if err != nil || len(dirs) != 1 || dirs[0].id != selected {
				t.Fatalf("retired cleanup: %+v %v", dirs, err)
			}
			d := segmentTestEntry("new", want[1].Timestamp.Add(time.Second), "INFO")
			if err = s.CommitSource("app", []byte("offset-30"), []byte("offset-40"), []*LogEntry{d}); err != nil {
				t.Fatal(err)
			}
			segmentIDs(t, s, "b", "c", "new")
		})
	}
}

func TestSegmentFailedUnpublishedCompactionCleansBuilder(t *testing.T) {
	root := t.TempDir()
	want, oldID := seedCompactionFixture(t, root)
	s := openSegmentTest(t, root, 600)
	defer s.Close()
	boom := errors.New("simulated pre-publication failure")
	s.compactHook = func(stage string) error {
		if stage == "before-ready" {
			return boom
		}
		return nil
	}
	for i := 0; i < 3; i++ {
		if _, err := s.CompactDatabaseFully(); !errors.Is(err, boom) {
			t.Fatalf("failed build: %v", err)
		}
		dirs, err := segmentGenerations(root)
		if err != nil || len(dirs) != 1 || dirs[0].id != oldID || !dirs[0].ready {
			t.Fatalf("orphan generation after failed build: %+v %v", dirs, err)
		}
	}
	s.compactHook = nil
	got, n, err := s.Query(AllFilter{}, 10, 0)
	if err != nil || n != len(want) || !reflect.DeepEqual(got, want) {
		t.Fatal("old generation changed after failed build")
	}
	if _, err = s.CompactDatabaseFully(); err != nil {
		t.Fatal(err)
	}
}

func TestSegmentRejectsTornSealedAndCorruptPublishedGeneration(t *testing.T) {
	t.Run("sealed-torn", func(t *testing.T) {
		root := t.TempDir()
		s := openSegmentTest(t, root, segmentHeaderSize+32)
		ts := time.Now()
		if err := s.Store(segmentTestEntry("a", ts, "INFO")); err != nil {
			t.Fatal(err)
		}
		first := s.active.Name()
		if err := s.Store(segmentTestEntry("b", ts.Add(time.Second), "INFO")); err != nil {
			t.Fatal(err)
		}
		if first == s.active.Name() {
			t.Fatal("test did not rotate")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(first)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Truncate(first, info.Size()-1); err != nil {
			t.Fatal(err)
		}
		torn, err := os.ReadFile(first)
		if err != nil {
			t.Fatal(err)
		}
		if other, err := newSegmentStorage(Config{DBPath: root}, 600); err == nil {
			other.Close()
			t.Fatal("sealed torn transaction accepted")
		}
		after, err := os.ReadFile(first)
		if err != nil || !bytes.Equal(after, torn) {
			t.Fatal("sealed corruption mutated on failed open")
		}
	})
	t.Run("published-corrupt", func(t *testing.T) {
		root := t.TempDir()
		_, _ = seedCompactionFixture(t, root)
		runInterruptedCompaction(t, root, "after-ready")
		dirs, err := segmentGenerations(root)
		if err != nil || len(dirs) != 2 || !dirs[1].ready {
			t.Fatal("missing published generation")
		}
		file := filepath.Join(dirs[1].path, numberName("seg-", 1, ".dat"))
		data, err := os.ReadFile(file)
		if err != nil || len(data) <= segmentHeaderSize {
			t.Fatalf("new segment unreadable: %v", err)
		}
		data[segmentHeaderSize] ^= 0x80
		if err = os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		if other, err := newSegmentStorage(Config{DBPath: root}, 600); err == nil {
			other.Close()
			t.Fatal("corrupt newest generation silently fell back")
		}
		after, err := os.ReadFile(file)
		if err != nil || !bytes.Equal(after, data) {
			t.Fatal("corrupt generation mutated")
		}
		dirs, err = segmentGenerations(root)
		if err != nil || len(dirs) != 2 || !dirs[0].ready || !dirs[1].ready {
			t.Fatal("old or new generation removed after failed verification")
		}
	})
}

func TestSegmentAutomaticRepeatedRetentionAndDurableCheckpoint(t *testing.T) {
	root := t.TempDir()
	cfg := Config{DBPath: root, RetentionSize: 8192, RetentionDays: 1}
	s, err := newSegmentStorage(cfg, 2048)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	base := time.Now().UTC()
	rng := rand.New(rand.NewPCG(118, 23))
	all := make([]*LogEntry, 0, 360)
	var previous []byte
	for cycle := 0; cycle < 3; cycle++ {
		for batch := 0; batch < 6; batch++ {
			rows := make([]*LogEntry, 0, 21)
			for i := 0; i < 20; i++ {
				n := len(all)
				e := segmentTestEntry(fmt.Sprintf("recent-%04d", n), base.Add(time.Duration(n)*time.Second), "INFO")
				payload := make([]byte, 256)
				for j := range payload {
					payload[j] = byte(rng.Uint32())
				}
				e.Raw = hex.EncodeToString(payload)
				rows = append(rows, e)
				all = append(all, e)
			}
			rows = append(rows, segmentTestEntry(fmt.Sprintf("expired-%d-%d", cycle, batch), base.Add(-48*time.Hour), "INFO"))
			next := []byte(fmt.Sprintf("offset-%d", len(all)))
			if err = s.CommitSource("app", previous, next, rows); err != nil {
				t.Fatal(err)
			}
			previous = next
		}
		deadline := time.Now().Add(8 * time.Second)
		var got []*LogEntry
		for time.Now().Before(deadline) {
			got, _, err = s.Query(AllFilter{}, 1000, 0)
			if err != nil {
				t.Fatal(err)
			}
			s.mu.RLock()
			within := s.size <= cfg.RetentionSize
			s.mu.RUnlock()
			if len(got) > 0 && len(got) < len(all) && within && reflect.DeepEqual(got, all[len(all)-len(got):]) {
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		if len(got) == 0 || len(got) >= len(all) || !reflect.DeepEqual(got, all[len(all)-len(got):]) {
			t.Fatalf("cycle %d wrong survivor suffix: retained %d of %d", cycle, len(got), len(all))
		}
		s.mu.RLock()
		size := s.size
		s.mu.RUnlock()
		if size > cfg.RetentionSize {
			t.Fatalf("cycle %d steady logical segment size %d exceeds %d", cycle, size, cfg.RetentionSize)
		}
		cp, err := s.SourceCheckpoint("app")
		if err != nil || !bytes.Equal(cp, previous) {
			t.Fatalf("cycle %d progress %q %v", cycle, cp, err)
		}
	}
	before, _, err := s.Query(AllFilter{}, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	s, err = newSegmentStorage(cfg, 2048)
	if err != nil {
		t.Fatal(err)
	}
	after, _, err := s.Query(AllFilter{}, 1000, 0)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("restart changed exact retained values")
	}
	cp, err := s.SourceCheckpoint("app")
	if err != nil || !bytes.Equal(cp, previous) {
		t.Fatal("restart lost checkpoint")
	}
}

type gatedSegmentFilter struct {
	once             sync.Once
	entered, release chan struct{}
}

func (f *gatedSegmentFilter) Match(*LogEntry) bool {
	f.once.Do(func() { close(f.entered); <-f.release })
	return true
}

func TestSegmentQueuedQueryDoesNotPinWriter(t *testing.T) {
	s := openSegmentTest(t, t.TempDir(), 1024)
	defer s.Close()
	ts := time.Now()
	if err := s.Store(segmentTestEntry("a", ts, "INFO")); err != nil {
		t.Fatal(err)
	}
	mk := func() *gatedSegmentFilter {
		return &gatedSegmentFilter{entered: make(chan struct{}), release: make(chan struct{})}
	}
	f1, f2, f3 := mk(), mk(), mk()
	defer func() {
		for _, f := range []*gatedSegmentFilter{f1, f2, f3} {
			select {
			case <-f.release:
			default:
				close(f.release)
			}
		}
	}()
	done := make(chan error, 3)
	query := func(f *gatedSegmentFilter) { _, _, err := s.Query(f, 10, 0); done <- err }
	go query(f1)
	go query(f2)
	for _, f := range []*gatedSegmentFilter{f1, f2} {
		select {
		case <-f.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("reader did not start")
		}
	}
	go query(f3)
	select {
	case <-f3.entered:
		t.Fatal("third decode reader bypassed bounded gate")
	case <-time.After(20 * time.Millisecond):
	}
	writer := make(chan error, 1)
	go func() { writer <- s.Store(segmentTestEntry("b", ts.Add(time.Second), "INFO")) }()
	select {
	case err := <-writer:
		t.Fatalf("writer raced an active read: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(f1.release)
	close(f2.release)
	select {
	case err := <-writer:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued reader pinned writer")
	}
	select {
	case <-f3.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("third reader stayed blocked")
	}
	close(f3.release)
	for i := 0; i < 3; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("read didn't finish")
		}
	}
	segmentIDs(t, s, "a", "b")
}

func TestSegmentDeepPageAndNumericRetentionOrder(t *testing.T) {
	s := openSegmentTest(t, t.TempDir(), 1024)
	defer s.Close()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var all []*LogEntry
	for i := 0; i < 60; i++ {
		all = append(all, segmentTestEntry(fmt.Sprintf("row-%03d", i), base.Add(time.Duration(i)*time.Second), "INFO"))
	}
	for i := len(all) - 1; i >= 0; i-- {
		if err := s.Store(all[i]); err != nil {
			t.Fatal(err)
		}
	}
	got, total, err := s.Query(AllFilter{}, 5, 50)
	if err != nil || total != len(all) || !reflect.DeepEqual(got, all[50:55]) {
		t.Fatalf("deep page differs: %d %v", total, err)
	}
	idx := map[string]segmentRef{"positive": {ts: 1}, "negative-old": {ts: -1000}, "negative-new": {ts: -1}, "positive2": {ts: 10000}}
	keys := oldestSegmentKeys(idx, 2)
	if len(keys) != 2 || !(keys[0] == "negative-old" && keys[1] == "negative-new" || keys[0] == "negative-new" && keys[1] == "negative-old") {
		t.Fatalf("nonchronological eviction %v", keys)
	}
}

func TestSegmentExtremeDateRangeAndCutoff(t *testing.T) {
	s := openSegmentTest(t, t.TempDir(), 1024)
	defer s.Close()
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.Store(segmentTestEntry("a", ts, "INFO")); err != nil {
		t.Fatal(err)
	}
	early := time.Date(1000, 1, 1, 0, 0, 0, 0, time.UTC)
	late := time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		tr   TimeRange
		want int
	}{
		{TimeRange{Start: early, End: late}, 1}, {TimeRange{End: early}, 0}, {TimeRange{Start: late}, 0},
	} {
		_, n, err := s.QueryWithTimeRange(AllFilter{}, &tc.tr, 10, 0)
		if err != nil || n != tc.want {
			t.Fatalf("range %+v got %d %v", tc.tr, n, err)
		}
	}
	if n, err := s.DeleteOlderThan(early); err != nil || n != 0 {
		t.Fatalf("early cutoff %d %v", n, err)
	}
	if n, err := s.DeleteOlderThan(late); err != nil || n != 1 {
		t.Fatalf("late cutoff %d %v", n, err)
	}
}

func TestSegmentNoReadyNonemptyAndUnknownGenerationArePreserved(t *testing.T) {
	t.Run("lost-ready", func(t *testing.T) {
		root := t.TempDir()
		s := openSegmentTest(t, root, 600)
		if err := s.Store(segmentTestEntry("acknowledged", time.Now(), "INFO")); err != nil {
			t.Fatal(err)
		}
		gen, file := s.gen, s.active.Name()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(gen, "READY")); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if other, err := newSegmentStorage(Config{DBPath: root}, 600); err == nil {
			other.Close()
			t.Fatal("nonempty generation with lost marker was replaced")
		}
		after, err := os.ReadFile(file)
		if err != nil || !bytes.Equal(after, data) {
			t.Fatal("nonempty data not preserved")
		}
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 2 || entries[0].Name() != segmentLockName || entries[1].Name() != filepath.Base(gen) {
			t.Fatal("failed open mutated generation inventory")
		}
	})
	t.Run("unknown-staging-entry", func(t *testing.T) {
		root := t.TempDir()
		s := openSegmentTest(t, root, 600)
		old := s.gen
		if err := s.Store(segmentTestEntry("keep", time.Now(), "INFO")); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		stage := filepath.Join(root, numberName("gen-", 2, ""))
		if err := os.Mkdir(stage, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(stage, "unknown-data")
		if err := os.WriteFile(path, []byte("must stay"), 0600); err != nil {
			t.Fatal(err)
		}
		if other, err := newSegmentStorage(Config{DBPath: root}, 600); err == nil {
			other.Close()
			t.Fatal("unknown staging content was removed")
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "must stay" {
			t.Fatal("unknown bytes mutated")
		}
		if _, err := os.Stat(filepath.Join(old, "READY")); err != nil {
			t.Fatal("authoritative generation removed")
		}
	})
	t.Run("safe-first-stage", func(t *testing.T) {
		root := t.TempDir()
		stage := filepath.Join(root, numberName("gen-", 1, ""))
		if err := os.Mkdir(stage, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stage, numberName("seg-", 1, ".dat")), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stage, "READY.tmp"), []byte(segmentReady[:4]), 0600); err != nil {
			t.Fatal(err)
		}
		s := openSegmentTest(t, root, 600)
		defer s.Close()
		segmentIDs(t, s)
		if s.genID != 2 {
			t.Fatal("abandoned empty first-generation staging not recovered")
		}
	})
}

func TestSegmentOnlyRecognizedPartialFinalHeaderIsRecoverable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tail    []byte
		recover bool
	}{
		{"recognized", frameHeader(100, 200, 12345)[:3], true},
		{"unknown", []byte{0xff, 0xff, 0xff}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			s := openSegmentTest(t, root, 600)
			if err := s.Store(segmentTestEntry("ack", time.Now(), "INFO")); err != nil {
				t.Fatal(err)
			}
			path, end := s.active.Name(), s.activeSize
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.Write(tc.tail); err != nil {
				f.Close()
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}
			opened, err := newSegmentStorage(Config{DBPath: root}, 600)
			if tc.recover {
				if err != nil {
					t.Fatal(err)
				}
				defer opened.Close()
				segmentIDs(t, opened, "ack")
				if opened.activeSize != end {
					t.Fatal("recognized partial tail not removed")
				}
			} else {
				if err == nil {
					opened.Close()
					t.Fatal("unknown trailing bytes silently truncated")
				}
				info, err := os.Stat(path)
				if err != nil || info.Size() != end+int64(len(tc.tail)) {
					t.Fatal("unknown trailing bytes not preserved")
				}
			}
		})
	}
}

func TestSegmentCompactionPreflightLeavesGenerationAndCheckpoint(t *testing.T) {
	root := t.TempDir()
	want, oldID := seedCompactionFixture(t, root)
	s := openSegmentTest(t, root, 600)
	defer s.Close()
	original := s.spaceProbe
	s.spaceProbe = func(string) (int64, error) { return s.size + 1, nil }
	if _, err := s.CompactDatabaseFully(); !errors.Is(err, ErrSegmentSpacePressure) {
		t.Fatalf("preflight %v", err)
	}
	dirs, err := segmentGenerations(root)
	if err != nil || len(dirs) != 1 || dirs[0].id != oldID {
		t.Fatal("preflight created or retired generation")
	}
	s.mu.Lock()
	s.retentionSize = 1
	err = s.enforceRetention()
	s.mu.Unlock()
	if !errors.Is(err, ErrSegmentSpacePressure) {
		t.Fatalf("retention low-space %v", err)
	}
	got, n, err := s.Query(AllFilter{}, 10, 0)
	if err != nil || n != len(want) || !reflect.DeepEqual(got, want) {
		t.Fatal("low-space size retention erased records")
	}
	cp, err := s.SourceCheckpoint("app")
	if err != nil || string(cp) != "offset-30" {
		t.Fatal("checkpoint lost")
	}
	s.mu.Lock()
	s.retentionSize = 0
	s.spaceProbe = func(string) (int64, error) { return 0, errors.New("probe failed") }
	s.mu.Unlock()
	if _, err = s.CompactDatabaseFully(); !errors.Is(err, ErrSegmentSpacePressure) {
		t.Fatalf("probe failure %v", err)
	}
	s.spaceProbe = original
	if _, err = s.CompactDatabaseFully(); err != nil {
		t.Fatal(err)
	}
	segmentIDs(t, s, "b", "c")
}

func TestSegmentRetentionFailureBacksOff(t *testing.T) {
	root := t.TempDir()
	_, _ = seedCompactionFixture(t, root)
	s := openSegmentTest(t, root, 600)
	defer s.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retentionSize = 1
	calls := 0
	s.spaceProbe = func(string) (int64, error) { calls++; return 0, nil }
	s.runRetention()
	s.runRetention()
	s.afterWrites(1000)
	if calls != 1 || !time.Now().Before(s.retentionRetryAt) || s.retentionError == "" {
		t.Fatalf("no backoff: %d %v %q", calls, s.retentionRetryAt, s.retentionError)
	}
}

func TestSegmentMetadataOnlyGrowthReclaimsWithoutDeletingCheckpoint(t *testing.T) {
	root := t.TempDir()
	s, err := newSegmentStorage(Config{DBPath: root, RetentionSize: 4096}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var previous []byte
	rng := rand.New(rand.NewPCG(118, 71))
	for i := 0; i < 48; i++ {
		next := make([]byte, 256)
		for j := range next {
			next[j] = byte(rng.Uint32())
		}
		if err = s.CommitSource("metadata", previous, next, nil); err != nil {
			t.Fatal(err)
		}
		previous = next
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.RLock()
		size, id := s.size, s.genID
		s.mu.RUnlock()
		cp, err := s.SourceCheckpoint("metadata")
		if err != nil || !bytes.Equal(cp, previous) {
			t.Fatal("metadata retention lost checkpoint")
		}
		if id > 1 && size <= 4096 {
			segmentIDs(t, s)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("metadata-only obsolete frames were not compacted")
}

func TestSegmentCompactionFrameReadbackRejectsMismatchAndCorruption(t *testing.T) {
	s := openSegmentTest(t, t.TempDir(), 600)
	defer s.Close()
	r, err := makeSegmentRecord(segmentTestEntry("keep", time.Now(), "INFO"))
	if err != nil {
		t.Fatal(err)
	}
	tx := segmentTxn{records: []segmentRecord{r}, checkpoints: []segmentCheckpoint{{path: "app", state: []byte("offset")}}}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = s.append(tx); err != nil {
		t.Fatal(err)
	}
	if err = s.verifyLatestTxn(tx); err != nil {
		t.Fatalf("readback exact: %v", err)
	}
	wrong := segmentTxn{records: []segmentRecord{r}, checkpoints: []segmentCheckpoint{{path: "app", state: []byte("different")}}}
	if err = s.verifyLatestTxn(wrong); err == nil {
		t.Fatal("readback accepted a wrong checkpoint")
	}
	meta := s.frames[len(s.frames)-1]
	var b [1]byte
	if _, err = s.active.ReadAt(b[:], meta.offset+segmentHeaderSize); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x80
	if _, err = s.active.WriteAt(b[:], meta.offset+segmentHeaderSize); err != nil {
		t.Fatal(err)
	}
	if err = s.active.Sync(); err != nil {
		t.Fatal(err)
	}
	if err = s.verifyLatestTxn(tx); err == nil {
		t.Fatal("readback accepted corrupt persisted frame")
	}
}

func TestSegmentStartupSpacePressureKeepsVerifiedStoreAvailable(t *testing.T) {
	root := t.TempDir()
	want, oldID := seedCompactionFixture(t, root)
	low := func(string) (int64, error) { return 2 << 20, nil }
	s, err := newSegmentStorageWithProbe(Config{DBPath: root, RetentionSize: 1}, 600, low)
	if err != nil {
		t.Fatalf("recoverable size pressure blocked inspection: %v", err)
	}
	got, n, err := s.Query(AllFilter{}, 10, 0)
	if err != nil || n != len(want) || !reflect.DeepEqual(got, want) {
		t.Fatal("size pressure startup changed verified live set")
	}
	if s.genID != oldID || s.retentionError == "" || !time.Now().Before(s.retentionRetryAt) {
		t.Fatal("startup pressure not visible/backed off")
	}
	cp, err := s.SourceCheckpoint("app")
	if err != nil || string(cp) != "offset-30" {
		t.Fatal("startup pressure lost checkpoint")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	// All fixture timestamps are historical at this test clock. Use an
	// explicit newly seeded expired entry for deterministic age behavior.
	root = t.TempDir()
	s = openSegmentTest(t, root, 600)
	now := time.Now().UTC()
	old := segmentTestEntry("old", now.Add(-48*time.Hour), "INFO")
	fresh := segmentTestEntry("fresh", now, "INFO")
	if err = s.CommitSource("app", nil, []byte("age-progress"), []*LogEntry{old, fresh}); err != nil {
		t.Fatal(err)
	}
	id := s.genID
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = newSegmentStorageWithProbe(Config{DBPath: root, RetentionDays: 1}, 600, low)
	if err != nil {
		t.Fatalf("age pressure blocked inspection: %v", err)
	}
	defer s.Close()
	segmentIDs(t, s, "fresh")
	cp, err = s.SourceCheckpoint("app")
	if err != nil || string(cp) != "age-progress" || s.genID != id || s.retentionError == "" {
		t.Fatal("age tombstone/space pressure state wrong")
	}
}
