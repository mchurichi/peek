package storage

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/dgraph-io/badger/v4"
)

const followPrefix = "follow:v1:"

var ErrStaleCheckpoint = errors.New("source checkpoint has changed")

// SourceCheckpoint returns a private copy of the follower's versioned state.
// A nil slice denotes a source that has never been opened (or was reset).
func (s *BadgerStorage) SourceCheckpoint(path string) ([]byte, error) {
	var state []byte
	err := s.db.View(func(tx *badger.Txn) error {
		var err error
		state, err = readCheckpoint(tx, path)
		return err
	})
	return state, err
}

func readCheckpoint(tx *badger.Txn, path string) ([]byte, error) {
	item, err := tx.Get([]byte(followPrefix + path))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return item.ValueCopy(nil)
}

// CommitSource compares the entire previous snapshot, including generation IDs,
// before committing contiguous records and their progress in one synced update.
// Metadata-only transitions (rotation, initial EOF, explicit skips) are valid.
func (s *BadgerStorage) CommitSource(path string, previous, next []byte, entries []*LogEntry) error {
	if len(next) == 0 {
		return errors.New("empty source checkpoint")
	}
	// Reserve the entire encoded batch plus its opaque checkpoint before
	// opening the transaction. Refusal never advances the durable cursor.
	encoded := make([]encodedEntry, len(entries))
	n := int64(len(followPrefix) + len(path) + len(next) + 64)
	for i, entry := range entries {
		e, err := encodeEntry(entry)
		if err != nil {
			return err
		}
		encoded[i] = e
		n += e.bytes()
	}
	if err := s.reserveWrite(n); err != nil {
		return err
	}
	err := s.db.Update(func(tx *badger.Txn) error {
		state, err := readCheckpoint(tx, path)
		if err != nil {
			return err
		}
		if !bytes.Equal(state, previous) {
			return ErrStaleCheckpoint
		}
		for _, entry := range encoded {
			if err := tx.Set(entry.key, entry.value); err != nil {
				return err
			}
		}
		return tx.Set([]byte(followPrefix+path), next)
	})
	s.finishWrite(n, err == nil)
	if err != nil {
		return fmt.Errorf("commit source: %w", err)
	}
	return nil
}

func (s *BadgerStorage) ResetSource(path string) error {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	if err := s.sampleDisk(time.Now(), false); err != nil {
		return err
	}
	budget := s.retention.deleteBudget
	if err := s.reserveMaintenance(budget); err != nil {
		return err
	}
	defer s.finishMaintenance(budget, true)
	return s.db.Update(func(tx *badger.Txn) error {
		key := []byte(followPrefix + path)
		if _, err := tx.Get(key); err != nil {
			return fmt.Errorf("find checkpoint for %q: %w", path, err)
		}
		return tx.Delete(key)
	})
}
