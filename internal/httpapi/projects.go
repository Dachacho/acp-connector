package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	// folderPickerTimeout bounds the native Finder dialog so a forgotten
	// dialog never pins a request forever.
	folderPickerTimeout = 2 * time.Minute
	// projectScanDepth walks into subdirectories up to this many levels below
	// each root: depth 1 = children, depth 2 = grandchildren.
	projectScanDepth = 2
	// maxProjectEntries caps auto-discovered repositories.
	maxProjectEntries = 50
)

// defaultProjectRootNames are joined with the user's home directory on startup.
var defaultProjectRootNames = []string{
	"Desktop", "Projects", "Developer", "code", "src", "workspace",
}

// FolderPicker opens a native folder chooser. cancelled is true when the user
// dismissed the dialog without picking anything.
type FolderPicker func(ctx context.Context) (path string, cancelled bool, err error)

// errFolderPickerUnsupported is reported when no native picker exists for the
// current platform.
var errFolderPickerUnsupported = errors.New("folder picker is not supported on this platform")

// projectEntry is one selectable project directory.
type projectEntry struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Recent bool   `json:"recent"`
	IsGit  bool   `json:"isGit"`
}

func (s *Server) handleListProjects(w http.ResponseWriter, _ *http.Request) {
	projects := make([]projectEntry, 0, 16)
	seen := make(map[string]bool)

	add := func(path string, recent bool) bool {
		clean := cleanProjectPath(path)
		if clean == "" || seen[clean] {
			return true
		}
		info, err := os.Stat(clean)
		if err != nil || !info.IsDir() {
			return true
		}
		if len(projects) >= maxProjectEntries {
			return false
		}
		seen[clean] = true
		projects = append(projects, projectEntry{
			Path:   clean,
			Name:   filepath.Base(clean),
			Recent: recent,
			IsGit:  isGitRepo(clean),
		})
		return true
	}

	threads, err := s.listThreads()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, thread := range threads {
		path := thread.CWD
		if thread.WorktreeRepo != nil && strings.TrimSpace(*thread.WorktreeRepo) != "" {
			path = *thread.WorktreeRepo
		}
		add(path, true)
	}

	discovered := make([]string, 0, maxProjectEntries)
	for _, root := range s.projectRoots {
		discovered = append(discovered, discoverRepos(root, projectScanDepth, maxProjectEntries-len(discovered))...)
		if len(discovered) >= maxProjectEntries {
			break
		}
	}
	sort.Strings(discovered)
	for _, path := range discovered {
		if !add(path, false) {
			break
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

// discoverRepos finds git repositories at depth 1..depth below root, skipping
// hidden directories and node_modules. It never descends into a repository.
func discoverRepos(root string, depth, limit int) []string {
	root = cleanProjectPath(root)
	if root == "" || limit <= 0 {
		return nil
	}
	repos := make([]string, 0, limit)

	var walk func(dir string, level int)
	walk = func(dir string, level int) {
		if len(repos) >= limit {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if len(repos) >= limit {
				return
			}
			if !entry.IsDir() {
				continue
			}
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" {
				continue
			}
			child := filepath.Join(dir, name)
			if isGitRepo(child) {
				repos = append(repos, child)
				continue
			}
			if level < depth {
				walk(child, level+1)
			}
		}
	}
	walk(root, 1)

	return repos
}

func isGitRepo(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

// cleanProjectPath normalizes a user- or discovery-provided directory path.
func cleanProjectPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return ""
	}
	return clean
}

func (s *Server) handlePickFolder(w http.ResponseWriter, r *http.Request) {
	picker := s.pickFolder
	if picker == nil {
		writeError(w, http.StatusNotImplemented, "folder picker is not supported on "+runtime.GOOS)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), folderPickerTimeout)
	defer cancel()

	path, cancelled, err := picker(ctx)
	if err != nil {
		if errors.Is(err, errFolderPickerUnsupported) {
			writeError(w, http.StatusNotImplemented, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cancelled || strings.TrimSpace(path) == "" {
		writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": cleanPickedPath(path)})
}

// cleanPickedPath drops the trailing slash osascript appends, except for "/".
func cleanPickedPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	return filepath.Clean(path)
}

// darwinFolderPicker shows the native macOS "Select project folder" dialog.
func darwinFolderPicker(ctx context.Context) (string, bool, error) {
	script := `POSIX path of (choose folder with prompt "Select project folder")`
	out, err := exec.CommandContext(ctx, "osascript", "-e", script).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if isFolderPickerCancel(text) || isFolderPickerCancel(err.Error()) {
			return "", true, nil
		}
		if ctx.Err() != nil {
			return "", false, fmt.Errorf("folder picker: %w", ctx.Err())
		}
		message := text
		if message == "" {
			message = err.Error()
		}
		return "", false, fmt.Errorf("folder picker: %s", message)
	}
	if text == "" {
		return "", true, nil
	}
	return text, false, nil
}

// isFolderPickerCancel recognizes osascript's -128 "User canceled" error.
func isFolderPickerCancel(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "-128") || strings.Contains(lower, "user cancel")
}
