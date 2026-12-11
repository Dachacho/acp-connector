package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

func TestHandleOpen(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "hello.go")
	if err := os.WriteFile(filePath, []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var openedPath string
	var openedLine int
	srv := New(Config{
		Store:     st,
		Providers: map[string]provider.Provider{},
		OpenTarget: func(_ context.Context, path string, line int) error {
			openedPath = path
			openedLine = line
			return nil
		},
	})
	defer srv.Close()

	tests := []struct {
		name       string
		target     string
		cwd        string
		wantStatus int
		wantPath   string
		wantLine   int
	}{
		{
			name:       "file URL with line range",
			target:     "file://" + filePath + "#L12-L20",
			wantStatus: http.StatusOK,
			wantPath:   filePath,
			wantLine:   12,
		},
		{
			name:       "relative path with cwd and colon line",
			target:     "hello.go:42",
			cwd:        dir,
			wantStatus: http.StatusOK,
			wantPath:   filePath,
			wantLine:   42,
		},
		{
			name:       "absolute directory",
			target:     dir,
			wantStatus: http.StatusOK,
			wantPath:   dir,
			wantLine:   0,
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
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			openedPath = ""
			openedLine = -1

			body, _ := json.Marshal(map[string]string{
				"target": tc.target,
				"cwd":    tc.cwd,
			})
			req := httptest.NewRequest(http.MethodPost, "/api/open", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus == http.StatusOK {
				if openedPath != tc.wantPath {
					t.Errorf("openedPath = %q, want %q", openedPath, tc.wantPath)
				}
				if openedLine != tc.wantLine {
					t.Errorf("openedLine = %d, want %d", openedLine, tc.wantLine)
				}
			}
		})
	}
}

func TestHandleReadFile(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "sample.go")
	if err := os.WriteFile(filePath, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write sample.go: %v", err)
	}
	binPath := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(binPath, []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01}, 0o644); err != nil {
		t.Fatalf("write blob.bin: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	srv := New(Config{
		Store:     st,
		Providers: map[string]provider.Provider{},
	})
	defer srv.Close()

	t.Run("reads text file with line range", func(t *testing.T) {
		q := url.Values{"target": {"file://" + filePath + "#L2-L3"}}
		req := httptest.NewRequest(http.MethodGet, "/api/file?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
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
		if resp.Path != filePath || resp.Lang != "go" || resp.Line != 2 || resp.EndLine != 3 {
			t.Fatalf("unexpected meta: %+v", resp)
		}
		if resp.Content != "package main\n\nfunc main() {}\n" {
			t.Fatalf("content = %q", resp.Content)
		}
	})

	t.Run("detects binary file", func(t *testing.T) {
		q := url.Values{"target": {"blob.bin"}, "cwd": {dir}}
		req := httptest.NewRequest(http.MethodGet, "/api/file?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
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
		q := url.Values{"target": {dir}}
		req := httptest.NewRequest(http.MethodGet, "/api/file?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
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
		q := url.Values{"target": {"nope.go"}, "cwd": {dir}}
		req := httptest.NewRequest(http.MethodGet, "/api/file?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
	})
}
