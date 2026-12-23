package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFollowConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(`[follow]
paths=["*.log", "nested/file"]
from_start=true
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Follow.Paths) != 2 || cfg.Follow.Paths[0] != filepath.Join(dir, "*.log") || !cfg.Follow.FromStart {
		t.Fatal(cfg.Follow)
	}
}
