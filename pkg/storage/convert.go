package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v4"
)

// ConversionResult describes a verified, offline copy. Neither source data nor
// configuration is modified. The caller selects the new path after completion.
type ConversionResult struct {
	Logs, Metadata int
	Digest         string
}

func pathWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ConvertDatabase creates a new database in the requested format from a closed
// source. It copies all visible user keys, preserving checkpoint bytes and
// metadata, then reopens and verifies the destination before publication.
func ConvertDatabase(source, output string, compact bool) (result ConversionResult, err error) {
	source, err = filepath.Abs(expandPath(source))
	if err != nil {
		return result, err
	}
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return result, fmt.Errorf("find source: %w", err)
	}
	output, err = filepath.Abs(expandPath(output))
	if err != nil {
		return result, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(output))
	if err != nil {
		return result, fmt.Errorf("find destination parent: %w", err)
	}
	output = filepath.Join(parent, filepath.Base(output))
	if pathWithin(output, source) || pathWithin(source, output) {
		return result, fmt.Errorf("source and destination must be separate directories")
	}
	if _, err := os.Lstat(output); err == nil || !os.IsNotExist(err) {
		return result, fmt.Errorf("destination must not exist: %s", output)
	}

	// Hold the source lock until the verified copy is published. Windows
	// uses a disposable source snapshot because Badger rejects read-only
	// opens there. No Peek constructor/retention is used here.
	src, closeSource, err := openConversionSource(source, parent)
	if err != nil {
		return result, fmt.Errorf("open source for conversion (stop Peek first): %w", err)
	}
	defer closeSource()

	// Stage next to the destination, never in the source. A killed conversion
	// can leave a .peek-convert-* directory, but not the requested output.
	stage, err := os.MkdirTemp(parent, ".peek-convert-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(stage)
	dst, err := badger.Open(storageOptions(stage, false, compact))
	if err != nil {
		return result, err
	}
	copyErr := copyDatabase(src, dst, compact)
	closeErr := dst.Close()
	if copyErr != nil {
		return result, copyErr
	}
	if closeErr != nil {
		return result, closeErr
	}

	// Ensure persisted keys and logical entries (not just a record count)
	// match. Open independently after close; all non-log values are exact.
	dst, err = openConversionVerification(stage, compact)
	if err != nil {
		return result, fmt.Errorf("reopen converted database: %w", err)
	}
	want, err := databaseDigest(src, nil)
	if err != nil {
		dst.Close()
		return result, err
	}
	got, err := databaseDigest(dst, &compact)
	closeErr = dst.Close()
	if err != nil {
		return result, err
	}
	if closeErr != nil {
		return result, closeErr
	}
	if got != want {
		return result, fmt.Errorf("converted database verification failed: source %+v destination %+v", want, got)
	}
	if _, err := os.Lstat(output); err == nil || !os.IsNotExist(err) {
		return result, fmt.Errorf("destination appeared during conversion: %s", output)
	}
	if err := os.Rename(stage, output); err != nil {
		return result, fmt.Errorf("publish verified destination: %w", err)
	}
	return got, nil
}

func copyDatabase(src, dst *badger.DB, compact bool) error {
	batch := dst.NewWriteBatch()
	// Bound pending transaction buffers during a potentially large conversion.
	batch.SetMaxPendingTxns(2)
	defer batch.Cancel()
	err := src.View(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			item := it.Item()
			key := item.KeyCopy(nil)
			value, err := item.ValueCopy(nil)
			if err != nil {
				return err
			}
			if bytes.HasPrefix(key, []byte(logPrefix)) {
				entry, err := decodeStored(value)
				if err != nil {
					return fmt.Errorf("decode source log %q: %w", key, err)
				}
				value, err = serializeEntry(entry, compact)
				if err != nil {
					return fmt.Errorf("encode destination log %q: %w", key, err)
				}
			}
			if err := batch.SetEntry(&badger.Entry{Key: key, Value: value, UserMeta: item.UserMeta(), ExpiresAt: item.ExpiresAt()}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	return dst.Sync()
}

func writeDigestBytes(h hash.Hash, b []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(b)))
	h.Write(length[:])
	h.Write(b)
}

func databaseDigest(db *badger.DB, expectedCompact *bool) (result ConversionResult, err error) {
	sum := sha256.New()
	err = db.View(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			item := it.Item()
			key := item.Key()
			err := item.Value(func(value []byte) error {
				if bytes.HasPrefix(key, []byte(logPrefix)) {
					if expectedCompact != nil && bytes.HasPrefix(value, storedMagic) != *expectedCompact {
						return fmt.Errorf("wrong converted record format for %q", key)
					}
					entry, err := decodeStored(value)
					if err != nil {
						return err
					}
					value, err = entry.ToJSON()
					if err != nil {
						return err
					}
					result.Logs++
				} else {
					result.Metadata++
				}
				writeDigestBytes(sum, key)
				writeDigestBytes(sum, value)
				var meta [9]byte
				meta[0] = item.UserMeta()
				binary.BigEndian.PutUint64(meta[1:], item.ExpiresAt())
				sum.Write(meta[:])
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	result.Digest = fmt.Sprintf("%x", sum.Sum(nil))
	return result, err
}
