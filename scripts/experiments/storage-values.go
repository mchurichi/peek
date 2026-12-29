//go:build ignore

// Read-only live value accounting after a graceful Peek shutdown.
package main

import (
	"encoding/json"
	"github.com/dgraph-io/badger/v4"
	"log"
	"os"
	"strings"
)

func main() {
	opts := badger.DefaultOptions(os.Args[1]).WithLogger(nil).WithReadOnly(true)
	db, err := badger.Open(opts.WithExternalMagic(1))
	if err != nil && strings.Contains(err.Error(), "expected: 1, version present in manifest: 0") {
		db, err = badger.Open(opts)
	}
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	n, values, keys := 0, 0, 0
	err = db.View(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek([]byte("log:")); it.ValidForPrefix([]byte("log:")); it.Next() {
			item := it.Item()
			n++
			keys += len(item.Key())
			if err := item.Value(func(v []byte) error { values += len(v); return nil }); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}
	json.NewEncoder(os.Stdout).Encode(map[string]int{"records": n, "live_value_bytes": values, "live_key_bytes": keys})
}
