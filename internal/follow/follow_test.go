package follow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mchurichi/peek/internal/ingest"
	"github.com/mchurichi/peek/pkg/storage"
)

type fixture struct {
	*testing.T
	dir, path string
	db        storage.Engine
	m         *Manager
	now       time.Time
	published []string
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.Open(storage.Config{DBPath: filepath.Join(dir, "db")})
	check(t, err)
	h := &fixture{T: t, dir: dir, path: filepath.Join(dir, "app.log"), db: db, now: time.Now()}
	t.Cleanup(func() {
		if h.m != nil {
			h.m.close()
		}
		check(t, h.db.Close())
	})
	return h
}

func (h *fixture) start(fromStart bool, paths ...string) {
	h.Helper()
	if h.m != nil {
		h.m.close()
	}
	if len(paths) == 0 {
		paths = []string{h.path}
	}
	p := ingest.New(h.db, "auto", func(e *storage.LogEntry) { h.published = append(h.published, e.Message) })
	m, err := New(p, paths, fromStart, h.db.GetDBPath())
	check(h.T, err)
	h.m = m
	h.tick()
}

func (h *fixture) tick() {
	h.Helper()
	h.now = h.now.Add(time.Second)
	for i := 0; i < 100; i++ {
		if !h.m.step(h.Context(), h.now, i == 0) {
			return
		}
	}
	h.Fatal("did not reach EOF")
}

func (h *fixture) write(suffix, data string) {
	h.Helper()
	check(h.T, os.WriteFile(h.path+suffix, []byte(data), 0600))
}
func (h *fixture) append(suffix, data string) {
	h.Helper()
	f, err := os.OpenFile(h.path+suffix, os.O_WRONLY|os.O_APPEND, 0)
	check(h.T, err)
	_, err = f.WriteString(data)
	check(h.T, err)
	check(h.T, f.Close())
}
func (h *fixture) move(a, b string) {
	h.Helper()
	check(h.T, os.Rename(h.path+a, h.path+b))
}

func (h *fixture) rows(want ...string) {
	h.Helper()
	var got []string
	seen := map[string]bool{}
	check(h.T, h.db.Scan(func(e *storage.LogEntry) error {
		if e.Source == nil || e.Source.End <= e.Source.Offset {
			h.Fatalf("invalid source %+v", e)
		}
		k := fmt.Sprintf("%s-%d", e.Source.Generation, e.Source.Offset)
		if seen[k] {
			h.Fatalf("duplicate range %s", k)
		}
		seen[k] = true
		got = append(got, e.Message)
		return nil
	}))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		h.Fatalf("records %q, want %q. Status %s", got, want, h.m.Status())
	}
}

func (h *fixture) state() checkpoint {
	h.Helper()
	b, err := h.db.SourceCheckpoint(h.path)
	check(h.T, err)
	var c checkpoint
	check(h.T, json.Unmarshal(b, &c))
	return c
}

func TestInitialEOFAndFragments(t *testing.T) {
	h := setup(t)
	h.write("", "history\npart")
	h.start(false)
	c := h.state().Generations[0]
	if c.Offset != 12 || !c.Skip {
		t.Fatal(c)
	}
	h.append("", "ial\r\nnew\r\nunfinished")
	h.start(true) // from-start must not override a durable baseline
	h.rows("new")
	if got := h.state().Generations[0].Offset; got != 22 {
		t.Fatal(got)
	}
	h.append("", " line\n")
	h.start(false)
	h.rows("new", "unfinished line")
	h.start(false)
	h.rows("new", "unfinished line")
}

func TestRejectOversizeAndMalformed(t *testing.T) {
	h := setup(t)
	h.write("", "ok\n"+strings.Repeat("x", maxLine+1))
	h.start(true)
	h.rows("ok")
	if h.state().Generations[0].Offset != 3 {
		t.Fatal("checkpoint past incomplete line")
	}
	h.append("", "\n\n\xff\nafter\n")
	h.start(false)
	h.rows("ok", "after")
	g := h.state().Generations[0]
	if g.Rejected != 3 || g.Offset != g.Size {
		t.Fatal(g)
	}
	h.m.pipe = ingest.New(h.db, "json", func(*storage.LogEntry) {})
	h.append("", "not-json\n{\"msg\":\"last\"}\n")
	h.tick()
	h.rows("ok", "after", "last")
	if h.state().Generations[0].Rejected != 4 {
		t.Fatal("invalid forced format")
	}
}

func TestRapidLiveRotationAndLateWrites(t *testing.T) {
	h := setup(t)
	h.write("", "first\nfrag")
	h.start(true)
	h.move("", ".1")
	h.write("", "second\n")
	h.tick()
	h.move(".1", ".2")
	h.move("", ".1")
	h.write("", "third\n")
	h.append(".2", "ment\n")
	h.append(".1", "late\n")
	h.tick()
	h.rows("first", "second", "third", "fragment", "late")
	h.tick()
	h.now = h.now.Add(drainGrace)
	h.tick()
	if len(h.m.open) != 1 {
		t.Fatalf("leaked drains: %d", len(h.m.open))
	}
	h.start(false)
	h.rows("first", "second", "third", "fragment", "late")
}

func TestOfflineAnchoredRecovery(t *testing.T) {
	for _, hole := range []bool{false, true} {
		t.Run(fmt.Sprint("hole=", hole), func(t *testing.T) {
			h := setup(t)
			h.write("", "already\n")
			h.write(".1", "old backup\n")
			h.start(true)
			h.m.close()
			h.append("", "unread\n")
			h.move(".1", ".4")
			h.move("", ".3")
			if !hole {
				h.write(".2", "between\n")
			}
			h.write(".1", "newer\n")
			h.write(".12", "unrelated\n")
			h.write("", "current\n")
			h.start(false)
			want := []string{"already", "unread", "newer", "current"}
			if !hole {
				want = append(want, "between")
			}
			h.rows(want...)
			h.start(false)
			h.rows(want...)
			c := h.state()
			if hole && (c.GapCount != 1 || !strings.Contains(c.Gaps[0].Reason, ".2")) {
				t.Fatal(c)
			}
			if !hole && c.GapCount != 0 {
				t.Fatal(c.Gaps)
			}
		})
	}
}

func TestBaselineAndUnverifiedBackups(t *testing.T) {
	h := setup(t)
	h.write("", "start\n")
	h.write(".2", "historical\n")
	h.start(false)
	h.m.close()
	h.move("", ".3")
	h.write(".1", "legitimate\n")
	h.write("", "new\n")
	h.start(false)
	h.rows("legitimate", "new")
	if h.state().GapCount != 1 {
		t.Fatal("missing excluded candidate warning")
	}
}

func TestOfflineMissingAndNonNumeric(t *testing.T) {
	for _, missing := range []bool{true, false} {
		t.Run(fmt.Sprint("missing=", missing), func(t *testing.T) {
			h := setup(t)
			h.write("", "first\ntail")
			h.start(true)
			h.m.close()
			h.move("", ".yesterday")
			h.append(".yesterday", " end\n")
			h.write("", "current\n")
			h.write(".1", "unanchored backup\n")
			if missing {
				check(t, os.Remove(h.path+".yesterday"))
			}
			h.start(false)
			if missing {
				h.rows("first", "current")
				c := h.state()
				if c.GapCount != 1 || c.Gaps[0].ObservedEnd-c.Gaps[0].Offset != 4 {
					t.Fatal(c.Gaps)
				}
			} else {
				h.rows("first", "tail end", "current")
			}
		})
	}
}

func TestCopytruncateShrinkAndRegrow(t *testing.T) {
	for _, data := range []string{"x\n", "replacement longer than original\n"} {
		t.Run(strings.TrimSpace(data), func(t *testing.T) {
			h := setup(t)
			h.write("", "one\npart")
			h.start(true)
			h.write(".1", "one\npartial\n")
			h.write("", data)
			h.tick()
			h.start(false)
			h.rows("one", strings.TrimSpace(data))
			if h.state().GapCount != 1 {
				t.Fatal(h.state().Gaps)
			}
		})
	}
}

func TestDiscoveryAliasesMissingAndRetry(t *testing.T) {
	h := setup(t)
	h.write("", "first\n")
	alias := filepath.Join(h.dir, "z.log")
	check(t, os.Link(h.path, alias))
	missing := filepath.Join(h.dir, "missing.log")
	h.start(true, h.path, filepath.Join(h.dir, "*.log"), missing)
	h.rows("first")
	if h.m.sources[missing].err == "" {
		t.Fatal("missing source not visible")
	}
	check(t, os.WriteFile(missing, []byte("appeared\n"), 0600))
	check(t, os.WriteFile(filepath.Join(h.dir, "new.log"), []byte("discovered\n"), 0600))
	h.append("", "second\n")
	h.tick()
	h.rows("first", "second", "appeared", "discovered")
	if _, err := New(h.m.pipe, []string{"["}, false, ""); err == nil {
		t.Fatal("accepted malformed glob")
	}
}

func TestPermissionsAndIsolation(t *testing.T) {
	h := setup(t)
	h.write("", "blocked\n")
	check(t, os.Chmod(h.path, 0))
	defer os.Chmod(h.path, 0600)
	if f, err := os.Open(h.path); err == nil {
		f.Close()
		t.Skip("user can read mode 000")
	}
	other := filepath.Join(h.dir, "worker.log")
	check(t, os.WriteFile(other, []byte("healthy\n"), 0600))
	h.start(true, h.path, other)
	h.rows("healthy")
	if h.m.sources[h.path].err == "" {
		t.Fatal("permission error missing")
	}
	check(t, os.Chmod(h.path, 0600))
	h.tick()
	h.rows("healthy", "blocked")
}

type failingStore struct {
	ingest.Backend
	after bool
}

func (f failingStore) CommitSource(path string, prev, next []byte, entries []*storage.LogEntry) error {
	if f.after {
		if err := f.Backend.CommitSource(path, prev, next, entries); err != nil {
			return err
		}
	}
	return errors.New("injected storage failure")
}

func TestAmbiguousStorageFailure(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprint("committed=", after), func(t *testing.T) {
			h := setup(t)
			h.write("", "")
			h.start(true)
			h.m.pipe.DB = failingStore{h.db, after}
			h.append("", "same\nsame\n")
			h.tick()
			if len(h.published) != 0 {
				t.Fatal("publication before successful acknowledgement")
			}
			if !after && h.state().Generations[0].Offset != 0 {
				t.Fatal("advanced past failed transaction")
			}
			h.m.pipe.DB = h.db
			h.tick()
			h.rows("same", "same")
			if h.state().Generations[0].Offset != 10 {
				t.Fatal("wrong checkpoint")
			}
		})
	}
}

func TestBoundedSchedulingAndShutdown(t *testing.T) {
	h := setup(t)
	h.write("", strings.Repeat("hot\n", batchRecords*2))
	for i := 0; i < maxSources+2; i++ {
		h.write(fmt.Sprintf(".%02d", i), "cold\n")
	}
	h.start(true, h.path+"*")
	if len(h.m.sources) != maxSources || len(h.m.open) > maxOpen || len(h.m.discoveryErrors) == 0 {
		t.Fatal("expected visible resource bound")
	}
	if h.published[batchRecords] != "cold" {
		t.Fatal("hot source starved other readers")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); h.m.Run(ctx) }()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown stalled")
	}
	if len(h.m.open) != 0 {
		t.Fatal("unclosed files")
	}
}

type crashStore struct {
	ingest.Backend
	at string
}

func (c crashStore) CommitSource(path string, prev, next []byte, entries []*storage.LogEntry) error {
	if len(entries) > 0 && c.at == "before" {
		os.Exit(77)
	}
	err := c.Backend.CommitSource(path, prev, next, entries)
	if len(entries) > 0 && err == nil && c.at == "after" {
		os.Exit(77)
	}
	return err
}

// The child exits without deferred cleanup, before commit or before acknowledgement.
func TestCrashRecovery(t *testing.T) {
	if at := os.Getenv("PEEK_TEST_CRASH"); at != "" {
		dir := os.Getenv("PEEK_TEST_DIR")
		db, err := storage.Open(storage.Config{DBPath: filepath.Join(dir, "db")})
		check(t, err)
		p := ingest.New(crashStore{db, at}, "auto", func(*storage.LogEntry) {})
		m, err := New(p, []string{filepath.Join(dir, "app.log")}, true, "")
		check(t, err)
		m.step(t.Context(), time.Now(), true)
		t.Fatal("did not crash")
	}
	for _, at := range []string{"before", "after"} {
		t.Run(at, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "app.log")
			check(t, os.WriteFile(path, []byte("repeat\nrepeat\npartial"), 0600))
			cmd := exec.Command(os.Args[0], "-test.run=^TestCrashRecovery$")
			cmd.Env = append(os.Environ(), "PEEK_TEST_CRASH="+at, "PEEK_TEST_DIR="+dir)
			output, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState.ExitCode() != 77 {
				t.Fatalf("child: %v %s", err, output)
			}
			db, err := storage.Open(storage.Config{DBPath: filepath.Join(dir, "db")})
			check(t, err)
			defer db.Close()
			h := &fixture{T: t, dir: dir, path: path, db: db, now: time.Now()}
			if got := h.state().Generations[0].Offset; (at == "before" && got != 0) || (at == "after" && got != 14) {
				t.Fatalf("offset %d", got)
			}
			h.append("", " done\n")
			h.start(false)
			defer h.m.close()
			h.rows("repeat", "repeat", "partial done")
		})
	}
}

func TestLateRecoveryAfterRetirement(t *testing.T) {
	h := setup(t)
	h.write("", "before\npart")
	h.start(true)
	h.move("", ".1")
	h.write("", "replacement\n")
	h.tick()
	h.now = h.now.Add(drainGrace)
	h.tick()
	if h.state().GapCount != 1 || h.state().Generations[1].State != "retired" {
		t.Fatal(h.state())
	}
	h.append(".1", "ial\n")
	h.start(false)
	h.rows("before", "partial", "replacement")
	h.start(false)
	h.rows("before", "partial", "replacement")
}

func TestDisappearingPrimaryAndRenamedFile(t *testing.T) {
	h := setup(t)
	h.write("", "before\n")
	h.start(true)
	h.move("", ".old")
	h.append(".old", "after rename\n")
	h.tick()
	h.rows("before", "after rename")
	h.write("", "new\n")
	h.tick()
	h.rows("before", "after rename", "new")
}

func TestResetSourceReimport(t *testing.T) {
	h := setup(t)
	h.write("", "same\n")
	h.start(true)
	h.m.close()
	check(t, h.db.ResetSource(h.path))
	h.start(true)
	h.rows("same", "same")
	h.start(true)
	h.rows("same", "same")
}

func TestStaleIdentityEvidence(t *testing.T) {
	h := setup(t)
	h.write("", "different bytes\n")
	f, c, err := inspect(h.path)
	check(t, err)
	defer f.Close()
	previous := generation{FileID: c.id, Size: c.size, Offset: c.size, Anchor: "stale"}
	if ok, err := valid(f, previous, c.size); err != nil || ok {
		t.Fatalf("accepted reused ID: %v", err)
	}
}

func TestRapidUnobservedRotations(t *testing.T) {
	h := setup(t)
	h.write("", "first\n")
	h.start(true)
	h.move("", ".3")
	h.append(".3", "tail\n")
	h.write(".2", "second\n")
	h.write(".1", "third\n")
	h.write("", "fourth\n")
	h.tick()
	h.rows("first", "tail", "second", "third", "fourth")
	if h.state().GapCount != 0 {
		t.Fatal(h.state().Gaps)
	}
}

func TestFailedTransition(t *testing.T) {
	h := setup(t)
	h.write("", "initial\n")
	h.start(true)
	h.move("", ".2")
	h.write(".1", "intermediate\n")
	h.write("", "replacement\n")
	h.m.pipe.DB = failingStore{h.db, false}
	h.tick()
	if len(h.state().Generations) != 1 {
		t.Fatal("partial transition")
	}
	h.start(false)
	h.rows("initial", "intermediate", "replacement")
}

func TestFullDescriptorBudgetAllowsDrain(t *testing.T) {
	h := setup(t)
	h.write("", "initial\n")
	h.start(true)
	for i := 1; i < maxOpen; i++ {
		h.m.open[fmt.Sprint(i)] = &cursor{file: mustOpen(t, h.path)}
	}
	h.move("", ".1")
	h.write("", "replacement\n")
	h.tick()
	h.now = h.now.Add(drainGrace)
	h.tick()
	h.tick()
	h.rows("initial", "replacement")
}

func mustOpen(t *testing.T, path string) *os.File {
	t.Helper()
	// Use the follower's sharing flags so Windows permits the rename
	// while these handles occupy the descriptor budget.
	f, err := openFile(path)
	check(t, err)
	return f
}

func TestMissingGenerationRestored(t *testing.T) {
	h := setup(t)
	h.write("", "initial\npend")
	h.start(true)
	h.m.close()
	elsewhere := filepath.Join(t.TempDir(), "saved")
	check(t, os.Rename(h.path, elsewhere))
	h.write("", "new\n")
	h.start(false)
	if h.state().GapCount != 1 {
		t.Fatal("missing offline gap")
	}
	check(t, os.Rename(elsewhere, h.path+".old"))
	h.append(".old", "ing\n")
	h.now = h.now.Add(drainGrace)
	h.tick()
	h.rows("initial", "new", "pending")
	if h.state().GapCount != 1 {
		t.Fatal("lost gap history")
	}
}

func TestIdempotentAnchoredRestartWithEqualRecords(t *testing.T) {
	h := setup(t)
	line := "{\"time\":\"2025-01-01T00:00:00Z\",\"message\":\"same\"}\n"
	h.write("", line+line)
	h.start(true)
	h.move("", ".2")
	h.write(".1", line)
	h.write("", line)
	h.start(false)
	h.start(false)
	h.rows("same", "same", "same", "same")
}

func TestGapHistoryBound(t *testing.T) {
	var c checkpoint
	for i := 0; i < maxGaps+5; i++ {
		c.report(generation{Offset: int64(i)}, "missing")
	}
	if c.GapCount != maxGaps+5 || len(c.Gaps) != maxGaps || c.Gaps[0].Offset != 5 {
		t.Fatal(c.Gaps)
	}
}

func TestSkipDatabaseAndRejectDirectories(t *testing.T) {
	h := setup(t)
	h.start(true, h.db.GetDBPath(), h.dir)
	if len(h.m.discoveryErrors) == 0 || h.m.sources[h.dir].err == "" {
		t.Fatal(string(h.m.Status()))
	}
	h.rows()
}

func TestFileLineBoundary(t *testing.T) {
	for _, ending := range []string{"\n", "\r\n"} {
		for _, size := range []int{256<<10 - 1, 256 << 10, 256<<10 + 1} {
			t.Run(fmt.Sprintf("delimiter%d/beforeLF%d", len(ending), size), func(t *testing.T) {
				h := setup(t)
				line := strings.Repeat("x", size+1-len(ending))
				data := "before\n" + line + ending + "after\n"
				h.write("", data)
				h.start(true)
				g := h.state().Generations[0]
				if g.Offset != int64(len(data)) {
					t.Fatalf("offset %d, want %d", g.Offset, len(data))
				}
				if size > 256<<10 {
					h.rows("before", "after")
					if g.Rejected != 1 || !strings.HasPrefix(g.LastRejection, "oversized") {
						t.Fatal(g.LastRejection)
					}
				} else {
					h.rows("before", line, "after")
					if g.Rejected != 0 {
						t.Fatal(g.LastRejection)
					}
				}
			})
		}
	}
}

func TestOutOfRangeTimestampDoesNotStallCheckpoint(t *testing.T) {
	h := setup(t)
	input := "{\"time\":\"2500-01-01T00:00:00Z\",\"message\":\"unrepresentable\"}\nvalid\n"
	h.write("", input)
	h.start(true)
	h.rows("valid")
	g := h.state().Generations[0]
	if g.Rejected != 1 || g.Offset != int64(len(input)) || !strings.Contains(g.LastRejection, "outside signed 64-bit nanoseconds") {
		t.Fatalf("bad rejection/checkpoint: %+v", g)
	}
	h.start(false)
	h.rows("valid")
	h.append("", "next\n")
	h.tick()
	h.rows("valid", "next")
	if h.state().Generations[0].Rejected != 1 {
		t.Fatal("rejected line was replayed")
	}
}
