package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSegmentLockRejectsStaleInode(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "SEGMENTS_LOCK")
	stale := filepath.Join(dir, "old-lock")
	opened, err := os.OpenFile(stale, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if err := verifySegmentLockIdentity(opened, stale); err != nil {
		t.Fatal(err)
	}
	other, err := os.OpenFile(current, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := verifySegmentLockIdentity(opened, current); err == nil {
		t.Fatal("stale inode authorised a different lock path")
	}
	if err := verifySegmentLockIdentity(opened, filepath.Join(dir, "missing")); err == nil {
		t.Fatal("unlinked lock authorised a missing path")
	}
	if err := verifySegmentLockIdentity(other, current); err != nil {
		t.Fatal(err)
	}
}

func TestSegmentLockRejectsSymlinkAndDirectory(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "other-data")
	if err := os.WriteFile(target, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "SEGMENTS_LOCK")
	if err := os.Symlink(target, link); err == nil {
		lock, err := lockSegmentRoot(link)
		if lock != nil {
			_ = lock.Close()
		}
		if err == nil {
			t.Fatal("followed symlink as database lock")
		}
		f, err := os.Open(target)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := verifySegmentLockIdentity(f, link); err == nil {
			t.Fatal("symlink authorised same inode")
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "untouched" {
			t.Fatalf("symlink target changed: %q %v", got, err)
		}
	} else {
		t.Logf("symlink fixture unavailable: %v", err)
	}
	folder := filepath.Join(dir, "folder")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := lockSegmentRoot(folder)
	if lock != nil {
		_ = lock.Close()
	}
	if err == nil {
		t.Fatal("directory authorised as database lock")
	}
}
