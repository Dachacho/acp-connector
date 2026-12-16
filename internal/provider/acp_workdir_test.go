package provider

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestEnsurePrivateWorkDirCreatesAndRestrictsDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache", "acp-connector", "acp")
	if err := ensurePrivateWorkDir(dir); err != nil {
		t.Fatalf("ensurePrivateWorkDir: %v", err)
	}
	assertMode(t, dir, 0o700)

	// A second call on an existing private dir is a no-op success.
	if err := ensurePrivateWorkDir(dir); err != nil {
		t.Fatalf("ensurePrivateWorkDir (existing): %v", err)
	}
	assertMode(t, dir, 0o700)
}

func TestEnsurePrivateWorkDirTightensLooseExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "loose")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateWorkDir(dir); err != nil {
		t.Fatalf("ensurePrivateWorkDir: %v", err)
	}
	assertMode(t, dir, 0o700)
}

func TestEnsurePrivateWorkDirRefusesSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "victim")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "acp-connector-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := ensurePrivateWorkDir(link); err == nil {
		t.Fatal("ensurePrivateWorkDir accepted a symlink")
	}
	// The symlink target must not have been chmod-ed through the link.
	assertMode(t, target, 0o755)
}

func TestEnsurePrivateWorkDirRefusesRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateWorkDir(path); err == nil {
		t.Fatal("ensurePrivateWorkDir accepted a regular file")
	}
}

func TestDefaultACPWorkDirTempFallbackIsPerUser(t *testing.T) {
	// With no HOME, both the home and the user-cache lookups fail, so the
	// default must land in the temp dir under a per-user name.
	tmp := t.TempDir()
	t.Setenv("HOME", "")
	t.Setenv("TMPDIR", tmp)

	got := defaultACPWorkDir()
	want := filepath.Join(tmp, fmt.Sprintf("acp-connector-%d", os.Getuid()))
	if got != want {
		t.Fatalf("defaultACPWorkDir = %q, want %q", got, want)
	}
	if strings.Contains(got, filepath.Join("acp-connector", "acp")) {
		t.Fatalf("defaultACPWorkDir = %q uses the shared predictable path", got)
	}
	if err := ensurePrivateWorkDir(got); err != nil {
		t.Fatalf("ensurePrivateWorkDir(%q): %v", got, err)
	}
	assertMode(t, got, 0o700)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o, want %o", path, got, want)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		t.Fatalf("%s owned by uid %d", path, st.Uid)
	}
}
