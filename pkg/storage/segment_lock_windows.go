//go:build windows

package storage

import (
	"golang.org/x/sys/windows"
	"os"
)

func lockSegmentRoot(path string) (*os.File, error) {
	if err := checkSegmentLockPath(path); err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	// Open a reparse point itself rather than following a path replaced
	// by a symlink between the preliminary check and the open.
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	var overlap windows.Overlapped
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlap)
	if err != nil {
		f.Close()
		return nil, err
	}
	if err = verifySegmentLockIdentity(f, path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// os.SameFile may lazily reopen an Lstat path with no sharing flags on
// Windows; that can conflict with the existing read/write lock handle.
// Query file IDs by handle, reopening for attributes only with explicit
// sharing and without following reparse points.
func sameSegmentLockFile(opened *os.File, path string, _, _ os.FileInfo) (bool, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	current, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(current)
	var a, b windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(opened.Fd()), &a); err != nil {
		return false, err
	}
	if err := windows.GetFileInformationByHandle(current, &b); err != nil {
		return false, err
	}
	invalid := uint32(windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_REPARSE_POINT)
	if a.FileAttributes&invalid != 0 || b.FileAttributes&invalid != 0 {
		return false, nil
	}
	return a.VolumeSerialNumber == b.VolumeSerialNumber && a.FileIndexHigh == b.FileIndexHigh && a.FileIndexLow == b.FileIndexLow, nil
}

// Windows does not expose a portable directory fsync. Individual segment and
// marker file handles are synced. Power-loss durability of directory metadata
// needs native filesystem-specific verification before production adoption.
func syncSegmentDir(string) error { return nil }
