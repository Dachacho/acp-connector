package main

import (
	"context"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestMCPBaseURL(t *testing.T) {
	tests := []struct {
		addr string
		want string
	}{
		{addr: "127.0.0.1:7337", want: "http://127.0.0.1:7337"},
		{addr: ":7337", want: "http://127.0.0.1:7337"},
		{addr: "0.0.0.0:7337", want: "http://127.0.0.1:7337"},
		{addr: "[::]:7337", want: "http://127.0.0.1:7337"},
		{addr: "[::1]:7337", want: "http://[::1]:7337"},
		{addr: "localhost:7337", want: "http://localhost:7337"},
		{addr: "bad", want: "http://bad"},
	}
	for _, tc := range tests {
		if got := mcpBaseURL(tc.addr); got != tc.want {
			t.Errorf("mcpBaseURL(%q) = %q, want %q", tc.addr, got, tc.want)
		}
	}
}

func TestDatabaseLock(t *testing.T) {
	path := t.TempDir() + "/state.db"
	first, err := lockDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := lockDatabase(path); err == nil {
		second.Close()
		first.Close()
		t.Fatal("second daemon acquired lock")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := lockDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}

func TestParseConfigMobilePrecedence(t *testing.T) {
	unsetEnv := func(t *testing.T, key string) {
		t.Helper()
		old, ok := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		t.Cleanup(func() {
			if ok {
				_ = os.Setenv(key, old)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
	cases := []struct {
		name       string
		envValue   string
		envSet     bool
		args       []string
		wantMobile string
		wantExpl   bool
	}{
		{"unset", "", false, nil, "off", false},
		{"env lan", "lan", true, nil, "lan", true},
		{"env off", "off", true, nil, "off", true},
		{"empty env is unset", "  ", true, nil, "off", false},
		{"flag tailscale", "", false, []string{"--mobile=tailscale"}, "tailscale", true},
		{"flag off beats env", "lan", true, []string{"--mobile=off"}, "off", true},
		{"flag lan beats env off", "off", true, []string{"--mobile=lan"}, "lan", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envSet {
				t.Setenv("ACP_CONNECTOR_MOBILE", tc.envValue)
			} else {
				unsetEnv(t, "ACP_CONNECTOR_MOBILE")
			}
			oldFlags := flag.CommandLine
			oldArgs := os.Args
			flag.CommandLine = flag.NewFlagSet("test", flag.ContinueOnError)
			os.Args = append([]string{"acp-connector"}, tc.args...)
			t.Cleanup(func() {
				flag.CommandLine = oldFlags
				os.Args = oldArgs
			})
			cfg := parseConfig()
			if cfg.Mobile != tc.wantMobile {
				t.Fatalf("Mobile = %q, want %q", cfg.Mobile, tc.wantMobile)
			}
			if cfg.MobileExplicit != tc.wantExpl {
				t.Fatalf("MobileExplicit = %v, want %v", cfg.MobileExplicit, tc.wantExpl)
			}
		})
	}
}

func TestProbeOpenCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pass, _ := r.BasicAuth(); pass != "right" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	notFound := httptest.NewServer(http.NotFoundHandler())
	defer notFound.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL
	down.Close()

	cases := []struct {
		name, url, password string
		want                openCodeProbe
		wantStatus          int
	}{
		{"accepted", srv.URL, "right", openCodeUp, http.StatusOK},
		{"unauthorized", srv.URL, "wrong", openCodeRejected, http.StatusUnauthorized},
		{"not opencode", notFound.URL, "right", openCodeRejected, http.StatusNotFound},
		{"down", downURL, "right", openCodeDown, 0},
		{"malformed url", "http://[::1", "right", openCodeInvalidURL, 0},
		{"missing scheme", "127.0.0.1:4096", "right", openCodeInvalidURL, 0},
		{"empty url", "", "right", openCodeInvalidURL, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, status := probeOpenCode(context.Background(), tc.url, tc.password)
			if got != tc.want || status != tc.wantStatus {
				t.Fatalf("probeOpenCode = (%v, %d), want (%v, %d)", got, status, tc.want, tc.wantStatus)
			}
		})
	}
}
