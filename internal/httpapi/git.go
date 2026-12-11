package httpapi

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// gitChanges returns `git status --short` and `git diff` for cwd.
func gitChanges(ctx context.Context, cwd string) (status, diff string, err error) {
	status, err = runGit(ctx, cwd, "status", "--short", "--untracked-files=all")
	if err != nil {
		return "", "", err
	}
	diff, err = runGit(ctx, cwd, "diff", "--no-color", "--no-ext-diff")
	if err != nil {
		return "", "", err
	}
	return status, diff, nil
}

// gitWorktreeAdd creates a worktree for branch at dest inside repo. When the
// branch already exists it is checked out instead of re-created.
func gitWorktreeAdd(ctx context.Context, repo, branch, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("worktree: create parent dir: %w", err)
	}

	_, err := runGit(ctx, repo, "worktree", "add", "-b", branch, dest)
	if err == nil {
		return nil
	}
	if !strings.Contains(strings.ToLower(err.Error()), "already exists") {
		return err
	}
	if _, retryErr := runGit(ctx, repo, "worktree", "add", dest, branch); retryErr != nil {
		return retryErr
	}
	return nil
}

func runGit(ctx context.Context, cwd string, args ...string) (string, error) {
	full := append([]string{"-C", cwd}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	out, err := cmd.CombinedOutput()
	text := strings.TrimRight(string(out), "\n")
	if err != nil {
		message := strings.TrimSpace(text)
		if message == "" {
			message = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), message)
	}
	return text, nil
}

// sanitizeBranch makes a branch name safe to use as one path component.
func sanitizeBranch(branch string) string {
	replacer := strings.NewReplacer("/", "-", "\\", "-", " ", "-", ":", "-", "..", ".")
	branch = replacer.Replace(strings.TrimSpace(branch))
	branch = strings.Trim(branch, "-.")
	if branch == "" {
		return "worktree"
	}
	return branch
}
