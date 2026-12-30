package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestDefaultStorageAndExplicitLegacyPathAreIsolated(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, ".peek")
	legacy := filepath.Join(root, "db")
	if err := os.MkdirAll(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(legacy, "MANIFEST")
	const data = "foreign store sentinel; never modify"
	if err := os.WriteFile(sentinel, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}

	absent := filepath.Join(root, "missing.toml")
	if err := runDbStats([]string{"--config", absent}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(root, "segments")); err != nil || !info.IsDir() {
		t.Fatalf("default segment directory was not created: %v", err)
	}
	if err := runDbStats([]string{"--config", absent, "--db-path", legacy}); err == nil {
		t.Fatal("explicit existing foreign directory was opened")
	}
	cfg := filepath.Join(root, "config.toml")
	if err := os.WriteFile(cfg, []byte("[storage]\ndb_path = "+strconv.Quote(legacy)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runDbStats([]string{"--config", cfg}); err == nil {
		t.Fatal("explicit legacy config directory was opened")
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != data {
		t.Fatalf("foreign data changed: %q %v", got, err)
	}
	entries, err := os.ReadDir(legacy)
	if err != nil || len(entries) != 1 || entries[0].Name() != "MANIFEST" {
		t.Fatalf("foreign directory changed: %v %v", entries, err)
	}
}

func TestInstallerPurgeKeepsLegacyAndCustomData(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("installer supports Linux only")
	}
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock unavailable")
	}
	if _, err := exec.LookPath("cmp"); err != nil {
		t.Skip("cmp unavailable")
	}
	home := t.TempDir()
	root := filepath.Join(home, ".peek")
	bin := filepath.Join(home, "bin")
	t.Setenv("HOME", home)
	makeFile := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	keep := []string{filepath.Join(root, "db", "MANIFEST"), filepath.Join(root, "custom", "data"), filepath.Join(root, "unrelated")}
	ready := filepath.Join(root, "segments", "gen-00000000000000000001", "READY")
	lock := filepath.Join(root, "segments", "SEGMENTS_LOCK")
	remove := []string{lock, ready, filepath.Join(root, "segments", "gen-00000000000000000001", "seg-00000000000000000001.dat"), filepath.Join(root, "config.toml"), filepath.Join(bin, "peek")}
	for _, p := range append(append([]string{}, keep...), remove...) {
		makeFile(p)
	}
	if err := os.WriteFile(ready, []byte("PEEK-SEGMENTS-V2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "../../scripts/get-peek.sh", "uninstall", "--install-dir", bin, "--purge", "--force")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("purge: %v\n%s", err, out)
	}
	for _, p := range keep {
		if got, err := os.ReadFile(p); err != nil || string(got) != "fixture" {
			t.Fatalf("preserved data changed at %s: %q %v", p, got, err)
		}
	}
	for _, p := range remove {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("purged path still exists or inaccessible: %s %v", p, err)
		}
	}
	foreign := filepath.Join(root, "segments", "MANIFEST")
	makeFile(foreign)
	cmd = exec.Command("sh", "../../scripts/get-peek.sh", "uninstall", "--install-dir", bin, "--purge", "--force")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("foreign purge: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(foreign); err != nil || string(got) != "fixture" {
		t.Fatalf("foreign default data changed: %q %v", got, err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	makeFile(ready)
	makeFile(lock)
	for _, marker := range []string{"PEEK-SEGMENTS-V1\n", "PEEK-SEGMENTS-V2", "unknown\n"} {
		if err := os.WriteFile(ready, []byte(marker), 0600); err != nil {
			t.Fatal(err)
		}
		cmd = exec.Command("sh", "../../scripts/get-peek.sh", "uninstall", "--install-dir", bin, "--purge", "--force")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("foreign marker purge: %v\n%s", err, out)
		}
		if got, err := os.ReadFile(ready); err != nil || string(got) != marker {
			t.Fatalf("foreign marker changed: %q %v", got, err)
		}
	}
	if err := os.WriteFile(ready, []byte("PEEK-SEGMENTS-V2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A valid older READY must not authorise purging an ambiguous new
	// nonempty directory whose current marker is absent.
	ambiguous := filepath.Join(root, "segments", "gen-00000000000000000002", "seg-00000000000000000001.dat")
	makeFile(ambiguous)
	cmd = exec.Command("sh", "../../scripts/get-peek.sh", "uninstall", "--install-dir", bin, "--purge", "--force")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ambiguous purge: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(ambiguous); err != nil || string(got) != "fixture" {
		t.Fatalf("ambiguous generation altered: %q %v", got, err)
	}
	if err := os.RemoveAll(filepath.Dir(ambiguous)); err != nil {
		t.Fatal(err)
	}
	makeFile(filepath.Join(root, "config.toml"))
	// Hold exactly the same Linux lock in a child while attempting explicit purge.
	holder := exec.Command("flock", "-n", "-x", lock, "sh", "-c", "printf 'locked\\n'; cat >/dev/null")
	holdIn, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	holdOut, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holdIn.Close(); _ = holder.Wait() }()
	if line, err := bufio.NewReader(holdOut).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("lock fixture failed: %q %v", line, err)
	}
	cmd = exec.Command("sh", "../../scripts/get-peek.sh", "uninstall", "--install-dir", bin, "--purge", "--force")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("active store purge should fail: %s", out)
	}
	if got, err := os.ReadFile(ready); err != nil || string(got) != "PEEK-SEGMENTS-V2\n" {
		t.Fatalf("active storage changed: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "config.toml")); err != nil {
		t.Fatalf("active store failure removed config: %v", err)
	}
}

// Simulate a collector starting immediately after the atomic rename, while
// purge still holds the original store lock and has yet to delete its data.
func TestInstallerPurgeLeavesReplacementStoreUntouched(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("installer supports Linux only")
	}
	realRM, err := exec.LookPath("rm")
	if err != nil {
		t.Skip("rm unavailable")
	}
	for _, name := range []string{"flock", "cmp", "mountpoint", "stat", "mktemp"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s unavailable", name)
		}
	}
	home := t.TempDir()
	root := filepath.Join(home, ".peek")
	store := filepath.Join(root, "segments")
	bin := filepath.Join(home, "bin")
	gen := filepath.Join(store, "gen-00000000000000000001")
	if err := os.MkdirAll(gen, 0700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{
		filepath.Join(store, "SEGMENTS_LOCK"):              "",
		filepath.Join(gen, "READY"):                        "PEEK-SEGMENTS-V2\n",
		filepath.Join(gen, "seg-00000000000000000001.dat"): "old data",
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Intercept only the moved-store deletion. This also rejects any
	// regression to rm -rf at the original pathname.
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	shim := `#!/bin/sh
set -eu
for path in "$@"; do
  case "$path" in
    "$HOME"/.peek/segments) exit 91 ;;
    "$HOME"/.peek/.segments-purge.*)
      test ! -e "$HOME/.peek/segments"
      test -f "$path/store/gen-00000000000000000001/READY"
      mkdir -p "$HOME/.peek/segments/gen-00000000000000000001"
      touch "$HOME/.peek/segments/SEGMENTS_LOCK"
      printf 'PEEK-SEGMENTS-V2\n' > "$HOME/.peek/segments/gen-00000000000000000001/READY"
      printf 'replacement data' > "$HOME/.peek/segments/gen-00000000000000000001/seg-00000000000000000001.dat"
      ;;
  esac
done
exec "$REAL_RM" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "rm"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("REAL_RM", realRM)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd := exec.Command("sh", "../../scripts/get-peek.sh", "uninstall", "--install-dir", bin, "--purge", "--force")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("purge failed: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(gen, "seg-00000000000000000001.dat")); err != nil || string(got) != "replacement data" {
		t.Fatalf("replacement store changed: %q %v", got, err)
	}
	if stages, err := filepath.Glob(filepath.Join(root, ".segments-purge.*")); err != nil || len(stages) != 0 {
		t.Fatalf("old staged store not deleted: %v %v", stages, err)
	}
}

// The second purge can have opened the old inode before the first purge
// moves it aside. Acquiring that inode's lock does not authorise deleting
// the replacement store at the original pathname.
func TestInstallerPurgeRejectsStaleLockDescriptor(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("installer supports Linux only")
	}
	realFlock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("flock unavailable")
	}
	home := t.TempDir()
	root := filepath.Join(home, ".peek")
	store := filepath.Join(root, "segments")
	gen := filepath.Join(store, "gen-00000000000000000001")
	bin := filepath.Join(home, "bin")
	for _, dir := range []string{gen, bin} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, data := range map[string]string{
		filepath.Join(store, "SEGMENTS_LOCK"): "",
		filepath.Join(gen, "READY"):           "PEEK-SEGMENTS-V2\n",
		filepath.Join(root, "config.toml"):    "config data",
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	shim := `#!/bin/sh
set -eu
mv "$HOME/.peek/segments" "$HOME/.peek/old-store"
mkdir -p "$HOME/.peek/segments/gen-00000000000000000001"
touch "$HOME/.peek/segments/SEGMENTS_LOCK"
printf 'PEEK-SEGMENTS-V2\n' > "$HOME/.peek/segments/gen-00000000000000000001/READY"
printf 'replacement data' > "$HOME/.peek/segments/gen-00000000000000000001/seg-00000000000000000001.dat"
exec "$REAL_FLOCK" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "flock"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("REAL_FLOCK", realFlock)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd := exec.Command("sh", "../../scripts/get-peek.sh", "uninstall", "--install-dir", bin, "--purge", "--force")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "changed while locking") {
		t.Fatalf("stale lock purge did not reject new store: %v\n%s", err, out)
	}
	for path, want := range map[string]string{
		filepath.Join(gen, "seg-00000000000000000001.dat"): "replacement data",
		filepath.Join(root, "config.toml"):                 "config data",
	} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("stale lock purge changed %s: %q %v", path, got, err)
		}
	}
}
