//go:build windows

package storage

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/dgraph-io/badger/v4"
)

// Badger v4.9.6 intentionally rejects ReadOnly on Windows. Acquire exactly
// its Windows exclusive LOCK handle (dir_windows.go), and hold it while
// working on a separate filesystem copy. The original is never opened
// read-write and Badger's normal locking is not disabled on either copy.
func openConversionSource(path, parent string) (*badger.DB, func(), error) {
	if _, err := os.Stat(filepath.Join(path, "MANIFEST")); err != nil {
		return nil, nil, fmt.Errorf("find source manifest: %w", err)
	}
	lockPath, err := syscall.UTF16PtrFromString(filepath.Join(path, "LOCK"))
	if err != nil {
		return nil, nil, err
	}
	const fileAttributeTemporary = 0x00000100
	const fileFlagDeleteOnClose = 0x04000000
	handle, err := syscall.CreateFile(lockPath, 0, 0, nil, syscall.OPEN_ALWAYS,
		fileAttributeTemporary|fileFlagDeleteOnClose, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot lock source database: %w", err)
	}
	snapshot, err := os.MkdirTemp(parent, ".peek-convert-source-")
	if err != nil {
		_ = syscall.CloseHandle(handle)
		return nil, nil, err
	}
	cleanup := func() {
		_ = os.RemoveAll(snapshot)
		_ = syscall.CloseHandle(handle)
	}
	if err := copyWindowsSource(path, snapshot); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("copy locked source: %w", err)
	}
	db, _, err := openStorageDatabase(snapshot, false)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("open disposable source snapshot: %w", err)
	}
	return db, func() {
		_ = db.Close()
		cleanup()
	}, nil
}

func copyWindowsSource(path, snapshot string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == "LOCK" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected source database entry %q", entry.Name())
		}
		if err := copySourceFile(filepath.Join(path, entry.Name()), filepath.Join(snapshot, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copySourceFile(source, output string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	dst, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, input)
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func openConversionVerification(path string, compact bool) (*badger.DB, error) {
	// This path is a private, completed staging copy, not the original.
	return badger.Open(storageOptions(path, false, compact))
}
