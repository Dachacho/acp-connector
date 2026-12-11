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

var errOpenUnsupported = errors.New("opening local paths is not supported on this platform")

var (
	hashLineRe  = regexp.MustCompile(`(?i)#L(\d+)(?:-L?(\d+))?$`)
	colonLineRe = regexp.MustCompile(`:(\d+)(?::\d+)?$`)
)

func (s *Server) handleReadFile(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSpace(r.URL.Query().Get("target"))
	cwd := strings.TrimSpace(r.URL.Query().Get("cwd"))

	path, startLine, endLine, err := resolveOpenTargetRange(target, cwd)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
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

	path, line, err := resolveOpenTarget(req.Target, req.CWD)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), openTargetTimeout)
	defer cancel()
	if err := s.openTarget(ctx, path, line); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"path": path,
		"line": line,
	})
}

// resolveOpenTarget turns a file:// URL, absolute path, ~/ path, or cwd-relative
// path (with optional #L123 or :123 suffix) into a clean existing filesystem path.
func resolveOpenTarget(rawTarget, cwd string) (string, int, error) {
	path, start, _, err := resolveOpenTargetRange(rawTarget, cwd)
	return path, start, err
}

func resolveOpenTargetRange(rawTarget, cwd string) (string, int, int, error) {
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return "", 0, 0, errors.New("target is required")
	}
	if strings.ContainsAny(target, "\x00\r\n") {
		return "", 0, 0, errors.New("invalid target")
	}

	var path string
	var line, endLine int

	if strings.HasPrefix(strings.ToLower(target), "file://") {
		u, err := url.Parse(target)
		if err != nil {
			return "", 0, 0, fmt.Errorf("invalid file URL: %w", err)
		}
		path = u.Path
		if u.Fragment != "" {
			line, endLine = parseLineFragmentRange(u.Fragment)
		}
	} else {
		path = target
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
		} else if idx := strings.IndexByte(path, '#'); idx >= 0 {
			path = path[:idx]
		}
	}

	path = strings.TrimSpace(path)
	if path == "" {
		return "", 0, 0, errors.New("empty path")
	}

	// Only strip :line(:col) if the raw path does not itself exist on disk.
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
	p = filepath.Clean(p)
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("path not found: %w", os.ErrNotExist)
	}
	return p, nil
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
