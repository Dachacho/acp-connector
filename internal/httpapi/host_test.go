package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAllowedHost(t *testing.T) {
	s := &Server{mcpBase: "http://mymac.local:7337"}
	tests := []struct {
		host string
		want bool
	}{
		{"127.0.0.1:7337", true},
		{"localhost:7337", true},
		{"LOCALHOST", true},
		{"[::1]:7337", true},
		{"192.168.1.20:7337", true},
		{"100.64.0.10", true},
		{"[fe80::1%25en0]:7337", true},
		{"mymac.local:7337", true},
		{"mymac.local.:7337", true},
		{"", true},
		{"evil.example:7337", false},
		{"evil.example", false},
		{"localhost.evil.example:7337", false},
		{"127.0.0.1.evil.example", false},
	}
	for _, tc := range tests {
		if got := s.allowedHost(tc.host); got != tc.want {
			t.Errorf("allowedHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

// TestDNSRebindingRejected drives the full middleware: a page on a hostile
// domain rebound to 127.0.0.1 sends its own name in Host and a matching
// Origin, which passes the same-site check, so only the Host check stops it.
func TestDNSRebindingRejected(t *testing.T) {
	env := newTestEnv(t, "")
	cases := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/threads", ""},
		{http.MethodGet, "/api/file?target=/etc/hosts", ""},
		{http.MethodPost, "/api/threads", `{"cwd":"/"}`},
		{http.MethodGet, "/", ""},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, "http://evil.example:7337"+tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "127.0.0.1:5555"
		req.Header.Set("Origin", "http://evil.example:7337")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.server.ServeHTTP(rec, req)
		if rec.Code != http.StatusMisdirectedRequest {
			t.Errorf("%s %s via rebound host = %d, want 421", tc.method, tc.path, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7337/api/threads", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	env.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback threads = %d, want 200", rec.Code)
	}
}
