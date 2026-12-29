//go:build !linux && !darwin && !windows

package storage

import (
	"errors"
	"os"
)

func allocatedFileBytes(_ string, info os.FileInfo) (int64, error) { return info.Size(), nil }
func availableDiskBytes(string) (int64, error) {
	return 0, errors.New("free disk measurement unsupported on this OS")
}
