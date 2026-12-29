package storage

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
)

func formatEntry(id string, when time.Time) *LogEntry {
	return &LogEntry{
		ID: id, Timestamp: when, Level: "INFO",
		Message: "world 世界", Raw: "raw\\message",
		Fields: map[string]any{"nested": map[string]any{"a": []any{float64(42), true, nil}}, "service": "api"},
		Source: &FileSource{Name: "sample.log", Path: "/sample.log", Generation: "gen", Offset: 10, End: 20},
	}
}

func rawLogKey(e *LogEntry) []byte {
	return []byte(fmt.Sprintf("%s%d:%s", logPrefix, e.Timestamp.UnixNano(), e.ID))
}

func makeLegacy(t *testing.T, path string, e *LogEntry) {
	t.Helper()
	db, err := badger.Open(storageOptions(path, false, false))
	if err != nil {
		t.Fatal(err)
	}
	value, err := e.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *badger.Txn) error {
		if err := tx.Set(rawLogKey(e), value); err != nil {
			return err
		}
		if err := tx.Set([]byte(followPrefix+"file"), []byte("checkpoint-a")); err != nil {
			return err
		}
		return tx.SetEntry(&badger.Entry{Key: []byte("future:metadata"), Value: []byte{0, 1, 2}, UserMeta: 7, ExpiresAt: uint64(time.Now().Add(24 * time.Hour).Unix())})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func inspectFormat(t *testing.T, path string, compact bool, count int) ConversionResult {
	t.Helper()
	db, err := openConversionVerification(path, compact)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	digest, err := databaseDigest(db, &compact)
	if err != nil || digest.Logs != count {
		t.Fatalf("format %v digest %+v err %v", compact, digest, err)
	}
	return digest
}

func snapshots(t *testing.T, path string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		// Badger's lock file is transient, not database data.
		if ent.IsDir() || ent.Name() == "LOCK" {
			continue
		}
		out[ent.Name()], err = os.ReadFile(filepath.Join(path, ent.Name()))
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestLegacyStoreStaysCompatible(t *testing.T) {
	path := t.TempDir()
	e := formatEntry("old", time.Now().UTC())
	makeLegacy(t, path, e)
	db, err := NewBadgerStorage(Config{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	if db.binary {
		t.Fatal("legacy store changed format")
	}
	newer := formatEntry("new", e.Timestamp.Add(time.Second))
	if err := db.Store(newer); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitSource("file", []byte("checkpoint-a"), []byte("checkpoint-b"), []*LogEntry{formatEntry("follow", e.Timestamp.Add(2*time.Second))}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	digest := inspectFormat(t, path, false, 3)
	if digest.Metadata != 2 {
		t.Fatalf("metadata %+v", digest)
	}
}

func TestNewStoreRejectsOldAndUnknownMagic(t *testing.T) {
	path := t.TempDir()
	db, err := NewBadgerStorage(Config{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	if !db.binary {
		t.Fatal("new store is not binary")
	}
	if err := db.Store(formatEntry("new", time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := snapshots(t, path)
	if old, err := badger.Open(storageOptions(path, false, false)); err == nil {
		old.Close()
		t.Fatal("legacy Badger options opened a compact store")
	} else if !strings.Contains(err.Error(), "external magic") {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, snapshots(t, path)) {
		t.Fatal("rejected old open modified DB files")
	}
	inspectFormat(t, path, true, 1)

	unknown := t.TempDir()
	raw, err := badger.Open(storageOptions(unknown, false, false).WithExternalMagic(2))
	if err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if x, err := NewBadgerStorage(Config{DBPath: unknown}); err == nil {
		x.Close()
		t.Fatal("accepted unknown generation")
	}
	orphan := t.TempDir()
	if err := os.WriteFile(filepath.Join(orphan, "00001.sst"), []byte("orphan"), 0600); err != nil {
		t.Fatal(err)
	}
	if x, err := NewBadgerStorage(Config{DBPath: orphan}); err == nil {
		x.Close()
		t.Fatal("created database over missing manifest")
	}
}

func TestConvertRoundTripPreservesRecordsAndMetadata(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "legacy")
	compact := filepath.Join(root, "compact")
	rollback := filepath.Join(root, "rollback")
	now := time.Now().UTC()
	makeLegacy(t, legacy, formatEntry("legacy", now.Add(-48*time.Hour)))
	before := snapshots(t, legacy)
	res, err := ConvertDatabase(legacy, compact, true)
	if err != nil || res.Logs != 1 || res.Metadata != 2 {
		t.Fatalf("convert: %+v %v", res, err)
	}
	if !reflect.DeepEqual(before, snapshots(t, legacy)) {
		t.Fatal("source changed during conversion")
	}
	if got := inspectFormat(t, compact, true, 1); got != res {
		t.Fatalf("digest %+v != %+v", got, res)
	}
	db, err := NewBadgerStorage(Config{DBPath: compact})
	if err != nil {
		t.Fatal(err)
	}
	// Mixed values are supported within the protected compact generation.
	mixed := formatEntry("mixed", now.Add(-time.Hour))
	mixed.Level = "WARN"
	oldBytes, _ := mixed.ToJSON()
	if err := db.db.Update(func(tx *badger.Txn) error { return tx.Set(rawLogKey(mixed), oldBytes) }); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitSource("file", []byte("checkpoint-a"), []byte("checkpoint-b"), []*LogEntry{formatEntry("new", now)}); err != nil {
		t.Fatal(err)
	}
	found, count, err := db.Query(AllFilter{}, 20, 0)
	if err != nil || len(found) != 3 || count != 3 {
		t.Fatalf("query %d %d %v", len(found), count, err)
	}
	fields, err := db.GetFields(time.Time{}, time.Time{})
	if err != nil || len(fields) == 0 {
		t.Fatalf("fields %+v %v", fields, err)
	}
	if stats, err := db.GetStats(); err != nil || stats.TotalLogs != count {
		t.Fatalf("mixed stats %+v %v, query count %d", stats, err, count)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Rollback of a mixed protected store must preserve both encodings.
	mixedRollback := filepath.Join(root, "mixed-rollback")
	mixedResult, err := ConvertDatabase(compact, mixedRollback, false)
	if err != nil || mixedResult.Logs != 3 || mixedResult.Metadata != 2 {
		t.Fatalf("mixed rollback %+v %v", mixedResult, err)
	}
	if got := inspectFormat(t, mixedRollback, false, 3); got != mixedResult {
		t.Fatalf("mixed rollback digest %+v != %+v", got, mixedResult)
	}
	db, err = NewBadgerStorage(Config{DBPath: mixedRollback})
	if err != nil {
		t.Fatal(err)
	}
	got, total, err := db.Query(AllFilter{}, 20, 0)
	if err != nil || total != count || !reflect.DeepEqual(got, found) {
		t.Fatalf("mixed rollback changed query records: %d %v", total, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewBadgerStorage(Config{DBPath: compact})
	if err != nil {
		t.Fatal(err)
	}
	if deleted, err := db.DeleteByLevel("WARN"); err != nil || deleted != 1 {
		t.Fatalf("mixed delete %d %v", deleted, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Age-based retention must preserve the checkpoint, not just surviving logs.
	db, err = NewBadgerStorage(Config{DBPath: compact, RetentionDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	if stats, err := db.GetStats(); err != nil || stats.TotalLogs != 1 {
		t.Fatalf("retention %+v %v", stats, err)
	}
	if cp, err := db.SourceCheckpoint("file"); err != nil || !bytes.Equal(cp, []byte("checkpoint-b")) {
		t.Fatalf("checkpoint %q %v", cp, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	res, err = ConvertDatabase(compact, rollback, false)
	if err != nil || res.Logs != 1 || res.Metadata != 2 {
		t.Fatalf("rollback %+v %v", res, err)
	}
	if got := inspectFormat(t, rollback, false, 1); got != res {
		t.Fatalf("rollback digest %+v != %+v", got, res)
	}
	db, err = NewBadgerStorage(Config{DBPath: rollback})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.binary {
		t.Fatal("rolled back database opened as compact")
	}
	if cp, err := db.SourceCheckpoint("file"); err != nil || !bytes.Equal(cp, []byte("checkpoint-b")) {
		t.Fatalf("rollback checkpoint %q %v", cp, err)
	}
	// Original remains recoverable, including its historical checkpoint.
	if !reflect.DeepEqual(before, snapshots(t, legacy)) {
		t.Fatal("original changed after rollback")
	}
	if matches, _ := filepath.Glob(filepath.Join(root, ".peek-convert-*")); len(matches) != 0 {
		t.Fatalf("left staging files after successful conversion: %v", matches)
	}
}

func TestConvertRejectsRunningCorruptAndExistingDestination(t *testing.T) {
	root := t.TempDir()
	src, out := filepath.Join(root, "src"), filepath.Join(root, "out")
	db, err := NewBadgerStorage(Config{DBPath: src})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ConvertDatabase(src, out, false); err == nil {
		t.Fatal("converted active source")
	} else if message := strings.ToLower(err.Error()); !strings.Contains(message, "lock") && !strings.Contains(message, "another process") {
		t.Fatalf("expected real source lock contention, got %v", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("published failed conversion")
	}
	if err := db.db.Update(func(tx *badger.Txn) error { return tx.Set([]byte("log:invalid"), []byte{0, 'P', 'K', 2}) }); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := snapshots(t, src)
	if _, err := ConvertDatabase(src, out, false); err == nil {
		t.Fatal("corrupt data accepted")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("published corrupt conversion")
	}
	if !reflect.DeepEqual(before, snapshots(t, src)) {
		t.Fatal("failed conversion modified source")
	}
	if matches, _ := filepath.Glob(filepath.Join(root, ".peek-convert-*")); len(matches) != 0 {
		t.Fatalf("left failed stage: %v", matches)
	}
	if err := os.Mkdir(out, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ConvertDatabase(src, out, false); err == nil {
		t.Fatal("overwrote existing destination")
	}
	if _, err := ConvertDatabase(src, filepath.Join(src, "nested"), false); err == nil {
		t.Fatal("permitted nested output")
	}
}
