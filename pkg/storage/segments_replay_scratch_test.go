package storage

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestReplayScratchDoesNotAliasCheckpointState(t *testing.T) {
	root := t.TempDir()
	s := openSegmentTest(t, root, 4<<20)
	ts := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	first := segmentTestEntry("first", ts, "INFO")
	large := segmentTestEntry("large", ts.Add(time.Second), "WARN")
	large.Message = strings.Repeat("large-frame", 120000)
	last := segmentTestEntry("last", ts.Add(2*time.Second), "ERROR")
	for _, item := range []struct {
		path   string
		state  []byte
		record *LogEntry
	}{
		{"a", []byte("first checkpoint"), first},
		{"b", []byte("second state"), large},
		{"c", []byte("last checkpoint"), last},
	} {
		if err := s.CommitSource(item.path, nil, item.state, []*LogEntry{item.record}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openSegmentTest(t, root, 4<<20)
	defer s.Close()
	for path, want := range map[string][]byte{"a": []byte("first checkpoint"), "b": []byte("second state"), "c": []byte("last checkpoint")} {
		got, err := s.SourceCheckpoint(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s checkpoint %q: %v", path, got, err)
		}
	}
	segmentIDs(t, s, "first", "large", "last")
	entries, n, err := s.Query(AllFilter{}, 3, 0)
	if err != nil || n != 3 || entries[1].Message != large.Message {
		t.Fatalf("replayed payload changed %d %v", n, err)
	}
}

func TestReplayScratchDoesNotRetainLargeFrames(t *testing.T) {
	var scratch []byte
	small := replayBuffer(&scratch, 128)
	large := replayBuffer(&scratch, replayScratchLimit+1)
	if len(large) != replayScratchLimit+1 || cap(scratch) != 128 {
		t.Fatal("large frame retained")
	}
	again := replayBuffer(&scratch, 64)
	if &again[0] != &small[0] {
		t.Fatal("small frame not reused")
	}
}
