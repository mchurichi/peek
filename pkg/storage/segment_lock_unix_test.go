//go:build !windows

package storage

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A starting process can possess an open lock descriptor before it takes
// flock. A purge may unlink that inode, and a later process can create and
// lock a new inode at the same path. Demonstrate that both inode locks can
// succeed, but only the current inode authorizes opening the store.
func TestSegmentLockRejectsUnlinkedAcquiredInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SEGMENTS_LOCK")
	paused, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer paused.Close()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fresh, err := lockSegmentRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if err := unix.Flock(int(paused.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("stale inode should be independently lockable: %v", err)
	}
	if err := verifySegmentLockIdentity(paused, path); err == nil {
		t.Fatal("acquired stale inode authorised the new lock path")
	}
	if err := verifySegmentLockIdentity(fresh, path); err != nil {
		t.Fatal(err)
	}
}
