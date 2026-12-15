package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Dachacho/acp-connector/internal/store"
)

func TestUnsafeThreadCWD(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "Users", "me")
	for _, dir := range []string{
		"Desktop/proj", ".ssh/keys", ".config/gh", ".config/nvim", ".dotfiles",
		"Library/Keychains", "dev/.hidden",
	} {
		if err := os.MkdirAll(filepath.Join(home, filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		cwd  string
		safe bool
	}{
		{"/", false},
		{home, false},
		{filepath.Join(base, "Users"), false},
		{base, false},
		{filepath.Join(home, ".ssh"), false},
		{filepath.Join(home, ".ssh/keys"), false},
		{filepath.Join(home, ".dotfiles"), false},
		{filepath.Join(home, ".config"), false},
		{filepath.Join(home, ".config/gh"), false},
		{filepath.Join(home, "Library/Keychains"), false},
		{filepath.Join(home, "Desktop/proj"), true},
		{filepath.Join(home, "Desktop"), true},
		{filepath.Join(home, ".config/nvim"), true},
		{filepath.Join(home, "dev/.hidden"), true},
		{filepath.Join(home, "not-created-yet"), true},
		{"/opt/elsewhere", true},
	}
	for _, tc := range tests {
		err := unsafeThreadCWDFor(tc.cwd, home)
		if (err == nil) != tc.safe {
			t.Errorf("unsafeThreadCWDFor(%q) = %v, want safe=%v", tc.cwd, err, tc.safe)
		}
	}
}

func TestCreateThreadRejectsUnsafeCWD(t *testing.T) {
	env := newTestEnv(t, "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	for _, cwd := range []string{"/", home, filepath.Dir(home)} {
		resp := env.do(t, http.MethodPost, "/api/threads", map[string]any{"cwd": cwd}, "")
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("create thread cwd=%q status = %d, want 400", cwd, resp.StatusCode)
		}
	}
	resp := env.do(t, http.MethodPost, "/api/threads", map[string]any{"cwd": t.TempDir()}, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("create thread in temp dir status = %d", resp.StatusCode)
	}
}

// A thread stored before validation existed must not turn / into a file root.
func TestOpenRootsSkipsLegacyUnsafeCWD(t *testing.T) {
	srv, st := newOpenTestServer(t, nil, nil)
	if _, err := st.CreateThread(store.CreateThreadParams{CWD: "/"}); err != nil {
		t.Fatalf("create thread: %v", err)
	}
	rec := getFile(t, srv, "/etc/hosts", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read /etc/hosts via legacy / thread = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
}
