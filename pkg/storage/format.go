package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v4"
)

// Old Peek versions use Badger external magic 0. A distinct manifest version
// prevents them opening a binary store (including for destructive db commands)
// before any retention, query or checkpoint handling can occur.
const binaryStorageMagic uint16 = 1

func storageOptions(path string, readOnly bool, compact bool) badger.Options {
	opts := badger.DefaultOptions(path).WithLogger(nil).WithSyncWrites(true).WithReadOnly(readOnly)
	if compact {
		opts = opts.WithExternalMagic(binaryStorageMagic)
	}
	return opts
}

func openStorageDatabase(path string, readOnly bool) (*badger.DB, bool, error) {
	// A missing manifest in a nonempty directory is not a new store. Refuse
	// to create a replacement manifest over unrelated or damaged files.
	if _, err := os.Stat(filepath.Join(path, "MANIFEST")); os.IsNotExist(err) {
		if readOnly {
			return nil, false, fmt.Errorf("source has no Badger manifest: %s", path)
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, false, err
		}
		if len(entries) != 0 {
			return nil, false, fmt.Errorf("refusing to open nonempty database directory without MANIFEST: %s", path)
		}
	} else if err != nil {
		return nil, false, err
	}
	db, err := badger.Open(storageOptions(path, readOnly, true))
	if err == nil {
		return db, true, nil
	}
	// The pinned Badger version returns this specific mismatch before opening
	// database tables. Only the known legacy version is eligible for fallback;
	// never retry using magic 0 on corruption, contention or unknown versions.
	expected := fmt.Sprintf("cannot open DB because the external magic number doesn't match, expected: %d, version present in manifest: 0", binaryStorageMagic)
	if strings.TrimSpace(err.Error()) != expected {
		return nil, false, err
	}
	db, err = badger.Open(storageOptions(path, readOnly, false))
	if err != nil {
		return nil, false, err
	}
	return db, false, nil
}

func serializeEntry(entry *LogEntry, compact bool) ([]byte, error) {
	if compact {
		return encodeStored(entry)
	}
	return entry.ToJSON()
}

// StorageFormat reports the selected on-disk format; API JSON is unchanged.
func (s *BadgerStorage) StorageFormat() string {
	if s.binary {
		return "binary (v1)"
	}
	return "json (legacy)"
}
