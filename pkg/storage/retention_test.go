package storage

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
)

func testRetentionStorage(t *testing.T, size int64, days int) *BadgerStorage {
	t.Helper()
	s, err := NewBadgerStorage(Config{DBPath: t.TempDir(), RetentionSize: size, RetentionDays: days})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func fakeDisk(t *testing.T, s *BadgerStorage, usage diskUsage, probeErr error) error {
	t.Helper()
	s.maintenanceMu.Lock()
	s.retention.probe = func(string) (diskUsage, error) { return usage, probeErr }
	s.maintenanceMu.Unlock()
	return s.enforceRetention()
}

func retainedIDs(t *testing.T, s *BadgerStorage) map[string]bool {
	t.Helper()
	logs, n, err := s.Query(AllFilter{}, 10000, 0)
	if err != nil || n != len(logs) {
		t.Fatalf("query %d %d %v", n, len(logs), err)
	}
	ids := map[string]bool{}
	for _, entry := range logs {
		ids[entry.ID] = true
	}
	return ids
}

func TestRetentionCombinedIndependentAndCheckpoint(t *testing.T) {
	s := testRetentionStorage(t, mib, 0)
	if err := fakeDisk(t, s, diskUsage{allocated: 0, available: 1024 * mib}, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rows := []*LogEntry{{ID: "expired", Timestamp: now.AddDate(0, 0, -2), Raw: "old", Message: "old"}}
	for i := 0; i < 40; i++ {
		rows = append(rows, &LogEntry{ID: fmt.Sprintf("new-%02d", i), Timestamp: now.Add(time.Duration(i) * time.Second),
			Raw: strings.Repeat("x", 20<<10), Message: strings.Repeat("y", 20<<10)})
	}
	// Keep transactions within their native batch limits.
	var prev []byte
	for i := 0; i < len(rows); i += 8 {
		next := []byte(fmt.Sprint(i))
		if err := s.CommitSource("file", prev, next, rows[i:min(i+8, len(rows))]); err != nil {
			t.Fatal(err)
		}
		prev = next
	}
	if len(retainedIDs(t, s)) != len(rows) {
		t.Fatal("fixture changed before applying combined limits")
	}
	s.maintenanceMu.Lock()
	s.retentionDays = 1
	s.maintenanceMu.Unlock()
	if err := fakeDisk(t, s, diskUsage{allocated: mib + 180<<10, apparent: 32 * mib, available: 1024 * mib}, nil); err != nil {
		t.Fatal(err)
	}
	ids := retainedIDs(t, s)
	if ids["expired"] || ids["new-00"] || !ids["new-39"] || len(ids) >= 40 {
		t.Fatalf("combined policy retained unexpected IDs: %+v", ids)
	}
	cp, err := s.SourceCheckpoint("file")
	if err != nil || !bytes.Equal(cp, prev) {
		t.Fatalf("checkpoint %q %v", cp, err)
	}
}

func TestSizeEvictionDoesNotDeleteViableLiveSetForWALOverhead(t *testing.T) {
	s := testRetentionStorage(t, 2*mib, 0)
	now := time.Now()
	for i := 0; i < 16; i++ {
		addEntry(t, s, fmt.Sprint(i), now.Add(time.Duration(i)*time.Second), "INFO", nil)
	}
	// Actual disk excess can be only obsolete WAL/compaction copies. Repeated
	// samples must not erase small retained histories to chase that overhead.
	for i := 0; i < 4; i++ {
		if err := fakeDisk(t, s, diskUsage{allocated: 12*mib - int64(i)*mib, apparent: 100 * mib, available: 1024 * mib}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(retainedIDs(t, s)); n != 16 {
		t.Fatalf("transient allocation deleted live data: %d", n)
	}
}

func TestNumericOldestSelectionAndDisabledLimits(t *testing.T) {
	s := testRetentionStorage(t, 0, 0)
	addEntry(t, s, "positive-short", time.Unix(1, 0), "INFO", nil)
	addEntry(t, s, "positive-long", time.Now(), "INFO", nil)
	addEntry(t, s, "negative-near", time.Unix(-1, 0), "INFO", nil)
	addEntry(t, s, "negative-old", time.Unix(-86400, 0), "INFO", nil)
	if err := fakeDisk(t, s, diskUsage{allocated: 1024 * mib, available: 1024 * mib}, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(retainedIDs(t, s)); n != 4 {
		t.Fatalf("disabled policy deleted logs: %d", n)
	}
	if err := s.deleteOldestEntries(1); err != nil {
		t.Fatal(err)
	}
	ids := retainedIDs(t, s)
	if ids["negative-old"] || !ids["negative-near"] || !ids["positive-short"] || !ids["positive-long"] {
		t.Fatalf("wrong chronological eviction: %+v", ids)
	}
}

func TestAgeExpiresWhileIdle(t *testing.T) {
	s := testRetentionStorage(t, 0, 1)
	now := time.Now()
	addEntry(t, s, "soon", now.AddDate(0, 0, -1).Add(2*time.Second), "INFO", nil)
	addEntry(t, s, "fresh", now, "INFO", nil)
	if len(retainedIDs(t, s)) != 2 {
		t.Fatal("premature expiry")
	}
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		ids := retainedIDs(t, s)
		if !ids["soon"] && ids["fresh"] {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("expired event remained without writes")
}

func TestWritableStartupRequiresReserve(t *testing.T) {
	const reserve = 64 * mib
	for _, tc := range []struct {
		name    string
		free    int64
		err     error
		blocked bool
	}{
		{"low space", reserve - 1, nil, true},
		{"measurement failure", 0, errors.New("probe failed"), true},
		{"at reserve", reserve, nil, false},
		{"above reserve", 2 * reserve, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStartupSpace("unused", reserve, func(string) (int64, error) { return tc.free, tc.err })
			if errors.Is(err, ErrStoragePressure) != tc.blocked || (!tc.blocked && err != nil) {
				t.Fatalf("startup space check = %v", err)
			}
		})
	}
}

func TestPressureRefusesWholeTransactionAndRecovers(t *testing.T) {
	s := testRetentionStorage(t, 4*mib, 0)
	now := time.Now()
	e := &LogEntry{ID: "blocked", Timestamp: now, Raw: "blocked", Message: "blocked"}
	if err := s.CommitSource("file", nil, []byte("a"), nil); err != nil {
		t.Fatal(err)
	}
	status := s.RetentionStatus()
	if err := fakeDisk(t, s, diskUsage{allocated: status.AdmissionHighBytes + 1, available: 1024 * mib}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitSource("file", []byte("a"), []byte("b"), []*LogEntry{e}); !errors.Is(err, ErrStoragePressure) {
		t.Fatalf("checkpoint admission returned %v", err)
	}
	if err := s.Store(e); !errors.Is(err, ErrStoragePressure) {
		t.Fatalf("stdin admission returned %v", err)
	}
	cp, _ := s.SourceCheckpoint("file")
	if string(cp) != "a" || len(retainedIDs(t, s)) != 0 {
		t.Fatal("refused writes advanced checkpoint or stored records")
	}
	if !s.RetentionStatus().Pressure {
		t.Fatal("pressure not observable")
	}
	if err := fakeDisk(t, s, diskUsage{allocated: 1 * mib, available: status.ReserveBytes - 1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Store(e); !errors.Is(err, ErrStoragePressure) {
		t.Fatalf("free reserve not enforced: %v", err)
	}
	if err := fakeDisk(t, s, diskUsage{}, errors.New("probe failed")); err == nil {
		t.Fatal("missing probe error")
	}
	if err := s.Store(e); !errors.Is(err, ErrStoragePressure) {
		t.Fatalf("unmeasured write allowed: %v", err)
	}
	if s.RetentionStatus().MeasurementError == "" {
		t.Fatal("measurement error hidden")
	}
	if err := fakeDisk(t, s, diskUsage{allocated: 1 * mib, available: 1024 * mib}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitSource("file", []byte("a"), []byte("b"), []*LogEntry{e}); err != nil {
		t.Fatal(err)
	}
	cp, _ = s.SourceCheckpoint("file")
	if string(cp) != "b" || len(retainedIDs(t, s)) != 1 || s.RetentionStatus().Pressure {
		t.Fatal("recovery failed")
	}
}

func TestMaintenanceAndIntakeShareFreeReserve(t *testing.T) {
	s := testRetentionStorage(t, 0, 0)
	r := s.retention
	// Hold the maintenance lock so periodic probes cannot change the
	// deterministic sample while the injected rewrite is blocked.
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	originalGC := r.gc
	defer func() { r.gc = originalGC }()
	budget := r.gcBudget
	reserve := s.RetentionStatus().ReserveBytes
	r.probe = func(string) (diskUsage, error) {
		return diskUsage{available: reserve + budget + 100}, nil
	}
	if err := s.sampleDisk(time.Now(), true); err != nil {
		t.Fatal(err)
	}
	if err := s.reserveWrite(101); err != nil {
		t.Fatal(err)
	}
	if err := s.reserveMaintenance(budget); !errors.Is(err, ErrStoragePressure) {
		t.Fatalf("maintenance ignored a pending intake reservation: %v", err)
	}
	s.finishWrite(101, false)
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	r.gc = func(float64) error { close(started); <-release; return nil }
	go func() { done <- s.guardedGC() }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("rewrite not admitted: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("rewrite did not start")
	}
	if err := s.reserveWrite(101); !errors.Is(err, ErrStoragePressure) {
		close(release)
		<-done
		t.Fatalf("intake ignored active GC reservation: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := s.reserveWrite(101); !errors.Is(err, ErrStoragePressure) {
		t.Fatalf("intake ignored unsampled maintenance allocation: %v", err)
	}
	if err := s.sampleDisk(time.Now(), true); err != nil {
		t.Fatal(err)
	}
	if err := s.reserveWrite(101); err != nil {
		t.Fatalf("fresh sample did not recover: %v", err)
	}
	s.finishWrite(101, false)
}

func TestExplicitMaintenanceCannotConsumeFreeReserve(t *testing.T) {
	s := testRetentionStorage(t, 0, 0)
	addEntry(t, s, "keep", time.Now(), "INFO", nil)
	if err := s.CommitSource("file", nil, []byte("keep"), nil); err != nil {
		t.Fatal(err)
	}
	status := s.RetentionStatus()
	if err := fakeDisk(t, s, diskUsage{available: status.ReserveBytes + s.retention.deleteBudget - 1}, nil); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteAll(); n != 0 || !errors.Is(err, ErrStoragePressure) {
		t.Fatalf("manual cleanup allocated into reserve: %d %v", n, err)
	}
	if err := s.ResetSource("file"); !errors.Is(err, ErrStoragePressure) {
		t.Fatalf("checkpoint reset allocated into reserve: %v", err)
	}
	cp, err := s.SourceCheckpoint("file")
	if err != nil || string(cp) != "keep" || !retainedIDs(t, s)["keep"] {
		t.Fatal("refused maintenance changed records or cursor")
	}
}

func TestGCErrorAndNoRewriteAreDistinct(t *testing.T) {
	s := testRetentionStorage(t, 0, 0)
	setGC := func(e error) {
		s.maintenanceMu.Lock()
		s.retention.gc = func(float64) error { return e }
		s.retention.nextGC = time.Time{}
		s.maintenanceMu.Unlock()
	}
	setGC(errors.New("rewrite failed"))
	if _, err := s.maintenancePass(false); err != nil {
		t.Fatal(err)
	}
	if status := s.RetentionStatus(); status.GCState != "retrying" || status.GCError != "rewrite failed" {
		t.Fatalf("GC status %+v", status)
	}
	setGC(badger.ErrNoRewrite)
	if _, err := s.maintenancePass(false); err != nil {
		t.Fatal(err)
	}
	if status := s.RetentionStatus(); status.GCState != "nothing eligible" || status.GCError != "" {
		t.Fatalf("no rewrite status %+v", status)
	}
}

func TestBoundedLargeAgeDeletionWithReaders(t *testing.T) {
	s := testRetentionStorage(t, 0, 0)
	now := time.Now().UTC()
	// Seed over a scan and many deletion batches without a real user DB.
	const n = 5000
	for start := 0; start < n; start += 200 {
		err := s.db.Update(func(tx *badger.Txn) error {
			for i := start; i < min(start+200, n); i++ {
				entry := &LogEntry{ID: fmt.Sprintf("old-%05d", i), Timestamp: now.Add(-48 * time.Hour), Raw: "old"}
				e, err := encodeEntry(entry)
				if err != nil {
					return err
				}
				if err = tx.Set(e.key, e.value); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CommitSource("file", nil, []byte("keep"), []*LogEntry{{ID: "fresh", Timestamp: now, Raw: "fresh"}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	reader := make(chan error, 1)
	go func() {
		for {
			select {
			case <-done:
				reader <- nil
				return
			default:
			}
			if _, _, err := s.Query(AllFilter{}, 10, 0); err != nil {
				reader <- err
				return
			}
		}
	}()
	count, err := s.DeleteOlderThan(now.AddDate(0, 0, -1))
	close(done)
	if e := <-reader; e != nil {
		t.Fatal(e)
	}
	if err != nil || count != n {
		t.Fatalf("bounded age delete %d/%d %v", count, n, err)
	}
	if ids := retainedIDs(t, s); len(ids) != 1 || !ids["fresh"] {
		t.Fatalf("wrong live set %+v", ids)
	}
	if cp, err := s.SourceCheckpoint("file"); err != nil || string(cp) != "keep" {
		t.Fatalf("checkpoint %q %v", cp, err)
	}
}

func TestSmallTargetAllowsMaximumFileRecordAndLegacyFormat(t *testing.T) {
	path := t.TempDir()
	raw, err := badger.Open(badger.DefaultOptions(path).WithLogger(nil).WithSyncWrites(true))
	if err != nil {
		t.Fatal(err)
	}
	entry := &LogEntry{ID: "old", Timestamp: time.Now(), Raw: "legacy"}
	e, err := encodeEntry(entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Update(func(tx *badger.Txn) error { return tx.Set(e.key, e.value) }); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := NewBadgerStorage(Config{DBPath: path, RetentionSize: 8 * mib, RetentionDays: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	big := strings.Repeat("\x01", 256<<10)
	in := &LogEntry{ID: "max-file-line", Timestamp: time.Now(), Raw: big, Message: big}
	if err := s.CommitSource("file", nil, []byte("done"), []*LogEntry{in}); err != nil {
		t.Fatalf("maximal escaped file record: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	// Same Badger version/default options as old releases; no generation or
	// API/storage encoding change. Decode both exact JSON values directly.
	raw, err = badger.Open(badger.DefaultOptions(path).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	key, _ := encodeEntry(in)
	err = raw.View(func(tx *badger.Txn) error {
		for _, k := range []encodedEntry{e, key} {
			item, err := tx.Get(k.key)
			if err != nil {
				return err
			}
			value, err := item.ValueCopy(nil)
			if err != nil {
				return err
			}
			if !bytes.Equal(value, k.value) {
				return errors.New("legacy JSON value changed")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
