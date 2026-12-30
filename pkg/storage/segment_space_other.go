//go:build !linux && !darwin && !windows

package storage

import "errors"

func segmentAvailableBytes(string) (int64, error) {
	return 0, errors.New("free space measurement unavailable on this platform")
}
