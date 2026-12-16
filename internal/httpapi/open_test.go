package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// canonicalPath resolves symlinks so expectations match the canonical paths the
// file API returns (t.TempDir() lives under /var which is /private/var on macOS).
func canonicalPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("eval symlinks %q: %v", path, err)
	}
	return resolved
}

func newOpenTestServer(t *testing.T, roots []string, opener TargetOpener) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	srv := New(Config{
		Store:        st,
		Providers:    map[string]provider.Provider{},
		ProjectRoots: roots,
		OpenTarget:   opener,
	})
	t.Cleanup(func() {
		srv.Close()
		st.Close()
	})
	return srv, st
}

func postOpen(t *testing.T, srv *Server, target, cwd string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"target": target, "cwd": cwd})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7337/api/open", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func getFile(t *testing.T, srv *Server, target, cwd string) *httptest.ResponseRecorder {
	t.Helper()
	q := url.Values{"target": {target}}
	if cwd != "" {
		q.Set("cwd", cwd)
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7337/api/file?"+q.Encode(), nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestHandleOpen(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "hello.go")
	if err := os.WriteFile(filePath, []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	hashPath := filepath.Join(dir, "a#b.txt")
	if err := os.WriteFile(hashPath, []byte("hash name\n"), 0o644); err != nil {
		t.Fatalf("write hash file: %v", err)
	}

	// An outside file reachable from dir via ../ must stay forbidden.
	outsidePath := filepath.Join(filepath.Dir(dir), "open-escape-secret.txt")
	if err := os.WriteFile(outsidePath, []byte("secret\n"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	symlinkPath := filepath.Join(dir, "escape-link")
	if err := os.Symlink(outsidePath, symlinkPath); err != nil {
		t.Fatalf("create escape symlink: %v", err)
	}

	fifoPath := filepath.Join(dir, "pipe.fifo")
	fifoOK := syscall.Mkfifo(fifoPath, 0o600) == nil

	var openedPath string
	var openedLine int
	srv, _ := newOpenTestServer(t, []string{dir}, func(_ context.Context, path string, line int) error {
		openedPath = path
		openedLine = line
		return nil
	})

	type testCase struct {
		name       string
		target     string
		cwd        string
		wantStatus int
		wantPath   string
		wantLine   int
	}
	tests := []testCase{
		{
			name:       "file URL with line range",
			target:     "file://" + filePath + "#L12-L20",
			wantStatus: http.StatusOK,
			wantPath:   canonicalPath(t, filePath),
			wantLine:   12,
		},
		{
			name:       "file URL with localhost host",
			target:     "file://localhost" + filePath,
			wantStatus: http.StatusOK,
			wantPath:   canonicalPath(t, filePath),
		},
		{
			name:       "relative path with cwd and colon line",
			target:     "hello.go:42",
			cwd:        dir,
			wantStatus: http.StatusOK,
			wantPath:   canonicalPath(t, filePath),
			wantLine:   42,
		},
		{
			name:       "absolute directory",
			target:     dir,
			wantStatus: http.StatusOK,
			wantPath:   canonicalPath(t, dir),
		},
		{
			name:       "filename containing hash",
			target:     "a#b.txt",
			cwd:        dir,
			wantStatus: http.StatusOK,
			wantPath:   canonicalPath(t, hashPath),
		},
		{
			name:       "filename containing hash plus line fragment",
			target:     "a#b.txt#L3",
			cwd:        dir,
			wantStatus: http.StatusOK,
			wantPath:   canonicalPath(t, hashPath),
			wantLine:   3,
		},
		{
			name:       "missing file returns 404",
			target:     filepath.Join(dir, "does-not-exist.go"),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "empty target returns 400",
			target:     "   ",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "control char rejected",
			target:     filePath + "\nrm -rf",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "outside absolute path returns 403",
			target:     "/etc/hosts",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "parent traversal returns 403",
			target:     "../open-escape-secret.txt",
			cwd:        dir,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "symlink escape returns 403",
			target:     symlinkPath,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "file URL with remote host returns 400",
			target:     "file://evil.com/etc/hosts",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "file URL with userinfo returns 400",
			target:     "file://user:pass@localhost" + filePath,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "device file returns 400",
			target:     "/dev/null",
			wantStatus: http.StatusBadRequest,
		},
	}
	if fifoOK {
		tests = append(tests, testCase{
			name:       "named pipe returns 400",
			target:     fifoPath,
			wantStatus: http.StatusBadRequest,
		})
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			openedPath = ""
			openedLine = -1

			rec := postOpen(t, srv, tc.target, tc.cwd)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus != http.StatusOK {
				return
			}
			if openedPath != tc.wantPath {
				t.Errorf("openedPath = %q, want %q", openedPath, tc.wantPath)
			}
			if !filepath.IsAbs(openedPath) {
				t.Errorf("openedPath = %q, want absolute path", openedPath)
			}
			if openedLine != tc.wantLine {
				t.Errorf("openedLine = %d, want %d", openedLine, tc.wantLine)
			}

			var resp struct {
				OK   bool   `json:"ok"`
				Path string `json:"path"`
				Line int    `json:"line"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode json: %v", err)
			}
			if !resp.OK || resp.Path != tc.wantPath || !filepath.IsAbs(resp.Path) {
				t.Fatalf("unexpected response: %+v", resp)
			}
		})
	}
}

func TestHandleOpenRequiresRegisteredRoot(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	target := filepath.Join(other, "outside.txt")
	if err := os.WriteFile(target, []byte("outside\n"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	var opened string
	srv, _ := newOpenTestServer(t, []string{root}, func(_ context.Context, path string, _ int) error {
		opened = path
		return nil
	})

	rec := postOpen(t, srv, target, other)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if opened != "" {
		t.Fatalf("opener called for forbidden path %q", opened)
	}
}

func TestHandleReadFile(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "sample.go")
	content := "package main\n\nfunc main() {}\n"
	if err := os.WriteFile(filePath, []byte(content), 0o644); err != nil {
		t.Fatalf("write sample.go: %v", err)
	}
	binPath := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(binPath, []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01}, 0o644); err != nil {
		t.Fatalf("write blob.bin: %v", err)
	}
	hashPath := filepath.Join(dir, "a#b.txt")
	if err := os.WriteFile(hashPath, []byte("hash-content\n"), 0o644); err != nil {
		t.Fatalf("write a#b.txt: %v", err)
	}

	listDir := filepath.Join(dir, "listdir")
	if err := os.Mkdir(listDir, 0o755); err != nil {
		t.Fatalf("mkdir listdir: %v", err)
	}
	for _, name := range []string{"one.txt", "two.txt"} {
		if err := os.WriteFile(filepath.Join(listDir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	outsidePath := filepath.Join(filepath.Dir(dir), "read-escape-secret.txt")
	if err := os.WriteFile(outsidePath, []byte("secret\n"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	symlinkPath := filepath.Join(dir, "escape-link")
	if err := os.Symlink(outsidePath, symlinkPath); err != nil {
		t.Fatalf("create escape symlink: %v", err)
	}
	fifoPath := filepath.Join(dir, "pipe.fifo")
	fifoOK := syscall.Mkfifo(fifoPath, 0o600) == nil

	srv, _ := newOpenTestServer(t, []string{dir}, nil)

	t.Run("reads text file with line range", func(t *testing.T) {
		rec := getFile(t, srv, "file://"+filePath+"#L2-L3", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Path    string `json:"path"`
			Lang    string `json:"lang"`
			Line    int    `json:"line"`
			EndLine int    `json:"endLine"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		if resp.Path != canonicalPath(t, filePath) || resp.Lang != "go" || resp.Line != 2 || resp.EndLine != 3 {
			t.Fatalf("unexpected meta: %+v", resp)
		}
		if resp.Content != content {
			t.Fatalf("content = %q", resp.Content)
		}
	})

	t.Run("detects binary file", func(t *testing.T) {
		rec := getFile(t, srv, "blob.bin", dir)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Binary  bool   `json:"binary"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		if !resp.Binary || resp.Content != "" {
			t.Fatalf("expected binary=true empty content, got %+v", resp)
		}
	})

	t.Run("lists directory entries", func(t *testing.T) {
		rec := getFile(t, srv, listDir, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			IsDir   bool `json:"isDir"`
			Entries []struct {
				Name string `json:"name"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		if !resp.IsDir || len(resp.Entries) != 2 {
			t.Fatalf("unexpected dir response: %+v", resp)
		}
	})

	t.Run("missing file returns 404", func(t *testing.T) {
		rec := getFile(t, srv, "nope.go", dir)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
	})

	t.Run("filename containing hash reads literal file", func(t *testing.T) {
		rec := getFile(t, srv, "a#b.txt", dir)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		if resp.Path != canonicalPath(t, hashPath) || resp.Content != "hash-content\n" {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("hash filename with line fragment", func(t *testing.T) {
		rec := getFile(t, srv, "a#b.txt#L2", dir)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Path string `json:"path"`
			Line int    `json:"line"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		if resp.Path != canonicalPath(t, hashPath) || resp.Line != 2 {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("outside absolute path returns 403", func(t *testing.T) {
		rec := getFile(t, srv, "/etc/hosts", "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("parent traversal returns 403", func(t *testing.T) {
		rec := getFile(t, srv, "../read-escape-secret.txt", dir)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("symlink escape returns 403", func(t *testing.T) {
		rec := getFile(t, srv, symlinkPath, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("file URL with remote host returns 400", func(t *testing.T) {
		rec := getFile(t, srv, "file://evil.com/etc/hosts", "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("device file returns 400", func(t *testing.T) {
		rec := getFile(t, srv, "/dev/null", "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
		}
	})

	if fifoOK {
		t.Run("named pipe returns 400", func(t *testing.T) {
			rec := getFile(t, srv, fifoPath, "")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestHandleReadFileThreadCWD(t *testing.T) {
	threadDir := t.TempDir()
	filePath := filepath.Join(threadDir, "thread-file.txt")
	if err := os.WriteFile(filePath, []byte("thread content\n"), 0o644); err != nil {
		t.Fatalf("write thread file: %v", err)
	}

	srv, st := newOpenTestServer(t, nil, nil)
	if _, err := st.CreateThread(store.CreateThreadParams{CWD: threadDir}); err != nil {
		t.Fatalf("create thread: %v", err)
	}

	for _, tc := range []struct {
		name   string
		target string
		cwd    string
	}{
		{name: "absolute target", target: filePath},
		{name: "relative target with cwd", target: "thread-file.txt", cwd: threadDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := getFile(t, srv, tc.target, tc.cwd)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			var resp struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode json: %v", err)
			}
			if resp.Path != canonicalPath(t, filePath) || resp.Content != "thread content\n" {
				t.Fatalf("unexpected response: %+v", resp)
			}
		})
	}
}

// TestOpenRefusesExecutableAndBundleTargets covers F04: POST /api/open must not
// hand launchers, bundles, or executables to the OS opener, including through a
// symlink, while plain documents and folders still open. GET /api/file keeps
// reading the same launcher text for the in-app viewer.
func TestOpenRefusesExecutableAndBundleTargets(t *testing.T) {
	dir := t.TempDir()
	writeMode := func(name string, mode os.FileMode) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho hi\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod %s: %v", name, err)
		}
		return p
	}

	commandFile := writeMode("run.command", 0o644)
	desktopFile := writeMode("launch.desktop", 0o644)
	execNoExt := writeMode("deploy", 0o755)
	shFile := writeMode("setup.sh", 0o755)
	appBundle := filepath.Join(dir, "Tool.app")
	if err := os.Mkdir(appBundle, 0o755); err != nil {
		t.Fatalf("mkdir app bundle: %v", err)
	}
	aliasLink := filepath.Join(dir, "alias.txt")
	if err := os.Symlink(commandFile, aliasLink); err != nil {
		t.Fatalf("create launcher symlink: %v", err)
	}
	notesFile := writeMode("notes.md", 0o644)
	textFile := writeMode("readme.txt", 0o644)
	goFile := writeMode("main.go", 0o644)

	var opened []string
	srv, _ := newOpenTestServer(t, []string{dir}, func(_ context.Context, path string, _ int) error {
		opened = append(opened, path)
		return nil
	})

	refused := []struct {
		name   string
		target string
	}{
		{name: ".command file", target: commandFile},
		{name: ".desktop file", target: desktopFile},
		{name: "0755 executable without extension", target: execNoExt},
		{name: "0755 shell script", target: shFile},
		{name: ".app bundle directory", target: appBundle},
		{name: "symlink to .command", target: aliasLink},
	}
	for _, tc := range refused {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			rec := postOpen(t, srv, tc.target, dir)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "refusing to open executable or application bundle externally") {
				t.Errorf("body = %s, want refusal message", rec.Body.String())
			}
		})
	}

	allowed := []struct {
		name   string
		target string
	}{
		{name: "markdown document", target: notesFile},
		{name: "text document", target: textFile},
		{name: "go source", target: goFile},
		{name: "plain folder", target: dir},
	}
	for _, tc := range allowed {
		t.Run("opens "+tc.name, func(t *testing.T) {
			rec := postOpen(t, srv, tc.target, dir)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
		})
	}

	if len(opened) != len(allowed) {
		t.Fatalf("opener calls = %d (%v), want %d; refused targets must never reach the opener", len(opened), opened, len(allowed))
	}
	for _, path := range opened {
		if strings.HasSuffix(path, ".command") || strings.HasSuffix(path, ".app") || path == execNoExt || path == shFile {
			t.Errorf("opener received refused target %q", path)
		}
	}

	t.Run("in-app viewer still reads launcher text", func(t *testing.T) {
		rec := getFile(t, srv, commandFile, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "echo hi") {
			t.Errorf("viewer body missing script content: %s", rec.Body.String())
		}
	})
}

// TestReadFileAllowsLauncherText confirms the viewer path is not narrowed by
// the open-externally policy: a 0755 shell script reads as normal text.
func TestReadFileAllowsLauncherText(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "tool.sh")
	if err := os.WriteFile(script, []byte("echo ok\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatalf("chmod script: %v", err)
	}
	srv, _ := newOpenTestServer(t, []string{dir}, nil)

	rec := getFile(t, srv, script, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		Content string `json:"content"`
		Binary  bool   `json:"binary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if resp.Binary || resp.Content != "echo ok\n" {
		t.Fatalf("unexpected viewer response: %+v", resp)
	}
}

// TestOpenEditorLineRequestsReachOpener checks that a line-numbered request for
// a regular file is still handed to the opener, so an editor can open it. The
// strict check then runs only on the OS fallback (see the test below).
func TestOpenEditorLineRequestsReachOpener(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "setup.sh")
	if err := os.WriteFile(script, []byte("echo hi\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatalf("chmod script: %v", err)
	}

	var gotLine int
	var gotPath string
	srv, _ := newOpenTestServer(t, []string{dir}, func(_ context.Context, path string, line int) error {
		gotPath, gotLine = path, line
		return nil
	})

	rec := postOpen(t, srv, script+":2", dir)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if gotPath != canonicalPath(t, script) || gotLine != 2 {
		t.Fatalf("opener got (%q, %d), want (%q, 2)", gotPath, gotLine, canonicalPath(t, script))
	}
}

// TestDefaultOpenerRefusesLauncherWithoutEditor checks the OS fallback guard.
// With PATH emptied no editor resolves, so a launcher must be refused before
// `open` or `xdg-open` is started.
func TestDefaultOpenerRefusesLauncherWithoutEditor(t *testing.T) {
	dir := t.TempDir()
	command := filepath.Join(dir, "run.command")
	if err := os.WriteFile(command, []byte("#!/bin/sh\necho pwned\n"), 0o644); err != nil {
		t.Fatalf("write command: %v", err)
	}
	t.Setenv("PATH", "")

	for _, line := range []int{0, 7} {
		err := defaultTargetOpener(context.Background(), command, line)
		if !errors.Is(err, errOpenExternalRefused) {
			t.Fatalf("line %d: err = %v, want errOpenExternalRefused", line, err)
		}
	}
}

func TestImagePreview(t *testing.T) {
	root := t.TempDir()
	srv, _ := newOpenTestServer(t, []string{root}, nil)
	svg := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"><script>alert(1)</script></svg>")
	for _, path := range []string{"plot.SVG", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(root, path), svg, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "outside.svg")); err != nil {
		t.Fatal(err)
	}
	for target, status := range map[string]int{
		"plot.SVG": http.StatusOK, "notes.txt": http.StatusUnsupportedMediaType,
		"outside.svg": http.StatusForbidden, ".": http.StatusUnsupportedMediaType,
	} {
		q := url.Values{"target": {target}, "cwd": {root}}
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7337/api/image?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Errorf("%s: got %d, want %d", target, rec.Code, status)
		}
		if status == http.StatusOK && (!bytes.Equal(rec.Body.Bytes(), svg) ||
			rec.Header().Get("Content-Type") != "image/svg+xml" ||
			!strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox")) {
			t.Errorf("unexpected image response: %v", rec.Header())
		}
	}
}
