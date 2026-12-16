package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// maxGitStatusBytes bounds `git status --short` output. A status listing
	// this large is not useful to the diff drawer anyway.
	maxGitStatusBytes = 256 << 10
	// maxGitDiffBytes bounds `git diff` output so a huge change set cannot
	// exhaust the daemon's memory budget.
	maxGitDiffBytes = 1 << 20
	// maxGitAuxBytes bounds stderr and the small control outputs runGit needs.
	maxGitAuxBytes = 64 << 10
)

// gitWorktreeAdd creates a worktree for branch at dest inside repo. When the
// branch already exists it is checked out instead of re-created.
func gitWorktreeAdd(ctx context.Context, repo, branch, dest string) error {
	// Validate before touching the filesystem: a branch such as "-f" or
	// "--orphan" would otherwise be parsed by git as an option.
	if err := validateWorktreeBranch(ctx, repo, branch); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("worktree: create parent dir: %w", err)
	}

	_, _ = runGit(ctx, repo, "worktree", "prune")
	ref := "refs/heads/" + branch
	if _, err := runGit(ctx, repo, "show-ref", "--verify", "--quiet", ref); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return err
		}
		_, err = runGit(ctx, repo, "worktree", "add", "-b", branch, "--", dest)
		if err != nil {
			return err
		}
		copyIgnoredEnvFiles(ctx, repo, dest)
		return nil
	}
	_, err := runGit(ctx, repo, "worktree", "add", "--", dest, branch)
	if err != nil {
		if path, _ := runGit(ctx, repo, "for-each-ref", "--format=%(worktreepath)", ref); path != "" {
			return fmt.Errorf("worktree: branch %q is already checked out at %q: %w", branch, path, err)
		}
		return err
	}
	copyIgnoredEnvFiles(ctx, repo, dest)
	return nil
}

// copyIgnoredEnvFiles best-effort copies top-level, regular, gitignored .env*
// files from repo's top-level checkout into a freshly created worktree.
// Tracked or unignored files are skipped, existing destination files are never
// overwritten, and a copy that is not also ignored in dest (the checked-out
// branch may lack the ignore rule) is deleted at once so `git add -A` can
// never stage, commit or push it.
func copyIgnoredEnvFiles(ctx context.Context, repo, dest string) {
	top, err := runGit(ctx, repo, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		return
	}
	entries, err := os.ReadDir(top)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".env") {
			continue
		}
		src := filepath.Join(top, name)
		info, err := os.Lstat(src)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if _, err := runGit(ctx, top, "check-ignore", "-q", "--", name); err != nil {
			continue
		}
		in, err := os.Open(src)
		if err != nil {
			continue
		}
		dst := filepath.Join(dest, name)
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			_ = in.Close()
			continue
		}
		_, err = io.Copy(out, in)
		_ = in.Close()
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(dst)
			continue
		}
		// The rule lives in the source branch's .gitignore; dest may be on
		// a branch without it. Any check-ignore failure counts as unignored.
		if _, err := runGit(ctx, dest, "check-ignore", "-q", "--", name); err != nil {
			_ = os.Remove(dst)
		}
	}
}

func gitHeadCommit(ctx context.Context, cwd string) (string, error) {
	out, err := runGit(ctx, cwd, "rev-parse", "--verify", "HEAD")
	return strings.TrimSpace(out), err
}

func removeWorktreeFrom(repo, dest, autoBranch string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
	defer cancel()

	if _, err := os.Stat(dest); errors.Is(err, os.ErrNotExist) {
		if repo != "" {
			_, _ = runGit(ctx, repo, "worktree", "prune")
		}
		return nil
	} else if err != nil {
		return err
	}
	if repo == "" {
		var err error
		repo, err = worktreeSourceRepo(dest)
		if err != nil {
			return err
		}
	}
	status, err := runGit(ctx, dest, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("local changes or untracked files")
	}
	// Allow ignored artifacts only after checking tracked and untracked files.
	if _, err := runGit(ctx, repo, "worktree", "remove", "--force", dest); err != nil {
		return err
	}
	_, _ = runGit(ctx, repo, "worktree", "prune")
	// ramen/ is the auto-named branch prefix; acp/ is its pre-rename form.
	if strings.HasPrefix(autoBranch, "ramen/") || strings.HasPrefix(autoBranch, "acp/") {
		_, _ = runGit(ctx, repo, "branch", "-d", "--", autoBranch)
	}
	return nil
}

// gitCurrentBranchTimeout is deliberately shorter than defaultGitTimeout: the
// branch only feeds a breadcrumb, and a stale network mount must not delay
// opening a thread for ten seconds.
const gitCurrentBranchTimeout = 2 * time.Second

// gitCurrentBranch returns the checked-out branch of cwd. A detached HEAD and
// a non-git directory both yield "", so the caller can simply hide the
// breadcrumb segment.
func gitCurrentBranch(ctx context.Context, cwd string) string {
	ctx, cancel := context.WithTimeout(ctx, gitCurrentBranchTimeout)
	defer cancel()
	out, err := runGit(ctx, cwd, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	name := strings.TrimSpace(out)
	if name == "" || name == "HEAD" {
		return ""
	}
	return name
}

// worktreeSourceRepo returns the main checkout of the repository cwd belongs
// to. `rev-parse --git-common-dir` points at the shared .git directory from any
// linked worktree, so its parent is the original repository.
func worktreeSourceRepo(cwd string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
	defer cancel()
	out, err := runGit(ctx, cwd, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	common := strings.TrimSpace(out)
	if common == "" {
		return "", errors.New("worktree: empty git common dir")
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(cwd, common)
	}
	common = filepath.Clean(common)
	repo := filepath.Dir(common)
	if repo == common {
		return "", fmt.Errorf("worktree: cannot resolve repository for %q", cwd)
	}
	// Git canonicalizes symlinks (on macOS /var → /private/var). Keep the
	// caller's spelling when cwd already names the same directory, so grouping
	// keys still match the paths threads were created with.
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil && resolved == repo {
		repo = cwd
	}
	return repo, nil
}

// validateWorktreeBranch rejects branch names that could be interpreted as git
// options or that are not valid refs. check-ref-format is the authority on the
// latter (it rejects "..", spaces, trailing dots, and so on).
func validateWorktreeBranch(ctx context.Context, repo, branch string) error {
	if strings.TrimSpace(branch) == "" {
		return errors.New("worktree: branch name is empty")
	}
	if strings.HasPrefix(branch, "-") {
		return fmt.Errorf("worktree: invalid branch %q: must not start with '-'", branch)
	}
	if strings.ContainsAny(branch, "\x00\n\r") {
		return fmt.Errorf("worktree: invalid branch %q: contains control characters", branch)
	}
	if _, err := runGit(ctx, repo, "check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("worktree: invalid branch %q: %w", branch, err)
	}
	return nil
}

// runGit runs git and returns trimmed stdout. Its outputs are small control
// data (ref names, worktree bookkeeping), so the aux byte cap is ample.
func runGit(ctx context.Context, cwd string, args ...string) (string, error) {
	out, _, err := runGitBounded(ctx, cwd, maxGitAuxBytes, args...)
	return out, err
}

// runGitBounded runs git with stdout capped at maxBytes. Bytes past the limit
// are discarded instead of failing the command; the boolean reports whether
// that happened. stderr is capped separately for error messages.
//
// Every call neutralizes repository-configured programs that git would
// otherwise run on the daemon's behalf (see gitSafetyArgs).
func runGitBounded(ctx context.Context, cwd string, maxBytes int, args ...string) (string, bool, error) {
	safety, err := gitSafetyArgs(ctx, cwd, args)
	if err != nil {
		return "", false, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	full := make([]string, 0, len(safety)+len(args)+2)
	full = append(full, "-C", cwd)
	full = append(full, safety...)
	full = append(full, args...)
	return execGit(ctx, full, maxBytes, args)
}

func execGit(ctx context.Context, full []string, maxBytes int, args []string) (string, bool, error) {
	cmd := exec.CommandContext(ctx, "git", full...)
	stdout := &boundedBuffer{max: maxBytes}
	stderr := &boundedBuffer{max: maxGitAuxBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			return "", stdout.truncated, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return "", stdout.truncated, fmt.Errorf("git %s: %s", strings.Join(args, " "), message)
	}
	return strings.TrimRight(stdout.String(), "\n"), stdout.truncated, nil
}

// gitBaseSafetyArgs apply to every daemon-initiated git call. A repository's
// own config (an extracted archive's .git/config, or a bare repository
// committed inside a clone) must not make the daemon run its programs.
var gitBaseSafetyArgs = []string{
	"-c", "core.fsmonitor=false",
	"-c", "safe.bareRepository=explicit",
}

// gitUserActionCommands are run only when the owner explicitly clicks Commit,
// Push or Merge. They keep the owner's hooks, filters (e.g. git-lfs) and
// core.sshCommand, because breaking pre-commit hooks, LFS or per-repo deploy
// keys would break legitimate workflows; fsmonitor and implicit bare
// repositories stay disabled.
var gitUserActionCommands = map[string]bool{
	"add":    true,
	"commit": true,
	"push":   true,
	"merge":  true,
}

// gitTrustedFilterCommands are the stock git-lfs filter commands. They name a
// program resolved from PATH, not from the repository, so they are left
// enabled to keep LFS-tracked files from showing up as modified.
var gitTrustedFilterCommands = map[string]bool{
	"git-lfs clean -- %f":    true,
	"git-lfs smudge -- %f":   true,
	"git-lfs filter-process": true,
}

// gitSafetyArgs returns the -c overrides for a git invocation. Inspection and
// daemon-initiated calls (status, diff, ls-files, rev-parse, log, worktree
// add/remove, ...) additionally disable hooks — so `worktree add` cannot run
// post-checkout — and every clean/smudge/process filter that is not stock
// git-lfs.
func gitSafetyArgs(ctx context.Context, cwd string, args []string) ([]string, error) {
	if len(args) > 0 && gitUserActionCommands[args[0]] {
		return gitBaseSafetyArgs, nil
	}
	safety := make([]string, 0, len(gitBaseSafetyArgs)+2)
	safety = append(safety, gitBaseSafetyArgs...)
	safety = append(safety, "-c", "core.hooksPath=/dev/null")
	if len(args) > 0 && gitNoFilterCommands[args[0]] {
		return safety, nil
	}
	filters, err := gitUntrustedFilters(ctx, cwd)
	if err != nil {
		return nil, err
	}
	for _, name := range filters {
		safety = append(safety,
			"-c", "filter."+name+".clean=",
			"-c", "filter."+name+".smudge=",
			"-c", "filter."+name+".process=",
			"-c", "filter."+name+".required=false",
		)
	}
	return safety, nil
}

// gitNoFilterCommands never read work-tree file content through filters, so
// they skip the extra `git config` spawn.
var gitNoFilterCommands = map[string]bool{
	"check-ref-format": true,
	"config":           true,
	"for-each-ref":     true,
	"merge-base":       true,
	"remote":           true,
	"rev-list":         true,
	"rev-parse":        true,
	"show-ref":         true,
	"symbolic-ref":     true,
	"branch":           true,
	"log":              true,
}

// gitUntrustedFilters lists filter drivers configured for cwd (any scope,
// includes followed) whose clean, smudge or process command is not stock
// git-lfs. `git config` itself never runs fsmonitor, hooks or filters.
func gitUntrustedFilters(ctx context.Context, cwd string) ([]string, error) {
	full := []string{"-C", cwd}
	full = append(full, gitBaseSafetyArgs...)
	full = append(full, "config", "--null", "--get-regexp", `^filter\.`)
	out, _, err := execGit(ctx, full, maxGitAuxBytes, full[len(full)-4:])
	if err != nil {
		// Exit 1 means no filter.* keys. Anything else (not a repository,
		// unreadable config) makes the real command fail or skip filters the
		// same way, so let that command report its own error.
		return nil, nil
	}
	var names []string
	seen := make(map[string]bool)
	for entry := range strings.SplitSeq(out, "\x00") {
		key, value, _ := strings.Cut(entry, "\n")
		rest, ok := strings.CutPrefix(key, "filter.")
		if !ok {
			continue
		}
		dot := strings.LastIndexByte(rest, '.')
		if dot <= 0 {
			continue
		}
		name, variable := rest[:dot], rest[dot+1:]
		switch variable {
		case "clean", "smudge", "process":
		default:
			continue
		}
		if value == "" || gitTrustedFilterCommands[strings.TrimSpace(value)] || seen[name] {
			continue
		}
		if strings.ContainsAny(name, "=\x00\n") {
			// `-c` splits on the first '=', so this driver cannot be
			// overridden on the command line. Refuse rather than run it.
			return nil, fmt.Errorf("refusing repository filter driver %q", name)
		}
		seen[name] = true
		names = append(names, name)
	}
	return names, nil
}

// boundedBuffer is an io.Writer that keeps at most max bytes and records when
// it had to drop the rest. It always reports a full write so the child process
// is never blocked or failed by the limit.
type boundedBuffer struct {
	buf       []byte
	max       int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	remaining := b.max - len(b.buf)
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf = append(b.buf, p[:remaining]...)
		b.truncated = true
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	return string(b.buf)
}

var branchSanitizer = strings.NewReplacer("/", "-", "\\", "-", " ", "-", ":", "-", "..", ".")

// sanitizeBranch makes a branch name safe to use as one path component.
func sanitizeBranch(branch string) string {
	branch = branchSanitizer.Replace(strings.TrimSpace(branch))
	branch = strings.Trim(branch, "-.")
	if branch == "" {
		return "worktree"
	}
	return branch
}

const maxDiffFiles = 1000

type diffFile struct {
	Path      string `json:"path"`
	Previous  string `json:"previous,omitempty"`
	Added     int    `json:"added"`
	Deleted   int    `json:"deleted"`
	Binary    bool   `json:"binary,omitempty"`
	Untracked bool   `json:"untracked,omitempty"`
	Patch     string `json:"patch,omitempty"`
}

func gitDiffFiles(ctx context.Context, cwd string, patches bool) ([]diffFile, bool, error) {
	return gitDiffFilesAgainst(ctx, cwd, "", patches)
}

func gitDiffFilesAgainst(ctx context.Context, cwd, baseRef string, patches bool) ([]diffFile, bool, error) {
	others, clipped, err := runGitBounded(ctx, cwd, maxGitStatusBytes, "ls-files", "--others", "--exclude-standard", "--full-name", "-z", ":/")
	if err != nil {
		return nil, false, err
	}
	files, truncated, err := gitTrackedChanges(ctx, cwd, baseRef, patches)
	if err != nil {
		return nil, false, err
	}
	if others == "" {
		return files, clipped || truncated, nil
	}
	top, err := runGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, false, err
	}
	root, err := os.OpenRoot(top)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()

	// Share the patch cap with tracked files. Count new lines independently
	// so the summary doesn't need to build patches.
	preview := 0
	if patches {
		preview = maxGitDiffBytes
		for _, file := range files {
			preview -= len(file.Patch)
		}
	}
	remaining := 4 << 20
	for len(files) < maxDiffFiles && others != "" {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		path, rest, ok := strings.Cut(others, "\x00")
		if !ok {
			break
		}
		file := diffFile{Path: path, Untracked: true}
		if !readUntracked(root, &file, &remaining, patches, preview) {
			truncated = true
		}
		preview -= len(file.Patch)
		files = append(files, file)
		others = rest
	}
	return files, clipped || truncated || others != "", nil
}

// Never follow untracked links or read special files. Nested repositories
// appear in ls-files as directories and stay name-only.
func readUntracked(root *os.Root, file *diffFile, remaining *int, patches bool, preview int) bool {
	info, err := root.Lstat(file.Path)
	if err != nil {
		return false
	}
	if !info.Mode().IsRegular() {
		return true
	}
	f, err := root.Open(file.Path)
	if err != nil {
		return false
	}
	defer f.Close()
	limit := min(*remaining, maxGitDiffBytes)
	if info.Size() > int64(limit) {
		limit = min(limit, 8000)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	*remaining -= len(data)
	if err != nil {
		return false
	}
	if bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 {
		file.Binary = true
		return true
	}
	if int64(len(data)) != info.Size() {
		return false
	}
	if len(data) == 0 {
		return true
	}
	file.Added = bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		file.Added++
	}
	if !patches {
		return true
	}
	header := fmt.Sprintf("@@ -0,0 +1,%d @@\n", file.Added)
	if len(header)+len(data)+file.Added > preview {
		return false
	}
	var patch strings.Builder
	patch.Grow(len(header) + len(data) + file.Added)
	patch.WriteString(header)
	for line := range bytes.Lines(data) {
		patch.WriteByte('+')
		patch.Write(line)
	}
	file.Patch = patch.String()
	return true
}

func gitTrackedChanges(ctx context.Context, cwd, baseRef string, patches bool) ([]diffFile, bool, error) {
	base := "HEAD"
	if baseRef != "" {
		if strings.HasPrefix(baseRef, "-") {
			return nil, false, fmt.Errorf("invalid base ref %q", baseRef)
		}
		var err error
		base, err = runGit(ctx, cwd, "merge-base", baseRef, "HEAD")
		if err != nil {
			// Unrelated histories have no merge base.
			base, err = runGit(ctx, cwd, "rev-parse", "--verify", baseRef)
			if err != nil {
				return nil, false, err
			}
		}
	}
	args := make([]string, 0, 14)
	args = append(args, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-relative", "--submodule=short", "--find-renames", "--numstat", "-z")
	limit := maxGitStatusBytes
	if patches {
		args = append(args, "--patch")
		limit = maxGitDiffBytes
	}
	out, truncated, err := runGitBounded(ctx, cwd, limit, append(args, base, "--")...)
	if err != nil && baseRef == "" {
		// Before the first commit HEAD is unborn; compare against the empty
		// tree in this repo's hash format instead. Avoids a rev-parse spawn on
		// the common path where HEAD exists.
		if _, headErr := gitHeadCommit(ctx, cwd); headErr != nil {
			tree, treeErr := runGit(ctx, cwd, "hash-object", "-t", "tree", "--stdin")
			if treeErr != nil {
				return nil, false, treeErr
			}
			out, truncated, err = runGitBounded(ctx, cwd, limit, append(args, tree, "--")...)
		}
	}
	if err != nil {
		return nil, false, err
	}
	files := parseDiffFiles(out)
	return files[:min(len(files), maxDiffFiles)], truncated || len(files) > maxDiffFiles, nil
}

// cutNULField cuts a NUL-terminated field. When complete is true, git's final
// "\x00\x00" delimiter was consumed by strings.Cut, so a non-empty tail is
// treated as terminated without copying the stats buffer to append a NUL.
func cutNULField(s string, complete bool) (field, rest string, ok bool) {
	if i := strings.IndexByte(s, 0); i >= 0 {
		return s[:i], s[i+1:], true
	}
	if complete && s != "" {
		return s, "", true
	}
	return "", "", false
}

// Git emits NUL-terminated stats in patch order, with an extra NUL before
// the first patch. Renames have an empty name followed by two path fields.
func parseDiffFiles(out string) []diffFile {
	files := make([]diffFile, 0, 16)
	stats, patches, complete := strings.Cut(out, "\x00\x00")
	for stats != "" && len(files) <= maxDiffFiles {
		record, rest, ok := cutNULField(stats, complete)
		if !ok {
			return files
		}
		stats = rest
		tab1 := strings.IndexByte(record, '\t')
		if tab1 < 0 {
			return files
		}
		tab2 := strings.IndexByte(record[tab1+1:], '\t')
		if tab2 < 0 {
			return files
		}
		tab2 += tab1 + 1
		added := record[:tab1]
		deleted := record[tab1+1 : tab2]
		f := diffFile{Path: record[tab2+1:], Binary: added == "-"}
		f.Added, _ = strconv.Atoi(added)
		f.Deleted, _ = strconv.Atoi(deleted)
		if f.Path == "" {
			f.Previous, stats, ok = cutNULField(stats, complete)
			if !ok {
				return files
			}
			f.Path, stats, ok = cutNULField(stats, complete)
			if !ok {
				return files
			}
		}
		files = append(files, f)
	}
	out = patches
	for i := range files {
		if !strings.HasPrefix(out, "diff --git ") {
			break
		}
		end := strings.Index(out, "\ndiff --git ")
		if end < 0 {
			files[i].Patch = out
			break
		}
		files[i].Patch = out[:end]
		out = out[end+1:]
	}
	return files
}
