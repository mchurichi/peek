//go:build !windows

package storage

import (
	"golang.org/x/sys/unix"
	"os"
)

func lockSegmentRoot(path string) (*os.File, error) {
	if err := checkSegmentLockPath(path); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err = verifySegmentLockIdentity(f, path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func sameSegmentLockFile(_ *os.File, _ string, opened, current os.FileInfo) (bool, error) {
	return os.SameFile(opened, current), nil
}

func syncSegmentDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
