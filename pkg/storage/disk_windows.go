//go:build windows

package storage

import (
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getCompressedFileSize = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetCompressedFileSizeW")

// Windows reports allocated size of sparse/compressed files via this API;
// apparent length would wildly overstate space used by Badger's mmap files.
func allocatedFileBytes(path string, info os.FileInfo) (int64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var high uint32
	low, _, callErr := getCompressedFileSize.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&high)))
	if uint32(low) == 0xffffffff && callErr != syscall.Errno(0) {
		// Badger owns LOCK exclusively; it is tiny and not a data file.
		if info.Name() == "LOCK" {
			return info.Size(), nil
		}
		return 0, callErr
	}
	return int64(high)<<32 | int64(uint32(low)), nil
}

func availableDiskBytes(path string) (int64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return 0, err
	}
	return int64(free), nil
}
