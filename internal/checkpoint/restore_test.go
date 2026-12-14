package checkpoint

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRestoreResume(t *testing.T) {
	repo := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, args := range [][]string{{"init", "-b", "main"}, {"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
	}
	w := Workspace{Root: repo, Dir: t.TempDir()}
	state, _, err := w.state(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	blob := func(value string) File {
		f := File{fmt.Sprintf("%x", sha256.Sum256([]byte(value))), 0755}
		if err := os.WriteFile(filepath.Join(w.Dir, f.Hash), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	before, after := blob("before"), blob("after")
	files := []Change{{"a", before, after}, {"b", before, after}}
	write := func(path, value string) {
		if err := os.WriteFile(filepath.Join(repo, path), []byte(value), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write("a", "after")
	write("b", "after")
	// Simulate an editor saving between preflight and file replacement.
	err = w.Restore(t.Context(), state, files, false, false, func() error { write("b", "external"); return nil })
	if err == nil {
		t.Fatal("restore ignored an intervening edit")
	}
	assertFile := func(path, value string) {
		data, err := os.ReadFile(filepath.Join(repo, path))
		if err != nil || string(data) != value {
			t.Fatalf("%s = %q, %v", path, data, err)
		}
	}
	assertFile("a", "before")
	assertFile("b", "external")
	write("b", "after")
	if err = w.Restore(t.Context(), state, files, false, true, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	assertFile("b", "before")
	failure := errors.New("journal failed")
	if err = w.Restore(context.Background(), state, files, true, false, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	assertFile("a", "before")
	assertFile("b", "before")
}
