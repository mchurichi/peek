package storage

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This opt-in benchmark harness creates deterministic data once, then allows
// independently linked test binaries to reopen the exact same unchanged store.
// Use a separate process for each measurement to avoid retained Go heap state.
func TestReplayBenchmarkHarness(t *testing.T) {
	root, mode := os.Getenv("PEEK_REPLAY_BENCH_PATH"), os.Getenv("PEEK_REPLAY_BENCH_MODE")
	if root == "" || mode == "" {
		t.Skip("opt-in replay benchmark")
	}
	count, err := strconv.Atoi(os.Getenv("PEEK_REPLAY_BENCH_COUNT"))
	if err != nil || count < 1 {
		t.Fatal("invalid count")
	}
	batch, err := strconv.Atoi(os.Getenv("PEEK_REPLAY_BENCH_BATCH"))
	if err != nil || batch < 1 {
		t.Fatal("invalid batch")
	}
	cfg := Config{DBPath: root}
	if mode == "create" {
		// Never initialise an existing directory through the benchmark.
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatal("fixture already exists")
		}
		s, err := NewSegmentStorage(cfg)
		if err != nil {
			t.Fatal(err)
		}
		base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		var previous []byte
		for i := 0; i < count; i += batch {
			n := min(batch, count-i)
			entries := make([]*LogEntry, n)
			for j := 0; j < n; j++ {
				k := i + j
				e := segmentTestEntry(fmt.Sprintf("replay-%09d", k), base.Add(time.Duration(k)*time.Millisecond), []string{"INFO", "WARN", "ERROR"}[k%3])
				e.Fields["variable"] = fmt.Sprintf("event-%d-%x", k, uint64(k)*11400714819323198485)
				e.Message += " " + strings.Repeat(fmt.Sprintf("detail-%x ", uint64(k)*11400714819323198485), k%9)
				entries[j] = e
			}
			next := []byte(fmt.Sprintf("checkpoint-%d", i+n))
			if err = s.CommitSource("synthetic", previous, next, entries); err != nil {
				t.Fatal(err)
			}
			previous = next
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		return
	}
	if mode != "reopen" {
		t.Fatal("invalid mode")
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	s, err := NewSegmentStorage(cfg)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fmt.Printf("REPLAY_BENCH wall_ns=%d alloc_bytes=%d mallocs=%d heap_inuse=%d\\n", elapsed.Nanoseconds(), after.TotalAlloc-before.TotalAlloc, after.Mallocs-before.Mallocs, after.HeapInuse)
	if len(s.index) != count {
		t.Fatalf("index size %d want %d", len(s.index), count)
	}
	checkpoint, err := s.SourceCheckpoint("synthetic")
	if err != nil || string(checkpoint) != fmt.Sprintf("checkpoint-%d", count) {
		t.Fatalf("checkpoint %q %v", checkpoint, err)
	}
	// Check every indexed identity, timestamp and level without broad query
	// allocations polluting startup RSS; ordinary tests validate the full scan.
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < count; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond).UnixNano()
		key := segmentLogKey(ts, fmt.Sprintf("replay-%09d", i))
		ref, ok := s.index[key]
		if !ok || ref.ts != ts || ref.level != []string{"INFO", "WARN", "ERROR"}[i%3] {
			t.Fatalf("missing or wrong identity %d", i)
		}
	}
}
