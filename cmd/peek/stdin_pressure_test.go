package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/mchurichi/peek/pkg/storage"
)

func TestStdinPressureRetainsRecordUntilCommitted(t *testing.T) {
	calls := 0
	commit := func() error {
		calls++
		if calls < 3 {
			return fmt.Errorf("before write: %w", storage.ErrSegmentSpacePressure)
		}
		return nil
	}
	stop, err := commitStdinRecord(commit, nil, nil, time.Millisecond)
	if stop || err != nil || calls != 3 {
		t.Fatalf("stop=%v err=%v calls=%d", stop, err, calls)
	}
}

func TestStdinTerminalFailureStopsWithoutRetry(t *testing.T) {
	terminal := errors.New("uncertain synced append")
	calls := 0
	stop, err := commitStdinRecord(func() error { calls++; return terminal }, nil, nil, time.Millisecond)
	if !stop || !errors.Is(err, terminal) || calls != 1 {
		t.Fatalf("stop=%v err=%v calls=%d", stop, err, calls)
	}
}

func TestStdinPressureShutdownReportsUncommittedRecord(t *testing.T) {
	stopSignal := make(chan os.Signal, 1)
	stopSignal <- os.Interrupt
	calls := 0
	stop, err := commitStdinRecord(func() error { calls++; return storage.ErrSegmentSpacePressure }, stopSignal, nil, time.Hour)
	if !stop || !errors.Is(err, storage.ErrSegmentSpacePressure) || calls != 1 {
		t.Fatalf("stop=%v err=%v calls=%d", stop, err, calls)
	}
}

func TestStdinPressureServerFailureReportsBothErrors(t *testing.T) {
	errorsCh := make(chan error, 1)
	failure := errors.New("server stopped")
	errorsCh <- failure
	calls := 0
	stop, err := commitStdinRecord(func() error { calls++; return storage.ErrSegmentSpacePressure }, nil, errorsCh, time.Hour)
	if !stop || !errors.Is(err, storage.ErrSegmentSpacePressure) || !errors.Is(err, failure) || calls != 1 {
		t.Fatalf("stop=%v err=%v calls=%d", stop, err, calls)
	}
}

func TestStdinPressureThenAmbiguousFailureStops(t *testing.T) {
	failure := errors.New("uncertain append")
	calls := 0
	stop, err := commitStdinRecord(func() error {
		calls++
		if calls == 1 {
			return storage.ErrSegmentSpacePressure
		}
		return failure
	}, nil, nil, time.Millisecond)
	if !stop || !errors.Is(err, failure) || calls != 2 {
		t.Fatalf("stop=%v err=%v calls=%d", stop, err, calls)
	}
}

// The reader returns precisely one line per read, so this probe distinguishes
// the scanner actively reading another record from its internal byte buffer.
type stdinReadProbe struct {
	calls chan int
	n     int
}

func (r *stdinReadProbe) Read(p []byte) (int, error) {
	r.n++
	r.calls <- r.n
	switch r.n {
	case 1:
		return copy(p, "first\n"), nil
	case 2:
		return copy(p, "second\n"), nil
	default:
		return 0, io.EOF
	}
}

func TestStdinScannerWaitsForAcknowledgement(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	probe := &stdinReadProbe{calls: make(chan int, 3)}
	lines := scanInput(ctx, probe)
	first := <-lines
	if first.line != "first" || <-probe.calls != 1 {
		t.Fatal("bad initial input")
	}
	// Confirm no second Read/Scan while a commit attempt retains this line.
	select {
	case n := <-probe.calls:
		t.Fatalf("read %d before acknowledging first record", n)
	case <-time.After(30 * time.Millisecond):
	}
	first.acknowledge(ctx)
	if got := <-probe.calls; got != 2 {
		t.Fatalf("next read %d", got)
	}
	second := <-lines
	if second.line != "second" {
		t.Fatalf("next line %q", second.line)
	}
	// Terminal failure/shutdown aborts without acknowledging the second record.
	cancel()
	select {
	case _, ok := <-lines:
		if ok {
			t.Fatal("scanner yielded after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("scanner blocked awaiting acknowledgement after shutdown")
	}
	select {
	case n := <-probe.calls:
		t.Fatalf("read %d after terminal stop", n)
	default:
	}
}
