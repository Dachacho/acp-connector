// Package checkpoint records raw working files independently of Git filters,
// refs and the real index. Only a matching index can be restored over.
package checkpoint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	maxFile        = 16 << 20
	maxTotal       = 250 << 20
	maxPaths       = 20000
	copyBufferSize = 32 << 10
)

// sumString hashes a string through a bounded scratch buffer so large Git
// listings are never copied wholesale into a temporary []byte.
func sumString(s string) [sha256.Size]byte {
	h := sha256.New()
	var buf [4096]byte
	for len(s) > 0 {
		n := copy(buf[:], s)
		_, _ = h.Write(buf[:n])
		s = s[n:]
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

type File struct {
	Hash string
	Mode os.FileMode
}

type Snapshot struct {
	State   string
	Files   map[string]File
	Skipped map[string]bool
	Bytes   int64
}

type Change struct {
	Path          string
	Before, After File
}

type Workspace struct{ Root, Dir string }

func git(ctx context.Context, cwd string, args ...string) (string, error) {
	// Repository config is agent-writable, so neutralize every config key that
	// makes read-only plumbing execute a program from the worktree.
	base := []string{"-C", cwd, "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "safe.bareRepository=explicit"}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	var out limitedOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.buf.String(), "\n"), nil
}

type limitedOutput struct{ buf bytes.Buffer }

func (b *limitedOutput) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 4<<20 {
		return 0, errors.New("git listing too large")
	}
	return b.buf.Write(p)
}

func Open(ctx context.Context, cwd, db string) (Workspace, error) {
	root, err := git(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return Workspace{}, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil || !filepath.IsAbs(root) {
		return Workspace{}, errors.New("invalid worktree")
	}
	base, err := filepath.Abs(db + ".checkpoints")
	if err != nil {
		return Workspace{}, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(base))
	if err != nil {
		return Workspace{}, err
	}
	base = filepath.Join(parent, filepath.Base(base))
	if info, err := os.Lstat(base); err == nil && !info.IsDir() {
		return Workspace{}, errors.New("invalid checkpoint directory")
	}
	return Workspace{root, filepath.Join(base, fmt.Sprintf("%x", sumString(root)))}, nil
}

func (w Workspace) state(ctx context.Context) (string, []string, error) {
	state, paths, err := w.readState(ctx, true)
	return state, paths, err
}

// stateHash computes the same state identifier as state without collecting
// the tracked path list. Restore only needs the hash for its guard checks.
func (w Workspace) stateHash(ctx context.Context) (string, error) {
	state, _, err := w.readState(ctx, false)
	return state, err
}

func (w Workspace) readState(ctx context.Context, collectPaths bool) (string, []string, error) {
	head, err := git(ctx, w.Root, "rev-parse", "HEAD", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", nil, errors.New("checkpoint requires an existing commit")
	}
	index, err := git(ctx, w.Root, "ls-files", "--stage", "-z")
	if err != nil {
		return "", nil, err
	}
	var paths []string
	count := 0
	for entry := range strings.SplitSeq(index, "\x00") {
		if entry == "" {
			continue
		}
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok || !strings.HasSuffix(meta, " 0") || strings.HasPrefix(meta, "160000") {
			return "", nil, errors.New("unmerged index or submodule")
		}
		if count >= maxPaths {
			return "", nil, errors.New("too many tracked files")
		}
		count++
		if collectPaths {
			paths = append(paths, path)
		}
	}
	return fmt.Sprintf("%s:%x", head, sumString(index)), paths, nil
}

func sensitive(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	return strings.HasPrefix(name, ".env") || strings.HasPrefix(name, "id_rsa") || strings.HasPrefix(name, "id_ed25519") ||
		strings.Contains(name, "credential") || strings.Contains(name, "secret") || name == ".npmrc" || name == ".netrc" ||
		strings.HasSuffix(name, ".pem") || strings.HasSuffix(name, ".key") || strings.Contains(name, ".db") || strings.Contains(name, ".sqlite")
}

func safePath(root *os.Root, path string, checked map[string]struct{}) error {
	if !utf8.ValidString(path) || !filepath.IsLocal(path) || filepath.Clean(path) != path || path == "." {
		return errors.New("invalid checkpoint path")
	}
	for part := range strings.SplitSeq(path, "/") {
		if strings.EqualFold(part, ".git") {
			return errors.New("git metadata path")
		}
	}
	for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
		if _, ok := checked[dir]; ok {
			continue
		}
		info, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return fmt.Errorf("unsafe directory: %s", dir)
		}
		checked[dir] = struct{}{}
	}
	return nil
}

// Hash and copy through a bounded buffer even for large binary files.
func fingerprint(buf []byte, src io.Reader, dst io.Writer) (string, int64, error) {
	h := sha256.New()
	if dst != nil {
		dst = io.MultiWriter(h, dst)
	} else {
		dst = h
	}
	n, err := io.CopyBuffer(dst, io.LimitReader(src, maxFile+1), buf)
	if err != nil {
		return "", 0, err
	}
	if n > maxFile {
		return "", 0, errExcluded
	}
	return fmt.Sprintf("%x", h.Sum(nil)), n, nil
}

func inspect(root *os.Root, path string, save *Snapshot, dir string, buf []byte, checked map[string]struct{}) (File, error) {
	if err := safePath(root, path, checked); err != nil {
		return File{}, err
	}
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return File{}, nil
	}
	if err != nil {
		return File{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFile {
		return File{}, errExcluded
	}
	f, err := root.Open(path)
	if err != nil {
		return File{}, err
	}
	defer f.Close()

	// Hash first using the pooled buffer so already-cached / unchanged files
	// incur zero disk writes. Only copy to a temp file + atomic rename on miss.
	hash, n, err := fingerprint(buf, f, nil)
	if err != nil {
		return File{}, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(info, after) || info.ModTime() != after.ModTime() || n != info.Size() || after.Size() != n || after.Mode() != info.Mode() {
		return File{}, fmt.Errorf("%s changed during capture", path)
	}
	file := File{hash, info.Mode().Perm()}
	if save == nil {
		return file, nil
	}
	dstPath := filepath.Join(dir, hash)
	if _, err = os.Lstat(dstPath); err == nil {
		return file, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return File{}, err
	}
	if save.Bytes+n > maxTotal {
		return File{}, errors.New("checkpoint exceeds 250 MiB")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return File{}, err
	}
	tmp, err := os.CreateTemp(dir, ".checkpoint-*")
	if err != nil {
		return File{}, err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
		}
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	copied, _, err := fingerprint(buf, f, tmp)
	if err != nil {
		return File{}, err
	}
	closeErr := tmp.Close()
	tmp = nil
	if closeErr != nil {
		return File{}, closeErr
	}
	if copied != hash {
		return File{}, fmt.Errorf("%s changed during capture", path)
	}
	if err = os.Rename(tmpName, dstPath); err != nil {
		return File{}, err
	}
	tmpName = ""
	save.Bytes += n
	return file, nil
}

var errExcluded = errors.New("unsupported type or size")

func (w Workspace) Capture(ctx context.Context, used int64) (Snapshot, error) {
	var s Snapshot
	if strings.HasPrefix(w.Dir, w.Root+"/") || w.Root == "/" {
		return s, errors.New("database inside worktree")
	}
	state, paths, err := w.state(ctx)
	if err != nil {
		return s, err
	}
	others, err := git(ctx, w.Root, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return s, err
	}
	ignored, err := git(ctx, w.Root, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return s, err
	}
	s = Snapshot{State: state, Skipped: make(map[string]bool), Bytes: used}
	for path := range strings.SplitSeq(ignored, "\x00") {
		if path != "" {
			s.Skipped[strings.TrimSuffix(path, "/")] = true
		}
		if len(s.Skipped) > maxPaths {
			return s, errors.New("too many ignored files")
		}
	}
	for path := range strings.SplitSeq(others, "\x00") {
		if path == "" {
			continue
		}
		if len(paths) >= maxPaths {
			return s, errors.New("too many files")
		}
		paths = append(paths, path)
	}
	files := make(map[string]File, len(paths))
	s.Files = files
	root, err := os.OpenRoot(w.Root)
	if err != nil {
		return s, err
	}
	defer root.Close()
	if err = os.MkdirAll(w.Dir, 0700); err != nil {
		return s, err
	}
	buf := make([]byte, copyBufferSize)
	checked := make(map[string]struct{}, 64)
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return s, err
		}
		if !utf8.ValidString(path) {
			return s, errors.New("unsupported filename encoding")
		}
		if sensitive(path) || strings.HasSuffix(path, "/") {
			s.Skipped[strings.TrimSuffix(path, "/")] = true
			continue
		}
		file, err := inspect(root, path, &s, w.Dir, buf, checked)
		if errors.Is(err, errExcluded) {
			s.Skipped[path] = true
			continue
		}
		if err != nil {
			return s, err
		}
		if file.Hash == "" {
			continue
		}
		files[path] = file
	}
	return s, nil
}

func (s Snapshot) excluded(path string) bool {
	for p := path; p != "."; p = filepath.Dir(p) {
		if s.Skipped[p] {
			return true
		}
	}
	return false
}

func Changes(before, after Snapshot) ([]Change, error) {
	if before.State != after.State {
		return nil, errors.New("branch, HEAD or staging area changed")
	}
	var changes []Change
	for path, f := range before.Files {
		if after.excluded(path) {
			continue
		}
		if next := after.Files[path]; next != f {
			changes = append(changes, Change{path, f, next})
		}
	}
	for path, f := range after.Files {
		if _, ok := before.Files[path]; !ok && !before.excluded(path) {
			changes = append(changes, Change{path, File{}, f})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, nil
}

// Compact drops the full pre-turn backup only once the durable change list
// points to both versions of every file needed for revert and undo.
func (w Workspace) Compact(changes []Change) error {
	keep := make(map[string]bool)
	for _, c := range changes {
		keep[c.Before.Hash] = true
		keep[c.After.Hash] = true
	}
	entries, err := os.ReadDir(w.Dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !keep[entry.Name()] {
			if err := os.Remove(filepath.Join(w.Dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
