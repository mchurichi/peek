//go:build !windows

package storage

import "github.com/dgraph-io/badger/v4"

func openConversionSource(path, _ string) (*badger.DB, func(), error) {
	db, _, err := openStorageDatabase(path, true)
	if err != nil {
		return nil, nil, err
	}
	return db, func() { _ = db.Close() }, nil
}

func openConversionVerification(path string, compact bool) (*badger.DB, error) {
	return badger.Open(storageOptions(path, true, compact))
}
