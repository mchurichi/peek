//go:build linux || darwin

package storage

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func allocatedFileBytes(_ string, info os.FileInfo) (int64, error) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(stat.Blocks) * 512, nil
	}
	return info.Size(), nil
}

func availableDiskBytes(path string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}
