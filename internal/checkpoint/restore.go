package checkpoint

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Restore checks every source and backup before journaling the operation.
// A resumed operation accepts files already at their destination, but never
// a third version. The journal is cleared by the caller only after success.
func (w Workspace) Restore(ctx context.Context, state string, changes []Change, undo, resume bool, journal func() error) error {
	current, _, err := w.state(ctx)
	if err != nil || current != state {
		return fmt.Errorf("branch, HEAD or staging area changed")
	}
	root, err := os.OpenRoot(w.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	var pending []Change
	for _, c := range changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if undo {
			c.Before, c.After = c.After, c.Before
		}
		f, err := inspect(root, c.Path, nil, "")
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
			if version.Hash != "" {
				if err := w.copyBlob(version, nil); err != nil {
					return err
				}
			}
		}
		pending = append(pending, c)
	}
	if current, _, err := w.state(ctx); err != nil || current != state {
		return fmt.Errorf("Git state changed during verification")
	}
	if err := journal(); err != nil {
		return err
	}
	for _, c := range pending {
		if err := w.apply(root, c); err != nil {
			return err
		}
	}
	return nil
}

func (w Workspace) copyBlob(file File, dst io.Writer) error {
	if len(file.Hash) != 64 || filepath.Base(file.Hash) != file.Hash {
		return fmt.Errorf("invalid backup hash")
	}
	f, err := os.Open(filepath.Join(w.Dir, file.Hash))
	if err != nil {
		return fmt.Errorf("missing checkpoint data")
	}
	defer f.Close()
	hash, _, err := fingerprint(f, dst)
	if err != nil {
		return err
	}
	if hash != file.Hash {
		return fmt.Errorf("damaged checkpoint data")
	}
	return nil
}

func (w Workspace) apply(root *os.Root, c Change) error {
	var tmp string
	if c.Before.Hash != "" {
		dir := filepath.Dir(c.Path)
		if err := root.MkdirAll(dir, 0755); err != nil {
			return err
		}
		tmp = filepath.Join(dir, ".acp-restore-"+rand.Text())
		f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		defer root.Remove(tmp)
		err = w.copyBlob(c.Before, f)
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
	actual, err := inspect(root, c.Path, nil, "")
	if err != nil || actual != c.After {
		return fmt.Errorf("%s changed during restore", c.Path)
	}
	if tmp == "" {
		return root.Remove(c.Path)
	}
	if c.After.Hash == "" {
		return root.Link(tmp, c.Path)
	}
	return root.Rename(tmp, c.Path)
}
