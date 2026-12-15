package httpapi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// sensitiveHomeDirs are home-relative trees that hold credentials. A thread
// cwd becomes a /api/file and /api/open root, so none of these, nor anything
// inside them, may be one.
var sensitiveHomeDirs = []string{
	".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker",
	".config/gh", ".config/gcloud", "Library/Keychains", "Library/Cookies",
}

// unsafeThreadCWD rejects working directories that would expose far more
// than a project to file reads: the filesystem root, the home directory or
// any of its ancestors, a hidden directory directly under home, and the
// credential trees in sensitiveHomeDirs. cwd must be absolute and clean.
func unsafeThreadCWD(cwd string) error {
	home, _ := os.UserHomeDir()
	return unsafeThreadCWDFor(cwd, home)
}

func unsafeThreadCWDFor(cwd, home string) error {
	cwd = resolveCWD(cwd)
	if cwd == string(filepath.Separator) || cwd == filepath.VolumeName(cwd)+string(filepath.Separator) {
		return errors.New("cwd cannot be the filesystem root")
	}
	if home == "" {
		return nil
	}
	home = resolveCWD(home)
	// pathWithin(root, target) is inclusive: cwd is home or an ancestor of it.
	if pathWithin(cwd, home) {
		return errors.New("cwd cannot be your home directory or one of its parents; pick a project folder")
	}
	if !pathWithin(home, cwd) {
		return nil
	}
	rel, err := filepath.Rel(home, cwd)
	if err != nil {
		return nil
	}
	if !strings.ContainsRune(rel, filepath.Separator) && strings.HasPrefix(rel, ".") {
		return errors.New("cwd cannot be a hidden folder in your home directory")
	}
	for _, dir := range sensitiveHomeDirs {
		root := filepath.Join(home, filepath.FromSlash(dir))
		if pathWithin(root, cwd) {
			return errors.New("cwd cannot be inside a credentials folder (~/" + dir + ")")
		}
	}
	return nil
}

// resolveCWD canonicalizes path when it exists, so /tmp and /private/tmp, or
// a symlinked home, compare equal.
func resolveCWD(path string) string {
	if resolved, ok := canonicalizeExistingPath(path); ok {
		return resolved
	}
	return filepath.Clean(path)
}
