package follow

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mchurichi/peek/internal/ingest"
	"github.com/mchurichi/peek/pkg/storage"
)

func TestAdaptiveBatchRecovery(t *testing.T) {
	h := setup(t)
	h.write("", "")
	h.start(true)
	var input strings.Builder
	want := make([]string, 0, 1500)
	for i := 0; i < 1500; i++ {
		line := fmt.Sprintf("%04d %s", i, strings.Repeat("x", 300))
		want = append(want, line)
		input.WriteString(line + "\n")
	}
	h.write("", input.String()+"partial")
	h.now = h.now.Add(pollInterval)
	h.m.step(h.Context(), h.now, true)
	if len(h.published) <= batchRecords || len(h.published) > catchUpRecords {
		t.Fatalf("expected a larger bounded round, got %d", len(h.published))
	}
	h.start(true)
	h.rows(want...)
	if got := h.state().Generations[0].Offset; got != int64(input.Len()) {
		t.Fatalf("checkpoint %d != %d", got, input.Len())
	}
	h.append("", " line\n")
	h.tick()
	h.rows(append(want, "partial line")...)
}

func TestAdaptiveBatchLimits(t *testing.T) {
	m := &Manager{sources: map[string]*source{"one": {}}, open: map[string]*cursor{"one": {}}}
	for _, tc := range []struct {
		backlog        int64
		bytes, records int
	}{
		{0, chunkSize, batchRecords}, {catchUpChunk - 1, chunkSize, batchRecords}, {catchUpChunk, catchUpChunk, catchUpRecords},
	} {
		b, r := m.batchLimits(tc.backlog)
		if b != tc.bytes || r != tc.records {
			t.Fatalf("backlog %d: %d/%d", tc.backlog, b, r)
		}
	}
	m.sources["two"] = &source{}
	if b, r := m.batchLimits(10 * catchUpChunk); b != chunkSize || r != batchRecords {
		t.Fatal("multi-source cap changed")
	}
	delete(m.sources, "two")
	m.open["drain"] = &cursor{}
	if b, r := m.batchLimits(10 * catchUpChunk); b != chunkSize || r != batchRecords {
		t.Fatal("rotation cap changed")
	}
}

// Exercise process termination before commit and after its durable success,
// before publication, specifically on a catch-up-sized backlog.
func TestAdaptiveCrashRecovery(t *testing.T) {
	if at := os.Getenv("PEEK_TEST_ADAPTIVE_CRASH"); at != "" {
		dir := os.Getenv("PEEK_TEST_DIR")
		db, err := storage.NewBadgerStorage(storage.Config{DBPath: filepath.Join(dir, "db")})
		check(t, err)
		p := ingest.New(crashStore{db, at}, "auto", func(*storage.LogEntry) { t.Fatal("published before injected crash") })
		m, err := New(p, []string{filepath.Join(dir, "app.log")}, true, "")
		check(t, err)
		m.step(t.Context(), time.Now(), true)
		t.Fatal("did not crash during catch-up")
	}
	for _, at := range []string{"before", "after"} {
		t.Run(at, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "app.log")
			var data strings.Builder
			want := make([]string, 0, 2000)
			for i := 0; i < 2000; i++ {
				row := fmt.Sprintf("row-%04d %s", i, strings.Repeat("x", 300))
				want = append(want, row)
				data.WriteString(row + "\n")
			}
			check(t, os.WriteFile(path, []byte(data.String()+"partial"), 0600))
			cmd := exec.Command(os.Args[0], "-test.run=^TestAdaptiveCrashRecovery$")
			cmd.Env = append(os.Environ(), "PEEK_TEST_ADAPTIVE_CRASH="+at, "PEEK_TEST_DIR="+dir)
			output, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState.ExitCode() != 77 {
				t.Fatalf("crash child: %v %s", err, output)
			}
			db, err := storage.NewBadgerStorage(storage.Config{DBPath: filepath.Join(dir, "db")})
			check(t, err)
			defer db.Close()
			h := &fixture{T: t, dir: dir, path: path, db: db, now: time.Now()}
			got := h.state().Generations[0].Offset
			n := int(got) / (len(want[0]) + 1)
			if at == "before" && got != 0 || at == "after" && (n <= chunkSize/(len(want[0])+1) || got != int64(n*(len(want[0])+1)) || n > catchUpRecords) {
				t.Fatalf("unexpected offset %d after %s", got, at)
			}
			h.rows(append([]string(nil), want[:n]...)...)
			h.append("", " done\n")
			h.start(false)
			defer h.m.close()
			h.rows(append(want, "partial done")...)
			if len(h.published) != len(want)+1-n {
				t.Fatalf("wrong post-restart publications %d", len(h.published))
			}
			if h.state().Generations[0].Offset != int64(data.Len()+len("partial done\n")) {
				t.Fatal("checkpoint differs")
			}
		})
	}
}

func TestAdaptiveCatchUpGuard(t *testing.T) {
	h := setup(t)
	h.write("", "")
	h.start(true)
	var data strings.Builder
	want := make([]string, 0, 2500)
	for i := 0; i < 2500; i++ {
		row := fmt.Sprintf("row-%04d %s", i, strings.Repeat("x", 300))
		want = append(want, row)
		data.WriteString(row + "\n")
	}
	h.append("", data.String())
	approvals, releases := 0, 0
	allowed := false
	h.m.CatchUpGuard = func() func() {
		approvals++
		if !allowed {
			return nil
		}
		return func() { releases++ }
	}
	h.now = h.now.Add(time.Second)
	h.m.step(h.Context(), h.now, true)
	original := min(batchRecords, chunkSize/(len(want[0])+1))
	if approvals != 1 || releases != 0 || len(h.published) != original {
		t.Fatalf("ordinary cap/guard: approvals=%d releases=%d published=%d want=%d", approvals, releases, len(h.published), original)
	}
	allowed = true
	h.m.step(h.Context(), h.now, false)
	// The ordinary read may leave a partial row for the next round.
	enlarged := min(catchUpRecords, (chunkSize+catchUpChunk)/(len(want[0])+1)-original)
	if approvals != 2 || releases != 1 || len(h.published) != original+enlarged {
		t.Fatalf("enlarged cap/guard: approvals=%d releases=%d published=%d want=%d", approvals, releases, len(h.published), original+enlarged)
	}
	h.tick()
	h.rows(want...)
	if releases != approvals-1 {
		t.Fatalf("guard reservation not released: %d/%d", releases, approvals)
	}
}
