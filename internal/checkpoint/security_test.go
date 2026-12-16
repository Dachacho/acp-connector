package checkpoint

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func initRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "README"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "base"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	return repo
}

// F10: repository config is agent-writable; checkpoint capture must not run
// a program named by core.fsmonitor.
func TestCaptureIgnoresRepoFsmonitor(t *testing.T) {
	repo := initRepo(t)
	marker := filepath.Join(t.TempDir(), "fsmonitor-ran")
	script := filepath.Join(t.TempDir(), "fsmonitor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ran >> '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "config", "core.fsmonitor", script).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked"), []byte("u\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := Open(t.Context(), repo, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := w.Capture(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := snap.Files["untracked"]; !ok {
		t.Fatalf("capture missed untracked file: %+v", snap.Files)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("core.fsmonitor program executed during checkpoint capture")
	}
}

// F12: a directory swapped for a symlink into .git between verification and
// apply must abort the restore instead of writing into .git/hooks.
func TestRestoreRejectsDirectorySwappedToGit(t *testing.T) {
	repo := initRepo(t)
	payload := "#!/bin/sh\necho hook-ran\n"
	if err := os.MkdirAll(filepath.Join(repo, "sub", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "hooks", "pre-commit"), []byte(payload), 0o755); err != nil {
		t.Fatal(err)
	}
	w := Workspace{Root: repo, Dir: filepath.Join(t.TempDir(), "store")}
	before, err := w.Capture(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "sub", "hooks", "pre-commit")); err != nil {
		t.Fatal(err)
	}
	after, err := w.Capture(t.Context(), before.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := Changes(before, after)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Path != "sub/hooks/pre-commit" {
		t.Fatalf("unexpected changes: %+v", changes)
	}
	hook := filepath.Join(repo, ".git", "hooks", "pre-commit")
	if _, err := os.Lstat(hook); err == nil {
		t.Fatal("precondition: hook already exists")
	}
	err = w.Restore(t.Context(), before.State, changes, false, false, func() error {
		if err := os.RemoveAll(filepath.Join(repo, "sub")); err != nil {
			return err
		}
		return os.Symlink(".git", filepath.Join(repo, "sub"))
	})
	if err == nil {
		t.Fatal("restore followed a directory swapped to a .git symlink")
	}
	if _, err := os.Lstat(hook); err == nil {
		t.Fatal(".git/hooks/pre-commit was created by restore")
	}
	entries, err := os.ReadDir(filepath.Join(repo, ".git", "hooks"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".sample" {
			t.Fatalf("restore left %s in .git/hooks", e.Name())
		}
	}
}

// A normal restore that must recreate missing parent directories still works.
func TestRestoreRecreatesNestedDirectories(t *testing.T) {
	repo := initRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "a", "b", "c.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := Workspace{Root: repo, Dir: filepath.Join(t.TempDir(), "store")}
	before, err := w.Capture(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(repo, "a")); err != nil {
		t.Fatal(err)
	}
	after, err := w.Capture(t.Context(), before.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := Changes(before, after)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Restore(t.Context(), before.State, changes, false, false, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "a", "b", "c.txt")); err != nil || string(data) != "keep\n" {
		t.Fatalf("restored = %q, %v", data, err)
	}
	// Undo removes it again through the same handle-anchored path.
	if err := w.Restore(t.Context(), before.State, changes, true, false, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(repo, "a", "b", "c.txt")); !os.IsNotExist(err) {
		t.Fatalf("undo left file: %v", err)
	}
}
