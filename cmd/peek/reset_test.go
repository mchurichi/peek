package main

import (
	"github.com/mchurichi/peek/pkg/storage"
	"path/filepath"
	"testing"
)

func TestResetSourceRequiresConfirmation(t *testing.T) {
	cfg := storage.Config{DBPath: t.TempDir()}
	db, err := storage.NewBadgerStorage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app.log")
	if err = db.CommitSource(path, nil, []byte("checkpoint"), nil); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	args := []string{"reset-source", "--db-path", cfg.DBPath, "--path", path}
	if runDbCommand(args) == nil {
		t.Fatal("missing confirmation")
	}
	if err = runDbCommand(append(args, "--force")); err != nil {
		t.Fatal(err)
	}
	db, err = storage.NewBadgerStorage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if b, err := db.SourceCheckpoint(path); err != nil || b != nil {
		t.Fatal("reset did not clear checkpoint")
	}
}
