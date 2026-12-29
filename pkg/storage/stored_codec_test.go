package storage

import (
	"bytes"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
)

func TestStoredCodecParity(t *testing.T) {
	ts := time.Date(2026, 12, 29, 0, 1, 2, 345678901, time.FixedZone("test", -3*3600-30*60))
	for _, e := range []*LogEntry{
		{ID: "abc", Timestamp: ts, Level: "", Message: "hello 世界\x00", Raw: "\xff\xfe", Fields: nil},
		{ID: "", Timestamp: time.Time{}, Fields: map[string]any{}},
		{ID: "123", Timestamp: ts, Level: "WARN", Message: "a\\b\n", Raw: "raw \u2028 \"<tag>\"", Fields: map[string]any{"num": int64(12345), "nested": map[string]any{"x": []any{true, nil, "世界", -12.34}}, "empty": map[string]any{}, "@source.name": "payload"}, Source: &FileSource{Name: "log\xff", Path: "/x\xff/y", Generation: "id", Offset: -2, End: math.MaxInt64}},
	} {
		legacy, err := e.ToJSON()
		if err != nil {
			t.Fatal(err)
		}
		want, err := FromJSON(legacy)
		if err != nil {
			t.Fatal(err)
		}
		binaryValue, err := encodeStored(e)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeStored(binaryValue)
		if err != nil {
			t.Fatal(err)
		}
		// Compare public JSON exactly, including numbers and UTF8 normalisation.
		g, err := got.ToJSON()
		if err != nil {
			t.Fatal(err)
		}
		w, err := want.ToJSON()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(g, w) {
			t.Fatalf("got %s want %s", g, w)
		}
		if !reflect.DeepEqual(got.Fields, want.Fields) {
			t.Fatalf("field types changed: %#v != %#v", got.Fields, want.Fields)
		}
		old, err := decodeStored(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(old, want) {
			t.Fatal("legacy changed")
		}
		for i := 1; i < len(binaryValue); i++ {
			if _, err := decodeStored(binaryValue[:i]); err == nil {
				t.Fatalf("accepted truncated at %d/%d", i, len(binaryValue))
			}
		}
		if _, err := decodeStored(append(binaryValue, 0)); err == nil {
			t.Fatal("accepted trailing bytes")
		}
	}
	for _, entry := range []*LogEntry{
		{Fields: map[string]any{"nan": math.NaN()}},
		{Timestamp: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		if _, err := entry.ToJSON(); err == nil {
			t.Fatal("bad test: JSON accepted")
		}
		if _, err := encodeStored(entry); err == nil {
			t.Fatal("binary accepted invalid JSON value")
		}
	}
	if _, err := decodeStored([]byte{0, 'P', 'K', 2}); err == nil {
		t.Fatal("accepted unknown version")
	}
}

func TestStoredCodecMixedDatabase(t *testing.T) {
	path := t.TempDir()
	db, err := NewBadgerStorage(Config{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	a := &LogEntry{ID: "legacy", Timestamp: time.Now().UTC(), Fields: map[string]any{"key": "a"}}
	b := &LogEntry{ID: "binary", Timestamp: a.Timestamp.Add(time.Second), Fields: map[string]any{"key": "b"}}
	legacy, err := a.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	err = db.db.Update(func(tx *badger.Txn) error {
		return tx.Set([]byte(fmt.Sprintf("%s%d:%s", logPrefix, a.Timestamp.UnixNano(), a.ID)), legacy)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Store(b); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewBadgerStorage(Config{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, n, err := db.Query(AllFilter{}, 10, 0)
	if err != nil || n != 2 || len(got) != 2 || got[0].ID != a.ID || got[1].ID != b.ID {
		t.Fatalf("mixed DB: %v %d %v", got, n, err)
	}
	stats, err := db.GetStats()
	if err != nil || stats.TotalLogs != 2 {
		t.Fatalf("stats: %+v %v", stats, err)
	}
}
