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
	maxFile  = 16 << 20
	maxTotal = 250 << 20
	maxPaths = 20000
)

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
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", cwd}, args...)...)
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
		return 0, errors.New("Git listing too large")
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
	return Workspace{root, filepath.Join(base, fmt.Sprintf("%x", sha256.Sum256([]byte(root))))}, nil
}

func (w Workspace) state(ctx context.Context) (string, []string, error) {
	head, err := git(ctx, w.Root, "rev-parse", "HEAD", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", nil, errors.New("checkpoint requires an existing commit")
	}
	index, err := git(ctx, w.Root, "ls-files", "--stage", "-z")
	if err != nil {
		return "", nil, err
	}
	var paths []string
	for entry := range strings.SplitSeq(index, "\x00") {
		if entry == "" {
			continue
		}
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok || !strings.HasSuffix(meta, " 0") || strings.HasPrefix(meta, "160000") {
			return "", nil, errors.New("unmerged index or submodule")
		}
		if len(paths) >= maxPaths {
			return "", nil, errors.New("too many tracked files")
		}
		paths = append(paths, path)
	}
	return fmt.Sprintf("%s:%x", head, sha256.Sum256([]byte(index))), paths, nil
}

func sensitive(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	return strings.HasPrefix(name, ".env") || strings.HasPrefix(name, "id_rsa") || strings.HasPrefix(name, "id_ed25519") ||
		strings.Contains(name, "credential") || strings.Contains(name, "secret") || name == ".npmrc" || name == ".netrc" ||
		strings.HasSuffix(name, ".pem") || strings.HasSuffix(name, ".key") || strings.Contains(name, ".db") || strings.Contains(name, ".sqlite")
}

func safePath(root *os.Root, path string) error {
	if !utf8.ValidString(path) || !filepath.IsLocal(path) || filepath.Clean(path) != path || path == "." {
		return errors.New("invalid checkpoint path")
	}
	for _, part := range strings.Split(path, "/") {
		if strings.EqualFold(part, ".git") {
			return errors.New("Git metadata path")
		}
	}
	for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return fmt.Errorf("unsafe directory: %s", dir)
		}
	}
	return nil
}

// Hash and copy through a bounded buffer even for large binary files.
func fingerprint(src io.Reader, dst io.Writer) (string, int64, error) {
	h := sha256.New()
	if dst != nil {
		dst = io.MultiWriter(h, dst)
	} else {
		dst = h
	}
	n, err := io.Copy(dst, io.LimitReader(src, maxFile+1))
	if err != nil {
		return "", 0, err
	}
	if n > maxFile {
		return "", 0, errExcluded
	}
	return fmt.Sprintf("%x", h.Sum(nil)), n, nil
}

func inspect(root *os.Root, path string, save *Snapshot, dir string) (File, error) {
	if err := safePath(root, path); err != nil {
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
	hash, n, err := fingerprint(f, nil)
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
	dst := filepath.Join(dir, hash)
	if _, err = os.Stat(dst); err == nil {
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
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return File{}, err
	}
	copied, _, err := fingerprint(f, out)
	closeErr := out.Close()
	if err != nil {
		return File{}, err
	}
	if closeErr != nil {
		return File{}, closeErr
	}
	if copied != hash {
		return File{}, fmt.Errorf("%s changed during backup", path)
	}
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
	s = Snapshot{state, map[string]File{}, map[string]bool{}, used}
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
	root, err := os.OpenRoot(w.Root)
	if err != nil {
		return s, err
	}
	defer root.Close()
	if err = os.MkdirAll(w.Dir, 0700); err != nil {
		return s, err
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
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
		file, err := inspect(root, path, &s, w.Dir)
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
		s.Files[path] = file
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
