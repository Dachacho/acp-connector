package httpapi

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultWorktreeRootKeepsAnExistingLegacyRoot(t *testing.T) {
	cache := t.TempDir()
	current := filepath.Join(cache, "ramen", "worktrees")
	legacy := filepath.Join(cache, "acp-connector", "worktrees")

	if got := defaultWorktreeRoot(cache); got != current {
		t.Fatalf("fresh install: %q, want %q", got, current)
	}
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := defaultWorktreeRoot(cache); got != legacy {
		t.Fatalf("legacy only: %q, want %q (existing worktree threads must stay managed)", got, legacy)
	}
	if err := os.MkdirAll(current, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := defaultWorktreeRoot(cache); got != current {
		t.Fatalf("both exist: %q, want %q", got, current)
	}
}
