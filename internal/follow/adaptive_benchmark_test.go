package follow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mchurichi/peek/internal/ingest"
	"github.com/mchurichi/peek/pkg/storage"
)

// batchCountingBackend observes real successful durable commits, not a mock write path.
type batchCountingBackend struct {
	ingest.Backend
	commits, rows int
}

func (c *batchCountingBackend) CommitSource(path string, prev, next []byte, rows []*storage.LogEntry) error {
	if err := c.Backend.CommitSource(path, prev, next, rows); err != nil {
		return err
	}
	if len(rows) > 0 {
		c.commits++
		c.rows += len(rows)
	}
	return nil
}

func adaptiveCorpus(n int) string {
	var data strings.Builder
	for i := 0; i < n; i++ {
		// Deterministic variable-width lines, mix JSON/logfmt/plain without requiring elapsed timestamps.
		padding := strings.Repeat("x", 24+(i*193)%900)
		switch i % 3 {
		case 0:
			fmt.Fprintf(&data, "{\"timestamp\":\"2025-01-01T00:00:00Z\",\"message\":\"row-%d %s\",\"level\":\"INFO\"}\n", i, padding)
		case 1:
			fmt.Fprintf(&data, "time=2025-01-01T00:00:00Z level=INFO msg=\"row-%d %s\"\n", i, padding)
		default:
			fmt.Fprintf(&data, "row-%d %s\n", i, padding)
		}
	}
	return data.String()
}

// BenchmarkAdaptiveFollow exercises the actual follower parser, byte framing,
// compare-and-commit transaction and post-commit publication. A new empty DB
// and source are created per operation outside timing. No changing durability.
func BenchmarkAdaptiveFollow(b *testing.B) {
	for _, tc := range []struct {
		name   string
		rows   int
		viewer bool
	}{{"Backlog", 1536, false}, {"SmallAppend", 64, false}, {"ViewerPresent", 1536, true}} {
		b.Run(tc.name, func(b *testing.B) {
			data := adaptiveCorpus(tc.rows)
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			var totalCommits int
			root := b.TempDir()
			b.ResetTimer()
			b.StopTimer()
			for i := 0; i < b.N; i++ {
				dir, err := os.MkdirTemp(root, "case-")
				if err != nil {
					b.Fatal(err)
				}
				path := filepath.Join(dir, "app.log")
				if err = os.WriteFile(path, nil, 0600); err != nil {
					b.Fatal(err)
				}
				db, err := storage.NewBadgerStorage(storage.Config{DBPath: filepath.Join(dir, "db")})
				if err != nil {
					b.Fatal(err)
				}
				counter := &batchCountingBackend{Backend: db}
				published := 0
				m, err := New(ingest.New(counter, "auto", func(*storage.LogEntry) { published++ }), []string{path}, true, db.GetDBPath())
				if err != nil {
					b.Fatal(err)
				}
				if tc.viewer {
					m.CatchUpGuard = func() func() { return nil }
				}
				now := time.Now()
				m.step(context.Background(), now, true)
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
				if err != nil {
					b.Fatal(err)
				}
				if _, err = f.WriteString(data); err != nil {
					b.Fatal(err)
				}
				if err = f.Close(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				for round := 0; ; round++ {
					if !m.step(context.Background(), now.Add(time.Second), round == 0) {
						break
					}
					if round > tc.rows {
						b.Fatal("did not reach EOF")
					}
				}
				b.StopTimer()
				if counter.rows != tc.rows || published != tc.rows || m.sources[path].Generations[0].Offset != int64(len(data)) {
					b.Fatal("incomplete measured source")
				}
				totalCommits += counter.commits
				m.close()
				if err = db.Close(); err != nil {
					b.Fatal(err)
				}
				if err = os.RemoveAll(dir); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(totalCommits)/float64(b.N), "commits/op")
			b.ReportMetric(float64(tc.rows)*float64(b.N)/b.Elapsed().Seconds(), "logs/s")
		})
	}
}
