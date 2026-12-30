package storage

import (
	"errors"
	"testing"
	"time"
)

func TestCheckpointTransactionAndRetention(t *testing.T) {
	path := t.TempDir()
	db, err := NewSegmentStorage(Config{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	first := &LogEntry{ID: "first", Timestamp: time.Now().Add(-48 * time.Hour), Level: "INFO", Fields: map[string]any{}}
	invalid := &LogEntry{ID: "invalid", Fields: map[string]any{"bad": make(chan int)}}
	prev, next := []byte("initial"), []byte("committed")
	if err := db.CommitSource("app", nil, prev, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitSource("app", prev, next, []*LogEntry{first, invalid}); err == nil {
		t.Fatal("expected serialization failure")
	}
	assert := func(count int, want string) {
		t.Helper()
		b, err := db.SourceCheckpoint("app")
		if err != nil || string(b) != want {
			t.Fatalf("checkpoint %q, %v", b, err)
		}
		_, got, err := db.Query(AllFilter{}, 100, 0)
		if err != nil || got != count {
			t.Fatalf("logs %d, %v", got, err)
		}
	}
	assert(0, "initial")
	if err := db.CommitSource("app", prev, next, []*LogEntry{first}); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitSource("app", prev, next, []*LogEntry{{ID: "stale"}}); !errors.Is(err, ErrStaleCheckpoint) {
		t.Fatal(err)
	}
	assert(1, "committed")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewSegmentStorage(Config{DBPath: path, RetentionDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	assert(0, "committed")
	first.Timestamp = time.Now()
	if err = db.Store(first); err != nil {
		t.Fatal(err)
	}
	if _, err = db.DeleteByLevel("INFO"); err != nil {
		t.Fatal(err)
	}
	assert(0, "committed")
	if err = db.Store(first); err != nil {
		t.Fatal(err)
	}
	if _, err = db.DeleteAll(); err != nil {
		t.Fatal(err)
	}
	assert(0, "committed")
	if err = db.CommitSource("other", nil, prev, nil); err != nil {
		t.Fatal(err)
	}
	if err = db.ResetSource("app"); err != nil {
		t.Fatal(err)
	}
	assert(0, "")
	if err = db.CommitSource("app", next, prev, nil); !errors.Is(err, ErrStaleCheckpoint) {
		t.Fatal(err)
	}
	if b, err := db.SourceCheckpoint("other"); err != nil || string(b) != "initial" {
		t.Fatalf("other checkpoint %s, %v", b, err)
	}
}
