package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	openTargetTimeout   = 10 * time.Second
	maxFilePreviewBytes = 512 * 1024
	maxDirPreviewItems  = 200
)

// TargetOpener opens a local file or directory on the host machine. When line
// is greater than zero, editor-aware openers may jump directly to that line.
type TargetOpener func(ctx context.Context, path string, line int) error

var (
	errOpenUnsupported  = errors.New("opening local paths is not supported on this platform")
	errPathOutsideRoots = errors.New("target is outside the allowed project roots")
	errTargetNotRegular = errors.New("target is not a regular file or directory")
	// errOpenExternalRefused marks a target the OS opener would run rather
	// than display. Handlers map it to 403.
	errOpenExternalRefused = errors.New("refusing to open executable or application bundle externally")
)

// openExternalBlockedExts lists extensions the macOS and Linux openers may
// execute, install, or hand to a scripting host. Matching is case-insensitive
// and applies to files and directories alike (for example Foo.app bundles).
var openExternalBlockedExts = map[string]struct{}{
	".app": {}, ".command": {}, ".tool": {}, ".action": {}, ".workflow": {},
	".pkg": {}, ".mpkg": {}, ".dmg": {}, ".scpt": {}, ".applescript": {},
	".terminal": {}, ".inetloc": {}, ".webloc": {}, ".url": {}, ".desktop": {},
	".sh": {}, ".zsh": {}, ".bash": {}, ".csh": {}, ".ksh": {}, ".fish": {},
	".py": {}, ".rb": {}, ".pl": {}, ".jar": {}, ".jnlp": {},
	".exe": {}, ".bat": {}, ".cmd": {}, ".msi": {}, ".ps1": {}, ".lnk": {},
	".vbs": {}, ".hta": {}, ".scr": {}, ".appimage": {}, ".run": {},
}

// validateOpenExternalTarget refuses paths that POST /api/open must not hand
// to the OS opener: launchable or bundle extensions, and regular files with any
// execute bit set. Folders are never refused on mode, because directories
// always carry the search bit. The in-app viewer (GET /api/file) does not call
// this, so launcher scripts stay readable there. path must already be resolved.
func validateOpenExternalTarget(path string, info os.FileInfo) error {
	if _, blocked := openExternalBlockedExts[strings.ToLower(filepath.Ext(path))]; blocked {
		return fmt.Errorf("%w: %s", errOpenExternalRefused, filepath.Base(path))
	}
	if info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
		return fmt.Errorf("%w: %s", errOpenExternalRefused, filepath.Base(path))
	}
	return nil
}

var (
	hashLineRe  = regexp.MustCompile(`(?i)#L(\d+)(?:-L?(\d+))?$`)
	colonLineRe = regexp.MustCompile(`:(\d+)(?::\d+)?$`)
)

var previewImageTypes = map[string]string{
	".png": "image/png", ".apng": "image/apng", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".webp": "image/webp", ".gif": "image/gif", ".avif": "image/avif", ".bmp": "image/bmp",
	".ico": "image/x-icon", ".svg": "image/svg+xml",
}

func (s *Server) handleReadFile(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSpace(r.URL.Query().Get("target"))
	cwd := strings.TrimSpace(r.URL.Query().Get("cwd"))

	path, startLine, endLine, err := resolveOpenTargetRange(target, cwd)
	if err != nil {
		writeOpenTargetError(w, err)
		return
	}

	info, err := s.authorizeOpenTarget(path)
	if err != nil {
		writeOpenTargetError(w, err)
		return
	}

	imageType := ""
	if r.URL.Path == "/api/image" {
		imageType = previewImageTypes[strings.ToLower(filepath.Ext(path))]
		if info.IsDir() || imageType == "" {
			writeError(w, http.StatusUnsupportedMediaType, "expected an image file")
			return
		}
	}

	if info.IsDir() {
		dirEntries, err := os.ReadDir(path)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		type dirEntryResp struct {
			Name  string `json:"name"`
			Path  string `json:"path"`
			IsDir bool   `json:"isDir"`
		}
		truncated := false
		if len(dirEntries) > maxDirPreviewItems {
			dirEntries = dirEntries[:maxDirPreviewItems]
			truncated = true
		}
		items := make([]dirEntryResp, 0, len(dirEntries))
		for _, entry := range dirEntries {
			items = append(items, dirEntryResp{
				Name:  entry.Name(),
				Path:  filepath.Join(path, entry.Name()),
				IsDir: entry.IsDir(),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"path":      path,
			"name":      filepath.Base(path),
			"isDir":     true,
			"truncated": truncated,
			"entries":   items,
		})
		return
	}

	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()

	if imageType != "" {
		// Even when navigated to directly, project SVGs must never run scripts.
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
		w.Header().Set("Content-Type", imageType)
		w.Header().Set("Cache-Control", "private, no-store")
		http.ServeContent(w, r, path, info.ModTime(), f)
		return
	}

	data, err := io.ReadAll(io.LimitReader(f, maxFilePreviewBytes+1))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	truncated := len(data) > maxFilePreviewBytes
	if truncated {
		data = data[:maxFilePreviewBytes]
	}

	sample := data
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"path":    path,
			"name":    filepath.Base(path),
			"lang":    detectFileLang(path),
			"line":    startLine,
			"endLine": endLine,
			"binary":  true,
			"size":    info.Size(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"path":      path,
		"name":      filepath.Base(path),
		"lang":      detectFileLang(path),
		"line":      startLine,
		"endLine":   endLine,
		"content":   string(data),
		"truncated": truncated,
		"size":      info.Size(),
	})
}

func detectFileLang(path string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	switch ext {
	case "go", "js", "mjs", "cjs", "ts", "tsx", "jsx", "py", "rs", "rb", "sh", "bash", "zsh",
		"css", "scss", "html", "htm", "json", "yaml", "yml", "toml", "sql", "md", "markdown",
		"c", "h", "cc", "cpp", "hpp", "java", "kt", "swift", "diff", "patch", "xml":
		return ext
	default:
		base := strings.ToLower(filepath.Base(path))
		switch base {
		case "makefile", "dockerfile":
			return base
		}
		return ""
	}
}

func (s *Server) handleOpen(w http.ResponseWriter, r *http.Request) {
	if s.openTarget == nil {
		writeError(w, http.StatusNotImplemented, errOpenUnsupported.Error())
		return
	}

	var req struct {
		Target string `json:"target"`
		CWD    string `json:"cwd"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	path, line, _, err := resolveOpenTargetRange(req.Target, req.CWD)
	if err != nil {
		writeOpenTargetError(w, err)
		return
	}
	info, err := s.authorizeOpenTarget(path)
	if err != nil {
		writeOpenTargetError(w, err)
		return
	}
	// A regular file with a line number is an editor request. The opener tries
	// the editor first and applies validateOpenExternalTarget only before the
	// OS fallback, so text files keep their line-jump behavior.
	editorEligible := line > 0 && info.Mode().IsRegular()
	if !editorEligible {
		if err := validateOpenExternalTarget(path, info); err != nil {
			writeOpenTargetError(w, err)
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), openTargetTimeout)
	defer cancel()
	if err := s.openTarget(ctx, path, line); err != nil {
		if errors.Is(err, errOpenExternalRefused) {
			writeOpenTargetError(w, err)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"path": path,
		"line": line,
	})
}

// resolveOpenTargetRange turns a file:// URL, absolute path, ~/ path, or
// cwd-relative path (with optional #L123 or :123 suffix) into a clean existing
// filesystem path and line range.
func resolveOpenTargetRange(rawTarget, cwd string) (string, int, int, error) {
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return "", 0, 0, errors.New("target is required")
	}
	if strings.ContainsAny(target, "\x00\r\n") {
		return "", 0, 0, errors.New("invalid target")
	}

	if strings.HasPrefix(strings.ToLower(target), "file://") {
		return resolveFileURLRange(target, cwd)
	}

	// A plain path may legitimately contain '#'. Try the literal path first and
	// only interpret a trailing #... / #L... fragment when it does not exist.
	if resolved, err := resolveExistingPath(target, cwd); err == nil {
		return resolved, 0, 0, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", 0, 0, err
	}

	path := target
	var line, endLine int
	if m := hashLineRe.FindStringSubmatchIndex(path); m != nil {
		if n, err := strconv.Atoi(path[m[2]:m[3]]); err == nil && n > 0 {
			line = n
		}
		if m[4] >= 0 && m[5] >= 0 {
			if n2, err := strconv.Atoi(path[m[4]:m[5]]); err == nil && n2 >= line {
				endLine = n2
			}
		}
		path = path[:m[0]]
	} else if idx := strings.LastIndexByte(path, '#'); idx > strings.LastIndexByte(path, filepath.Separator) {
		// Only strip a fragment from the final path component; '#' earlier in
		// the path belongs to a directory name.
		path = path[:idx]
	}

	path = strings.TrimSpace(path)
	if path == "" {
		return "", 0, 0, errors.New("empty path")
	}

	return resolvePathWithColonLine(path, line, endLine, cwd)
}

// resolveFileURLRange parses a file:// URL, rejecting non-local hosts and
// userinfo so the URL can only name a path on this machine.
func resolveFileURLRange(target, cwd string) (string, int, int, error) {
	u, err := url.Parse(target)
	if err != nil {
		return "", 0, 0, fmt.Errorf("invalid file URL: %w", err)
	}
	if u.User != nil {
		return "", 0, 0, errors.New("file URL must not contain userinfo")
	}
	if host := u.Host; host != "" && !strings.EqualFold(host, "localhost") {
		return "", 0, 0, fmt.Errorf("unsupported file URL host %q", host)
	}
	if u.Path == "" {
		return "", 0, 0, errors.New("empty path")
	}

	var line, endLine int
	if u.Fragment != "" {
		line, endLine = parseLineFragmentRange(u.Fragment)
	}

	resolved, err := resolveExistingPath(u.Path, cwd)
	if err != nil {
		return "", 0, 0, err
	}
	return resolved, line, endLine, nil
}

// resolvePathWithColonLine resolves path, falling back to a :line(:col)
// stripped variant when the literal path does not exist.
func resolvePathWithColonLine(path string, line, endLine int, cwd string) (string, int, int, error) {
	var strippedColonLine int
	var pathWithoutColon string
	if line == 0 {
		if m := colonLineRe.FindStringSubmatchIndex(path); m != nil {
			if n, err := strconv.Atoi(path[m[2]:m[3]]); err == nil && n > 0 {
				strippedColonLine = n
				pathWithoutColon = path[:m[0]]
			}
		}
	}

	resolved, err := resolveExistingPath(path, cwd)
	if err == nil {
		return resolved, line, endLine, nil
	}
	if pathWithoutColon != "" {
		if resolved2, err2 := resolveExistingPath(pathWithoutColon, cwd); err2 == nil {
			return resolved2, strippedColonLine, 0, nil
		}
	}
	return "", 0, 0, err
}

func parseLineFragmentRange(frag string) (int, int) {
	frag = strings.TrimSpace(frag)
	if strings.HasPrefix(frag, "L") || strings.HasPrefix(frag, "l") {
		frag = frag[1:]
	}
	var end int
	if dash := strings.IndexByte(frag, '-'); dash >= 0 {
		endPart := strings.TrimSpace(frag[dash+1:])
		if strings.HasPrefix(endPart, "L") || strings.HasPrefix(endPart, "l") {
			endPart = endPart[1:]
		}
		if n2, err := strconv.Atoi(endPart); err == nil && n2 > 0 {
			end = n2
		}
		frag = frag[:dash]
	}
	start, err := strconv.Atoi(frag)
	if err != nil || start <= 0 {
		return 0, 0
	}
	if end < start {
		end = 0
	}
	return start, end
}

// resolveExistingPath expands ~, resolves relative paths against cwd, and
// returns a canonical absolute path. Symlinks are fully resolved so callers can
// compare the result against canonical roots.
func resolveExistingPath(rawPath, cwd string) (string, error) {
	p := rawPath
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	} else if !filepath.IsAbs(p) {
		base := strings.TrimSpace(cwd)
		if base == "" {
			return "", fmt.Errorf("relative path %q requires a working directory", rawPath)
		}
		p = filepath.Join(base, p)
	}

	p, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("path not found: %w", os.ErrNotExist)
		}
		return "", err
	}
	return resolved, nil
}

// authorizeOpenTarget stats a resolved path, rejects special files (devices,
// FIFOs, sockets), and confirms it lives inside a registered root.
func (s *Server) authorizeOpenTarget(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("path not found: %w", os.ErrNotExist)
		}
		return nil, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s", errTargetNotRegular, filepath.Base(path))
	}
	if !pathWithinRoots(path, s.openRoots()) {
		return nil, fmt.Errorf("%w: %s", errPathOutsideRoots, path)
	}
	return info, nil
}

// openRoots returns the canonical project roots plus every safe thread
// working directory. Roots that no longer exist are skipped.
func (s *Server) openRoots() []string {
	raw := make([]string, 0, len(s.projectRoots)+4)
	raw = append(raw, s.projectRoots...)
	if s.store != nil {
		cwds, err := s.store.ListThreadCWDs()
		if err != nil {
			s.logger.Printf("httpapi: list thread cwds for file access: %v", err)
		} else {
			// Threads saved before cwd validation may point at / or home;
			// never let those widen file access.
			for _, cwd := range cwds {
				if unsafeThreadCWD(cwd) == nil {
					raw = append(raw, cwd)
				}
			}
		}
	}

	roots := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, root := range raw {
		resolved, ok := canonicalizeExistingPath(root)
		if !ok {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		roots = append(roots, resolved)
	}
	return roots
}

func canonicalizeExistingPath(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	return resolved, true
}

// pathWithinRoots reports whether target is a root or a descendant of one.
func pathWithinRoots(target string, roots []string) bool {
	for _, root := range roots {
		if pathWithin(root, target) {
			return true
		}
	}
	return false
}

func writeOpenTargetError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, os.ErrNotExist):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errPathOutsideRoots), errors.Is(err, errOpenExternalRefused):
		writeError(w, http.StatusForbidden, err.Error())
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

func defaultTargetOpener(ctx context.Context, path string, line int) error {
	if line > 0 {
		for _, editor := range []string{"cursor", "code"} {
			if bin, err := exec.LookPath(editor); err == nil {
				cmd := exec.CommandContext(ctx, bin, "-g", fmt.Sprintf("%s:%d", path, line))
				if err := cmd.Run(); err == nil {
					return nil
				}
			}
		}
	}
	// The OS fallback runs `open`/`xdg-open`, which executes launchers and
	// bundles. Check here so no path reaches it without validation, whichever
	// caller invoked the opener.
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := validateOpenExternalTarget(path, info); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		cmd := exec.CommandContext(ctx, "open", path)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("open %q: %s", path, strings.TrimSpace(string(out)))
		}
		return nil
	case "linux":
		cmd := exec.CommandContext(ctx, "xdg-open", path)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("xdg-open %q: %s", path, strings.TrimSpace(string(out)))
		}
		return nil
	default:
		return errOpenUnsupported
	}
}
