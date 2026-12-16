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

	t.Run("existing unused branch", func(t *testing.T) {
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

func TestGitWorktreeAddCopiesIgnoredEnvFiles(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := t.Context()
	write := func(name, content string, perm os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), perm); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	write(".gitignore", ".env\n.env.local\n.env.link\n", 0o644)
	write(".env.example", "EXAMPLE=1\n", 0o644)
	gitInDir(t, repo, "add", "-f", ".gitignore", ".env.example")
	gitInDir(t, repo, "commit", "-m", "track example env")

	write(".env", "SECRET=top\n", 0o600)
	write(".env.local", "SECRET=local\n", 0o600)
	write(".env.untracked", "SECRET=untracked\n", 0o600)
	if err := os.Symlink(".env", filepath.Join(repo, ".env.link")); err != nil {
		t.Fatalf("symlink .env.link: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "wt-env")
	if err := gitWorktreeAdd(ctx, repo, "feature/env", dest); err != nil {
		t.Fatalf("gitWorktreeAdd: %v", err)
	}

	for _, name := range []string{".env", ".env.local"} {
		data, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil {
			t.Fatalf("read copied %s: %v", name, err)
		}
		if got := string(data); got != map[string]string{".env": "SECRET=top\n", ".env.local": "SECRET=local\n"}[name] {
			t.Errorf("%s content = %q", name, got)
		}
		info, err := os.Lstat(filepath.Join(dest, name))
		if err != nil {
			t.Fatalf("stat copied %s: %v", name, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s permissions = %o, want 600", name, info.Mode().Perm())
		}
	}
	if _, err := os.Lstat(filepath.Join(dest, ".env.untracked")); !os.IsNotExist(err) {
		t.Errorf("unignored .env.untracked was copied (err=%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(dest, ".env.link")); !os.IsNotExist(err) {
		t.Errorf("symlink .env.link was copied (err=%v)", err)
	}
	data, err := os.ReadFile(filepath.Join(dest, ".env.example"))
	if err != nil || string(data) != "EXAMPLE=1\n" {
		t.Errorf("tracked .env.example = %q, %v", data, err)
	}
	if status := gitInDir(t, dest, "status", "--porcelain"); status != "" {
		t.Errorf("worktree status after copying ignored env = %q, want clean", status)
	}
}

func TestCopyIgnoredEnvFilesDoesNotOverwriteExisting(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := t.Context()
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s/%s: %v", dir, name, err)
		}
	}
	write(repo, ".gitignore", ".env\n")
	gitInDir(t, repo, "add", ".gitignore")
	gitInDir(t, repo, "commit", "-m", "ignore env")
	write(repo, ".env", "SOURCE=new\n")

	// Existing branch re-attach into a fresh worktree still gets env files.
	gitInDir(t, repo, "branch", "existing")
	dest := filepath.Join(t.TempDir(), "wt-existing")
	if err := gitWorktreeAdd(ctx, repo, "existing", dest); err != nil {
		t.Fatalf("gitWorktreeAdd(existing): %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dest, ".env")); err != nil || string(data) != "SOURCE=new\n" {
		t.Fatalf("copied .env = %q, %v", data, err)
	}

	// A subsequent copy into a dest that already has the file must preserve it.
	if err := os.WriteFile(filepath.Join(dest, ".env"), []byte("DEST=keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	copyIgnoredEnvFiles(ctx, repo, dest)
	if data, err := os.ReadFile(filepath.Join(dest, ".env")); err != nil || string(data) != "DEST=keep\n" {
		t.Fatalf("existing .env overwritten: %q, %v", data, err)
	}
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
	stats, clipped, err := gitTrackedChanges(ctx, repo, "", false)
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

func TestGitWorktreeAddOccupiedAndStale(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := t.Context()
	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "nested", "second")
	const branch = "feature/reuse"
	if err := gitWorktreeAdd(ctx, repo, branch, first); err != nil {
		t.Fatal(err)
	}
	if err := gitWorktreeAdd(ctx, repo, branch, second); err == nil || !strings.Contains(err.Error(), "already checked out") || !strings.Contains(err.Error(), branch) {
		t.Fatalf("expected occupied branch error, got %v", err)
	}
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatalf("unexpected second worktree: %v", err)
	}
	gitInDir(t, first, "commit", "--allow-empty", "-m", "keep this tip")
	tip := gitInDir(t, first, "rev-parse", "HEAD")
	if err := os.RemoveAll(first); err != nil {
		t.Fatal(err)
	}
	if err := gitWorktreeAdd(ctx, repo, branch, second); err != nil {
		t.Fatal(err)
	}
	if got, err := gitHeadCommit(ctx, second); err != nil || got != tip {
		t.Fatalf("reused HEAD = %q, %v, want %q", got, err, tip)
	}
}

func TestRemoveWorktreeFrom(t *testing.T) {
	for _, tc := range []struct {
		name, branch              string
		commit, merge, keepBranch bool
	}{
		{"ignored files and empty branch", "acp/empty", false, false, false},
		{"merged branch", "acp/merged", true, true, false},
		{"unmerged branch", "acp/pending", true, false, true},
		{"user branch", "feature/user", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newTestGitRepo(t)
			if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.log\n"), 0644); err != nil {
				t.Fatal(err)
			}
			gitInDir(t, repo, "add", ".gitignore")
			gitInDir(t, repo, "commit", "-m", "ignore logs")
			dest := filepath.Join(t.TempDir(), "wt")
			if err := gitWorktreeAdd(t.Context(), repo, tc.branch, dest); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dest, "build.log"), []byte("ignored"), 0644); err != nil {
				t.Fatal(err)
			}
			if tc.commit {
				gitInDir(t, dest, "commit", "--allow-empty", "-m", "branch work")
			}
			if tc.merge {
				gitInDir(t, repo, "merge", "--ff-only", tc.branch)
			}
			source := repo
			if tc.keepBranch {
				source = "" // Exercise source discovery for legacy worktrees.
			}
			if err := removeWorktreeFrom(source, dest, tc.branch); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatalf("worktree still present: %v", err)
			}
			if got := gitInDir(t, repo, "branch", "--list", tc.branch); (got != "") != tc.keepBranch {
				t.Fatalf("branch listing = %q, want kept = %v", got, tc.keepBranch)
			}
		})
	}
}

func TestRemoveWorktreeFromRefusesLocalChanges(t *testing.T) {
	for _, name := range []string{"README.md", "untracked.txt"} {
		t.Run(name, func(t *testing.T) {
			repo := newTestGitRepo(t)
			dest := filepath.Join(t.TempDir(), "wt")
			if err := gitWorktreeAdd(t.Context(), repo, "acp/local", dest); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dest, name)
			if err := os.WriteFile(path, []byte("local"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := removeWorktreeFrom(repo, dest, "acp/local"); err == nil || err.Error() != "local changes or untracked files" {
				t.Fatalf("unexpected cleanup result: %v", err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "local" {
				t.Fatalf("local file = %q, %v", data, err)
			}
			if got := gitCurrentBranch(t.Context(), dest); got != "acp/local" {
				t.Fatalf("branch = %q", got)
			}
		})
	}
}

func TestRemoveWorktreeFromAlreadyGone(t *testing.T) {
	repo := newTestGitRepo(t)
	dest := filepath.Join(t.TempDir(), "wt")
	if err := gitWorktreeAdd(t.Context(), repo, "acp/gone", dest); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dest); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"", repo} {
		if err := removeWorktreeFrom(source, dest, "acp/gone"); err != nil {
			t.Fatal(err)
		}
	}
	if list := gitInDir(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "refs/heads/acp/gone") {
		t.Fatalf("stale worktree: %s", list)
	}
}

func TestGitDiffFilesAgainst(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := t.Context()
	base := gitInDir(t, repo, "rev-parse", "HEAD")
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte("new content\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("main-only")
	gitInDir(t, repo, "add", "main-only")
	gitInDir(t, repo, "commit", "-m", "advance main")
	gitInDir(t, repo, "checkout", "-b", "feature", base)
	write("committed")
	gitInDir(t, repo, "add", "committed")
	gitInDir(t, repo, "commit", "-m", "feature work")
	write("README.md")
	write("staged")
	gitInDir(t, repo, "add", "staged")
	write("untracked")

	for _, tc := range []struct {
		name, ref string
		patches   bool
		want      string
	}{
		{"working tree", "", true, "README.md staged untracked"},
		{"base commit", base, true, "README.md committed staged untracked"},
		{"diverged main", "main", false, "README.md committed staged untracked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var files []diffFile
			var cut bool
			var err error
			if tc.ref == "" {
				files, cut, err = gitDiffFiles(ctx, repo, tc.patches)
			} else {
				files, cut, err = gitDiffFilesAgainst(ctx, repo, tc.ref, tc.patches)
			}
			if err != nil || cut {
				t.Fatalf("diff: truncated=%v err=%v", cut, err)
			}
			var paths []string
			for _, f := range files {
				paths = append(paths, f.Path)
				if f.Added != 1 || f.Untracked != (f.Path == "untracked") || (f.Patch != "") != tc.patches {
					t.Errorf("unexpected file: %+v", f)
				}
			}
			if got := strings.Join(paths, " "); got != tc.want {
				t.Errorf("paths = %q, want %q", got, tc.want)
			}
		})
	}
	if _, _, err := gitDiffFilesAgainst(ctx, repo, "missing-ref", false); err == nil {
		t.Fatal("expected invalid base error")
	}
}

func TestGitDiffFilesAgainstUnrelatedHistory(t *testing.T) {
	repo := newTestGitRepo(t)
	gitInDir(t, repo, "switch", "--orphan", "other")
	gitInDir(t, repo, "commit", "--allow-empty", "-m", "independent root")
	files, cut, err := gitDiffFilesAgainst(t.Context(), repo, "main", false)
	if err != nil || cut || len(files) != 1 || files[0].Path != "README.md" || files[0].Deleted != 1 {
		t.Fatalf("direct base fallback: %+v %v %v", files, cut, err)
	}
}

// F09: a .env ignored on the source branch must not land unignored in a
// worktree whose branch lacks the rule, where `git add -A` would commit it.
func TestGitWorktreeAddDropsEnvUnignoredOnTargetBranch(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := t.Context()
	// Branch B ("feature") forks before main gains the .env ignore rule.
	gitInDir(t, repo, "branch", "feature")
	writeGitFile(t, repo, ".gitignore", ".env\n")
	gitInDir(t, repo, "add", ".gitignore")
	gitInDir(t, repo, "commit", "-m", "ignore env")
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("DUMMY_SECRET=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	destB := filepath.Join(t.TempDir(), "wt-feature")
	if err := gitWorktreeAdd(ctx, repo, "feature", destB); err != nil {
		t.Fatalf("gitWorktreeAdd(feature): %v", err)
	}
	if _, err := os.Lstat(filepath.Join(destB, ".env")); !os.IsNotExist(err) {
		t.Fatalf("unignored .env left in feature worktree (err=%v)", err)
	}
	if status := gitInDir(t, destB, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("feature worktree status = %q, want clean", status)
	}

	// Branch A (from main, which ignores .env) still gets it, even when the
	// thread cwd is a subdirectory of the source checkout.
	for i, cwd := range []string{repo, filepath.Join(repo, "sub")} {
		destA := filepath.Join(t.TempDir(), "wt-a")
		if err := gitWorktreeAdd(ctx, cwd, fmt.Sprintf("acp/env-%d", i), destA); err != nil {
			t.Fatalf("gitWorktreeAdd(%s): %v", cwd, err)
		}
		if data, err := os.ReadFile(filepath.Join(destA, ".env")); err != nil || string(data) != "DUMMY_SECRET=x\n" {
			t.Fatalf("cwd %s: .env in ignoring worktree = %q, %v", cwd, data, err)
		}
		if status := gitInDir(t, destA, "status", "--porcelain"); status != "" {
			t.Fatalf("cwd %s: worktree status = %q, want clean", cwd, status)
		}
	}
}

// writeMarkerScript writes an executable shell script that appends its name to
// marker and then runs body. It returns the script path.
func writeMarkerScript(t *testing.T, dir, name, marker, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	script := fmt.Sprintf("#!/bin/sh\necho %s >> '%s'\n%s\n", name, marker, body)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func requireMarker(t *testing.T, marker string, want bool, context string) {
	t.Helper()
	data, err := os.ReadFile(marker)
	ran := err == nil && len(data) > 0
	if ran != want {
		t.Fatalf("%s: repo-configured program ran=%v, want %v (marker %q)", context, ran, want, data)
	}
	_ = os.Remove(marker)
}

// F10: fsmonitor and clean filters from the repository's own config must not
// run during status, the diff drawer, or commit suggestions.
func TestGitRepoConfigFsmonitorAndFiltersDoNotRun(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := t.Context()
	scripts := t.TempDir()
	marker := filepath.Join(scripts, "marker")
	fsmon := writeMarkerScript(t, scripts, "fsmon.sh", marker, "exit 1")
	filter := writeMarkerScript(t, scripts, "filter.sh", marker, "cat")

	writeGitFile(t, repo, ".gitattributes", "*.txt filter=evil\n")
	writeGitFile(t, repo, "a.txt", "one\n")
	gitInDir(t, repo, "add", ".gitattributes", "a.txt")
	gitInDir(t, repo, "commit", "-m", "attrs")
	gitInDir(t, repo, "config", "core.fsmonitor", fsmon)
	gitInDir(t, repo, "config", "filter.evil.clean", filter)
	gitInDir(t, repo, "config", "filter.evil.smudge", filter)
	gitInDir(t, repo, "config", "filter.evil.required", "true")
	writeGitFile(t, repo, "a.txt", "two\n")
	writeGitFile(t, repo, "new.txt", "new\n")

	// Control: plain git does run them, so the assertions below mean something.
	gitInDir(t, repo, "diff", "--stat", "HEAD")
	requireMarker(t, marker, true, "control git diff")

	if dirty, err := gitDirty(ctx, repo); err != nil || !dirty {
		t.Fatalf("gitDirty = %v, %v", dirty, err)
	}
	requireMarker(t, marker, false, "gitDirty (status)")

	files, _, err := gitDiffFiles(ctx, repo, true)
	if err != nil || len(files) != 2 {
		t.Fatalf("gitDiffFiles = %+v, %v", files, err)
	}
	requireMarker(t, marker, false, "gitDiffFiles")

	if ctxText := collectCommitContext(ctx, repo, ""); !strings.Contains(ctxText, "+two") {
		t.Fatalf("collectCommitContext = %q", ctxText)
	}
	requireMarker(t, marker, false, "collectCommitContext")
	_ = suggestCommitDeterministic(ctx, repo, "")
	requireMarker(t, marker, false, "suggestCommitDeterministic")
}

// F10: an explicitly-clicked commit keeps the owner's hooks and LFS-style
// filters, but stock git-lfs filter commands are never neutralized anyway.
func TestGitSafetyArgs(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := t.Context()
	gitInDir(t, repo, "config", "filter.lfs.clean", "git-lfs clean -- %f")
	gitInDir(t, repo, "config", "filter.lfs.process", "git-lfs filter-process")
	gitInDir(t, repo, "config", "filter.my.drv.clean", "./x.sh")

	got, err := gitSafetyArgs(ctx, repo, []string{"status"})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(got, " ")
	for _, want := range []string{"core.fsmonitor=false", "safe.bareRepository=explicit", "core.hooksPath=/dev/null", "filter.my.drv.clean=", "filter.my.drv.required=false"} {
		if !strings.Contains(joined, want) {
			t.Errorf("status safety args %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "filter.lfs") {
		t.Errorf("stock git-lfs filter neutralized: %q", joined)
	}

	got, err = gitSafetyArgs(ctx, repo, []string{"commit", "-m", "x"})
	if err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(got, " ")
	if joined != "-c core.fsmonitor=false -c safe.bareRepository=explicit" {
		t.Errorf("commit safety args = %q", joined)
	}

	gitInDir(t, repo, "config", "filter.a=b.clean", "./x.sh")
	if _, err := gitSafetyArgs(ctx, repo, []string{"status"}); err == nil {
		t.Error("filter name with '=' was not refused")
	}
}

// F10: a bare repository committed inside a clone must not be discovered
// implicitly when a thread's cwd is that subdirectory.
func TestGitRejectsEmbeddedBareRepository(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := t.Context()
	scripts := t.TempDir()
	marker := filepath.Join(scripts, "marker")
	fsmon := writeMarkerScript(t, scripts, "fsmon.sh", marker, "exit 1")

	embedded := filepath.Join(repo, "embedded")
	gitInDir(t, repo, "init", "--bare", "embedded")
	gitInDir(t, embedded, "config", "core.bare", "false")
	gitInDir(t, embedded, "config", "core.worktree", ".")
	gitInDir(t, embedded, "config", "core.fsmonitor", fsmon)

	// Control: default git discovers the embedded repository.
	if gitDir := gitInDir(t, embedded, "rev-parse", "--git-dir"); gitDir != "." {
		t.Fatalf("control rev-parse --git-dir = %q", gitDir)
	}

	_, err := runGit(ctx, embedded, "status", "--porcelain")
	if err == nil || !strings.Contains(err.Error(), "bare repository") {
		t.Fatalf("status in embedded bare repo: err = %v, want bare repository refusal", err)
	}
	if _, _, err := gitDiffFiles(ctx, embedded, false); err == nil {
		t.Fatal("gitDiffFiles in embedded bare repo succeeded")
	}
	requireMarker(t, marker, false, "embedded bare repo")
}

// F10: creating a worktree thread must not run the repository's
// post-checkout hook.
func TestGitWorktreeAddSkipsRepoHooks(t *testing.T) {
	repo := newTestGitRepo(t)
	ctx := t.Context()
	hooks := t.TempDir()
	marker := filepath.Join(t.TempDir(), "marker")
	writeMarkerScript(t, hooks, "post-checkout", marker, "exit 0")
	gitInDir(t, repo, "config", "core.hooksPath", hooks)

	for _, branch := range []string{"acp/new-branch", "main-copy"} {
		if branch == "main-copy" {
			gitInDir(t, repo, "branch", branch)
		}
		dest := filepath.Join(t.TempDir(), "wt")
		if err := gitWorktreeAdd(ctx, repo, branch, dest); err != nil {
			t.Fatalf("gitWorktreeAdd(%s): %v", branch, err)
		}
		requireMarker(t, marker, false, "gitWorktreeAdd "+branch)
		if err := removeWorktreeFrom(repo, dest, branch); err != nil {
			t.Fatalf("removeWorktreeFrom(%s): %v", branch, err)
		}
		requireMarker(t, marker, false, "removeWorktreeFrom "+branch)
	}

	// Control: plain git runs the hook.
	gitInDir(t, repo, "worktree", "add", filepath.Join(t.TempDir(), "plain"), "-b", "plain")
	requireMarker(t, marker, true, "control worktree add")
}
