package storage

import (
	"errors"
	"fmt"
	"os"
)

// Refuse symlinks, devices and directories rather than following them when
// opening a database lock. O_NOFOLLOW additionally closes the Linux/macOS
// check/open race; the identity check after acquire applies on every platform.
func checkSegmentLockPath(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("segment lock path is not a regular file")
	}
	return nil
}

// A purge may have acquired the same lock and unlinked it while a starting
// process held an open descriptor but had not yet locked it. Locking that
// stale inode cannot coordinate with a recreated path. Verify identity after
// taking the lock, before opening or modifying any generation.
func verifySegmentLockIdentity(f *os.File, path string) error {
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("segment lock path changed while acquiring lock: %w", err)
	}
	if !opened.Mode().IsRegular() || !current.Mode().IsRegular() {
		return errors.New("segment lock path changed while acquiring lock; retry opening the database")
	}
	same, err := sameSegmentLockFile(f, path, opened, current)
	if err != nil {
		return fmt.Errorf("verify segment lock identity: %w", err)
	}
	if !same {
		return errors.New("segment lock path changed while acquiring lock; retry opening the database")
	}
	return nil
}
