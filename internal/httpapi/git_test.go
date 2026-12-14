package httpapi

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// newTestGitRepo creates an initialized repository with one commit and returns
// its path. It keeps tests hermetic by ignoring the developer's global and
// system git config.
func newTestGitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo := t.TempDir()
	gitInDir(t, repo, "init", "-b", "main")
	gitInDir(t, repo, "config", "user.email", "test@example.com")
	gitInDir(t, repo, "config", "user.name", "Test")
	gitInDir(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	gitInDir(t, repo, "add", "README.md")
	gitInDir(t, repo, "commit", "-m", "initial")
	return repo
}

// gitInDir runs git with dir as the working directory and fails the test on
// error.
func gitInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestGitCurrentBranch(t *testing.T) {
	repo := newTestGitRepo(t)
	if got := gitCurrentBranch(context.Background(), repo); got != "main" {
		t.Fatalf("gitCurrentBranch(initial) = %q, want main", got)
	}
	gitInDir(t, repo, "checkout", "-b", "feature/topbar")
	if got := gitCurrentBranch(context.Background(), repo); got != "feature/topbar" {
		t.Fatalf("gitCurrentBranch(feature) = %q, want feature/topbar", got)
	}
	// Detached HEAD must be hidden rather than rendered as "HEAD".
	sha := gitInDir(t, repo, "rev-parse", "HEAD")
	gitInDir(t, repo, "checkout", "--detach", sha)
	if got := gitCurrentBranch(context.Background(), repo); got != "" {
		t.Fatalf("gitCurrentBranch(detached) = %q, want empty", got)
	}
	if got := gitCurrentBranch(context.Background(), t.TempDir()); got != "" {
		t.Fatalf("gitCurrentBranch(non-git) = %q, want empty", got)
	}
}

func TestGitWorktreeAddRejectsUnsafeBranches(t *testing.T) {
	repo := newTestGitRepo(t)
	parent := t.TempDir()
	branches := []string{"-f", "--orphan", "bad..name", "a b"}
	for i, branch := range branches {
		dest := filepath.Join(parent, fmt.Sprintf("wt-%d", i))
		if err := gitWorktreeAdd(context.Background(), repo, branch, dest); err == nil {
			t.Errorf("gitWorktreeAdd(branch=%q) = nil, want validation error", branch)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Errorf("gitWorktreeAdd(branch=%q) created destination %s", branch, dest)
		}
	}
}

func TestGitWorktreeAddCreatesAndReusesBranches(t *testing.T) {
	repo := newTestGitRepo(t)

	t.Run("new branch", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "wt-feature")
		if err := gitWorktreeAdd(context.Background(), repo, "feature/demo", dest); err != nil {
			t.Fatalf("gitWorktreeAdd: %v", err)
		}
		if got := gitInDir(t, dest, "rev-parse", "--abbrev-ref", "HEAD"); got != "feature/demo" {
			t.Errorf("worktree HEAD = %q, want feature/demo", got)
		}
	})

	t.Run("existing branch fallback", func(t *testing.T) {
		gitInDir(t, repo, "branch", "existing")
		dest := filepath.Join(t.TempDir(), "wt-existing")
		if err := gitWorktreeAdd(context.Background(), repo, "existing", dest); err != nil {
			t.Fatalf("gitWorktreeAdd(existing branch): %v", err)
		}
		if got := gitInDir(t, dest, "rev-parse", "--abbrev-ref", "HEAD"); got != "existing" {
			t.Errorf("worktree HEAD = %q, want existing", got)
		}
	})
}

func TestWorktreeSourceRepo(t *testing.T) {
	repo := newTestGitRepo(t)
	dest := filepath.Join(t.TempDir(), "wt-source")
	if err := gitWorktreeAdd(context.Background(), repo, "feature/source", dest); err != nil {
		t.Fatalf("gitWorktreeAdd: %v", err)
	}

	for _, tt := range []struct {
		name string
		dir  string
	}{
		{name: "linked worktree", dir: dest},
		{name: "main checkout", dir: repo},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := worktreeSourceRepo(tt.dir)
			if err != nil {
				t.Fatalf("worktreeSourceRepo(%q): %v", tt.dir, err)
			}
			want, err := filepath.EvalSymlinks(repo)
			if err != nil {
				t.Fatalf("EvalSymlinks(%q): %v", repo, err)
			}
			resolved, err := filepath.EvalSymlinks(got)
			if err != nil {
				t.Fatalf("EvalSymlinks(%q): %v", got, err)
			}
			if resolved != want {
				t.Errorf("worktreeSourceRepo(%q) = %q, want %q", tt.dir, got, repo)
			}
		})
	}
}

func TestGitChangesCleanRepo(t *testing.T) {
	repo := newTestGitRepo(t)
	status, diff, truncated, err := gitChanges(context.Background(), repo)
	if err != nil {
		t.Fatalf("gitChanges: %v", err)
	}
	if status != "" || diff != "" {
		t.Errorf("clean repo status=%q diff=%q, want both empty", status, diff)
	}
	if truncated {
		t.Errorf("truncated = true for clean repo, want false")
	}
}

func TestGitChangesTruncatesLargeDiff(t *testing.T) {
	repo := newTestGitRepo(t)
	path := filepath.Join(repo, "big.txt")

	// Two versions of the same multi-megabyte file guarantee a diff well over
	// the 1 MiB budget.
	content := func(ch byte) string {
		line := strings.Repeat(string(ch), 512)
		var builder strings.Builder
		for i := 0; i < 4000; i++ {
			builder.WriteString(line)
			builder.WriteByte('\n')
		}
		return builder.String()
	}
	if err := os.WriteFile(path, []byte(content('a')), 0o644); err != nil {
		t.Fatalf("write big.txt: %v", err)
	}
	gitInDir(t, repo, "add", "big.txt")
	if err := os.WriteFile(path, []byte(content('b')), 0o644); err != nil {
		t.Fatalf("rewrite big.txt: %v", err)
	}

	status, diff, truncated, err := gitChanges(context.Background(), repo)
	if err != nil {
		t.Fatalf("gitChanges: %v", err)
	}
	if !truncated {
		t.Fatalf("truncated = false, want true for oversized diff")
	}
	if len(diff) > maxGitDiffBytes+len(gitTruncationMarker) {
		t.Errorf("diff length = %d, want <= %d", len(diff), maxGitDiffBytes+len(gitTruncationMarker))
	}
	if !strings.HasSuffix(diff, gitTruncationMarker) {
		t.Errorf("diff is missing truncation marker")
	}
	if !strings.Contains(status, "big.txt") {
		t.Errorf("status %q does not mention big.txt", status)
	}
}

func TestBoundedBufferTruncatesAndDrains(t *testing.T) {
	buffer := &boundedBuffer{max: 4}
	written, err := buffer.Write([]byte("abcdef"))
	if err != nil || written != 6 {
		t.Fatalf("Write = (%d, %v), want (6, nil)", written, err)
	}
	if got := buffer.String(); got != "abcd" {
		t.Errorf("buffer = %q, want %q", got, "abcd")
	}
	if !buffer.truncated {
		t.Errorf("truncated = false, want true")
	}

	_, _ = buffer.Write([]byte("more"))
	if got := buffer.String(); got != "abcd" {
		t.Errorf("buffer after extra write = %q, want %q", got, "abcd")
	}
}

func TestGitDiffFiles(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := context.Background()
	files, cut, err := gitDiffFiles(ctx, repo, true)
	if err != nil || cut || len(files) != 0 {
		t.Fatalf("clean: %+v %v %v", files, cut, err)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	gitInDir(t, repo, "mv", "README.md", "a new.md")
	write("binary", "a\x00b")
	write("text", "one\n")
	gitInDir(t, repo, "add", ".")
	write("text", "one\ntwo\n")
	write("other", "untracked")
	files, cut, err = gitDiffFiles(ctx, repo, true)
	if err != nil || cut || len(files) != 4 {
		t.Fatalf("changes: %+v %v %v", files, cut, err)
	}
	stats, clipped, err := gitTrackedChanges(ctx, repo, false)
	if err != nil || clipped || len(stats) != 3 || stats[2].Added != 2 || stats[2].Patch != "" {
		t.Fatalf("summary: %+v %v %v", stats, clipped, err)
	}
	if files[0].Previous != "README.md" || files[0].Path != "a new.md" || !strings.Contains(files[0].Patch, "rename to") || !files[1].Binary || files[2].Added != 2 || !strings.Contains(files[2].Patch, "+two") || !files[3].Untracked {
		t.Fatalf("files: %+v", files)
	}
}

func TestGitDiffFilesBeforeFirstCommit(t *testing.T) {
	repo := newTestGitRepo(t)
	gitInDir(t, repo, "checkout", "--orphan", "empty")
	files, cut, err := gitDiffFiles(context.Background(), repo, true)
	if err != nil || cut || len(files) != 1 || files[0].Added != 1 || files[0].Patch == "" {
		t.Fatalf("initial diff: %+v %v %v", files, cut, err)
	}
}

func TestDiffFileLimit(t *testing.T) {
	stats := strings.Repeat("1\t0\tfile\x00", maxDiffFiles+20)
	files := parseDiffFiles(stats + "\x00diff --git a/file b/file\n+line")
	if len(files) != maxDiffFiles+1 || files[0].Patch == "" {
		t.Fatalf("expected files plus one overflow record, got %d", len(files))
	}
}

func TestGitDiffUntrackedFromSubdirectory(t *testing.T) {
	repo := newTestGitRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		".git/info/exclude": "ignored\n",
		"ignored":           "not shown",
		"binary":            "a\x00b",
		"empty":             "",
		"sub/new file":      "one\r\n\ntwo",
		"outside":           "line\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("outside", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	for _, patches := range []bool{false, true} {
		files, cut, err := gitDiffFiles(t.Context(), sub, patches)
		if err != nil || cut || len(files) != 5 {
			t.Fatalf("patches=%t: %+v %v %v", patches, files, cut, err)
		}
		for _, file := range files {
			want := map[string]int{"outside": 1, "sub/new file": 3}[file.Path]
			if !file.Untracked || file.Binary != (file.Path == "binary") || file.Added != want || file.Deleted != 0 || (file.Patch != "") != (patches && want > 0) {
				t.Errorf("patches=%t: %+v", patches, file)
			}
			if patches && want == 3 && file.Patch != "@@ -0,0 +1,3 @@\n+one\r\n+\n+two" {
				t.Errorf("unexpected patch %q", file.Patch)
			}
		}
	}
}

func TestGitDiffUntrackedLimit(t *testing.T) {
	repo := newTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "large"), []byte(strings.Repeat("x", maxGitDiffBytes+1)), 0644); err != nil {
		t.Fatal(err)
	}
	files, cut, err := gitDiffFiles(t.Context(), repo, true)
	if err != nil || !cut || len(files) != 1 || files[0].Path != "large" || files[0].Patch != "" {
		t.Fatalf("large file: %d files, cut=%v, err=%v", len(files), cut, err)
	}
}
