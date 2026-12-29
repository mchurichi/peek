//go:build windows

package storage

import (
	"golang.org/x/sys/windows"
	"os"
)

func lockSegmentRoot(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	var overlap windows.Overlapped
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlap)
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Windows does not expose a portable directory fsync. Individual segment and
// marker file handles are synced. Power-loss durability of directory metadata
// needs native filesystem-specific verification before production adoption.
func syncSegmentDir(string) error { return nil }
