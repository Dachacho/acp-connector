package checkpoint

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Restore checks every source and backup before journaling the operation.
// A resumed operation accepts files already at their destination, but never
// a third version. The journal is cleared by the caller only after success.
func (w Workspace) Restore(ctx context.Context, state string, changes []Change, undo, resume bool, journal func() error) error {
	current, err := w.stateHash(ctx)
	if err != nil || current != state {
		return fmt.Errorf("branch, HEAD or staging area changed")
	}
	root, err := os.OpenRoot(w.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	buf := make([]byte, copyBufferSize)
	checked := make(map[string]struct{}, 64)
	verified := make(map[string]bool)
	var pending []Change
	for _, c := range changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if undo {
			c.Before, c.After = c.After, c.Before
		}
		f, err := inspect(root, c.Path, nil, "", buf, checked)
		if err != nil {
			return fmt.Errorf("cannot verify %s: %w", c.Path, err)
		}
		if resume && f == c.Before {
			continue
		}
		if f != c.After {
			return fmt.Errorf("newer changes in %s — restore blocked", c.Path)
		}
		for _, version := range []File{c.Before, c.After} {
			if version.Hash == "" || verified[version.Hash] {
				continue
			}
			if err := w.copyBlob(buf, version, nil, true); err != nil {
				return err
			}
			verified[version.Hash] = true
		}
		pending = append(pending, c)
	}
	if current, err := w.stateHash(ctx); err != nil || current != state {
		return fmt.Errorf("git state changed during verification")
	}
	if err := journal(); err != nil {
		return err
	}
	for _, c := range pending {
		if err := w.apply(root, c, buf, verified); err != nil {
			return err
		}
	}
	return nil
}

func (w Workspace) copyBlob(buf []byte, file File, dst io.Writer, verify bool) error {
	if len(file.Hash) != 64 || filepath.Base(file.Hash) != file.Hash {
		return fmt.Errorf("invalid backup hash")
	}
	f, err := os.Open(filepath.Join(w.Dir, file.Hash))
	if err != nil {
		return fmt.Errorf("missing checkpoint data")
	}
	defer f.Close()
	if !verify {
		if _, err := io.Copy(dst, f); err != nil {
			return err
		}
		return nil
	}
	hash, _, err := fingerprint(buf, f, dst)
	if err != nil {
		return err
	}
	if hash != file.Hash {
		return fmt.Errorf("damaged checkpoint data")
	}
	return nil
}

// apply never reuses directory checks from the verification phase: the agent
// can swap a directory for a symlink (e.g. sub -> .git) while the journal is
// written. Each parent component is opened one at a time through a handle
// whose identity must match a fresh Lstat of a real directory, so later
// writes are anchored to that handle and never follow a swapped symlink. The
// whole path is re-verified again right before the temp file is created and
// right before the final rename, link or removal.
func (w Workspace) apply(root *os.Root, c Change, buf []byte, verified map[string]bool) error {
	if err := safePath(root, c.Path, make(map[string]struct{})); err != nil {
		return fmt.Errorf("cannot restore %s: %w", c.Path, err)
	}
	dir, name := filepath.Dir(c.Path), filepath.Base(c.Path)
	parent, err := openDir(root, dir, c.Before.Hash != "")
	if err != nil {
		return fmt.Errorf("%s changed during restore: %w", c.Path, err)
	}
	defer parent.Close()
	var tmp string
	if c.Before.Hash != "" {
		if err := sameDir(root, dir, parent); err != nil {
			return fmt.Errorf("%s changed during restore: %w", c.Path, err)
		}
		tmp = ".acp-restore-" + rand.Text()
		f, err := parent.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		defer parent.Remove(tmp)
		err = w.copyBlob(buf, c.Before, f, !verified[c.Before.Hash])
		if err == nil {
			err = f.Chmod(c.Before.Mode.Perm())
		}
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	actual, err := inspect(parent, name, nil, "", buf, make(map[string]struct{}))
	if err != nil || actual != c.After {
		return fmt.Errorf("%s changed during restore", c.Path)
	}
	if err := sameDir(root, dir, parent); err != nil {
		return fmt.Errorf("%s changed during restore: %w", c.Path, err)
	}
	if tmp == "" {
		return parent.Remove(name)
	}
	if c.After.Hash == "" {
		return parent.Link(tmp, name)
	}
	return parent.Rename(tmp, name)
}

// openDir opens dir beneath root one component at a time, optionally creating
// missing components. Symlinks and .git components are refused, and each
// opened handle must be the same directory a fresh Lstat just saw, so a
// concurrent swap to a symlink is detected rather than followed.
func openDir(root *os.Root, dir string, create bool) (*os.Root, error) {
	cur, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	if dir == "." {
		return cur, nil
	}
	for part := range strings.SplitSeq(dir, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			cur.Close()
			return nil, fmt.Errorf("unsafe directory: %s", dir)
		}
		info, err := cur.Lstat(part)
		if errors.Is(err, os.ErrNotExist) && create {
			if err = cur.Mkdir(part, 0755); err != nil && !errors.Is(err, os.ErrExist) {
				cur.Close()
				return nil, err
			}
			info, err = cur.Lstat(part)
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			cur.Close()
			return nil, fmt.Errorf("unsafe directory: %s", dir)
		}
		next, err := cur.OpenRoot(part)
		cur.Close()
		if err != nil {
			return nil, err
		}
		opened, err := next.Stat(".")
		if err != nil || !os.SameFile(info, opened) {
			next.Close()
			return nil, fmt.Errorf("unsafe directory: %s", dir)
		}
		cur = next
	}
	return cur, nil
}

// sameDir freshly re-walks dir with Lstat (no cached checks), rejecting
// symlinks and .git components, and confirms it still names the directory
// held open by parent.
func sameDir(root *os.Root, dir string, parent *os.Root) error {
	held, err := parent.Stat(".")
	if err != nil {
		return err
	}
	var info os.FileInfo
	if dir == "." {
		info, err = root.Stat(".")
	} else {
		for p := dir; p != "."; p = filepath.Dir(p) {
			if strings.EqualFold(filepath.Base(p), ".git") {
				return fmt.Errorf("unsafe directory: %s", p)
			}
			i, err := root.Lstat(p)
			if err != nil || !i.IsDir() || i.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("unsafe directory: %s", p)
			}
			if p == dir {
				info = i
			}
		}
	}
	if err != nil || info == nil || !os.SameFile(info, held) {
		return fmt.Errorf("unsafe directory: %s", dir)
	}
	return nil
}
