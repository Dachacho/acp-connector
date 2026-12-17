package main

import (
	"bytes"
	"context"
	"flag"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
				t.Setenv("RAMEN_MOBILE", tc.envValue)
			} else {
				unsetEnv(t, "RAMEN_MOBILE")
				unsetEnv(t, "ACP_CONNECTOR_MOBILE")
			}
			oldFlags := flag.CommandLine
			oldArgs := os.Args
			flag.CommandLine = flag.NewFlagSet("test", flag.ContinueOnError)
			os.Args = append([]string{"ramen"}, tc.args...)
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

func TestIsLoopbackListenAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:7337":      true,
		"127.1.2.3:7337":      true,
		"[::1]:7337":          true,
		"localhost:7337":      true,
		"LOCALHOST:7337":      true,
		"":                    false,
		":7337":               false,
		"0.0.0.0:7337":        false,
		"[::]:7337":           false,
		"192.168.1.20:7337":   false,
		"100.64.0.10:7337":    false,
		"mymac.local:7337":    false,
		"localhost.evil:7337": false,
	}
	for addr, want := range cases {
		if got := isLoopbackListenAddr(addr); got != want {
			t.Errorf("isLoopbackListenAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestCheckListenAuth(t *testing.T) {
	strong := strings.Repeat("x", minTokenLength)
	cases := []struct {
		name    string
		cfg     config
		wantErr string
	}{
		{"loopback without token", config{Addr: "127.0.0.1:7337"}, ""},
		{"loopback no-auth", config{Addr: "127.0.0.1:7337", NoAuth: true}, ""},
		{"loopback short token", config{Addr: "127.0.0.1:7337", Token: "short"}, ""},
		{"wildcard without token", config{Addr: "0.0.0.0:7337"}, "RAMEN_TOKEN"},
		{"empty host without token", config{Addr: ":7337"}, "without a token"},
		{"lan without token", config{Addr: "192.168.1.20:7337"}, "--mobile lan"},
		{"wildcard short token", config{Addr: "0.0.0.0:7337", Token: "short"}, "too short"},
		{"wildcard no-auth", config{Addr: "0.0.0.0:7337", NoAuth: true, Token: strong}, "--no-auth"},
		{"wildcard strong token", config{Addr: "0.0.0.0:7337", Token: strong}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkListenAuth(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("checkListenAuth = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("checkListenAuth = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestEnsureLoopbackTokenGeneratesPrivateFile(t *testing.T) {
	dir := t.TempDir()
	var logs bytes.Buffer
	logger := log.New(&logs, "", 0)
	cfg := config{Addr: "127.0.0.1:7337", DB: filepath.Join(dir, "state.db")}
	if err := ensureLoopbackToken(&cfg, logger); err != nil {
		t.Fatalf("ensureLoopbackToken: %v", err)
	}
	if len(cfg.Token) != 64 {
		t.Fatalf("generated token length = %d, want 64 hex chars", len(cfg.Token))
	}
	path := filepath.Join(dir, tokenFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("token file mode = %o, want 600", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != cfg.Token {
		t.Fatal("token file does not hold the configured token")
	}
	if strings.Contains(logs.String(), cfg.Token) {
		t.Fatal("token value was logged")
	}
	if !strings.Contains(logs.String(), path) {
		t.Fatalf("log %q does not say where the token is stored", logs.String())
	}

	// A restart reuses the same token so the browser's saved copy still works.
	again := config{Addr: "127.0.0.1:7337", DB: cfg.DB}
	if err := ensureLoopbackToken(&again, log.New(io.Discard, "", 0)); err != nil {
		t.Fatal(err)
	}
	if again.Token != cfg.Token {
		t.Fatal("restart generated a new token")
	}
}

func TestEnsureLoopbackTokenCases(t *testing.T) {
	discard := log.New(io.Discard, "", 0)
	t.Run("tightens loose existing file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, tokenFileName)
		existing := strings.Repeat("a", 64)
		if err := os.WriteFile(path, []byte(existing+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := config{Addr: "localhost:7337", DB: filepath.Join(dir, "state.db")}
		if err := ensureLoopbackToken(&cfg, discard); err != nil {
			t.Fatal(err)
		}
		if cfg.Token != existing {
			t.Fatalf("token = %q, want existing", cfg.Token)
		}
		info, _ := os.Stat(path)
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("mode = %o, want 600", got)
		}
	})
	t.Run("replaces empty file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, tokenFileName), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := config{Addr: "127.0.0.1:7337", DB: filepath.Join(dir, "state.db")}
		if err := ensureLoopbackToken(&cfg, discard); err != nil {
			t.Fatal(err)
		}
		if len(cfg.Token) != 64 {
			t.Fatalf("token length = %d, want 64", len(cfg.Token))
		}
	})
	t.Run("rejects symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "elsewhere")
		if err := os.WriteFile(target, []byte(strings.Repeat("b", 64)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, tokenFileName)); err != nil {
			t.Fatal(err)
		}
		cfg := config{Addr: "127.0.0.1:7337", DB: filepath.Join(dir, "state.db")}
		if err := ensureLoopbackToken(&cfg, discard); err == nil {
			t.Fatal("symlinked token file accepted")
		}
	})
	t.Run("no-auth opts out", func(t *testing.T) {
		dir := t.TempDir()
		cfg := config{Addr: "127.0.0.1:7337", DB: filepath.Join(dir, "state.db"), NoAuth: true}
		if err := ensureLoopbackToken(&cfg, discard); err != nil {
			t.Fatal(err)
		}
		if cfg.Token != "" {
			t.Fatal("no-auth still set a token")
		}
		if _, err := os.Stat(filepath.Join(dir, tokenFileName)); !os.IsNotExist(err) {
			t.Fatalf("token file created under no-auth: %v", err)
		}
	})
	t.Run("explicit short token kept with warning", func(t *testing.T) {
		dir := t.TempDir()
		var logs bytes.Buffer
		cfg := config{Addr: "127.0.0.1:7337", DB: filepath.Join(dir, "state.db"), Token: "short"}
		if err := ensureLoopbackToken(&cfg, log.New(&logs, "", 0)); err != nil {
			t.Fatal(err)
		}
		if cfg.Token != "short" {
			t.Fatalf("token = %q, want short", cfg.Token)
		}
		if !strings.Contains(logs.String(), "shorter than") {
			t.Fatalf("missing short-token warning, log = %q", logs.String())
		}
		if strings.Contains(logs.String(), "short\n") || strings.Contains(logs.String(), " short ") {
			t.Fatalf("token value leaked into log %q", logs.String())
		}
	})
}

func TestOpenCodeChildEnvStripsSecrets(t *testing.T) {
	env := openCodeChildEnv([]string{
		"PATH=/usr/bin",
		"RAMEN_TOKEN=daemon-secret",
		"ACP_CONNECTOR_TOKEN=legacy-secret",
		"OPENCODE_PASSWORD=user-password",
		"HOME=/Users/me",
	}, "generated")
	want := []string{"PATH=/usr/bin", "HOME=/Users/me", "OPENCODE_PASSWORD=generated"}
	if !slices.Equal(env, want) {
		t.Fatalf("env = %q, want %q", env, want)
	}
}

func TestParseConfigSecretFlagsAndNoAuth(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		noAuthEnv   string
		wantSecrets []string
		wantNoAuth  bool
	}{
		{"none", nil, "", nil, false},
		{"token flag", []string{"--token=abc"}, "", []string{"token"}, false},
		{"both secret flags", []string{"--token=abc", "--opencode-password=pw"}, "", []string{"opencode-password", "token"}, false},
		{"no-auth flag", []string{"--no-auth"}, "", nil, true},
		{"no-auth env", nil, "true", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RAMEN_NO_AUTH", tc.noAuthEnv)
			oldFlags := flag.CommandLine
			oldArgs := os.Args
			flag.CommandLine = flag.NewFlagSet("test", flag.ContinueOnError)
			os.Args = append([]string{"ramen"}, tc.args...)
			t.Cleanup(func() {
				flag.CommandLine = oldFlags
				os.Args = oldArgs
			})
			cfg := parseConfig()
			got := slices.Clone(cfg.SecretFlags)
			slices.Sort(got)
			if !slices.Equal(got, tc.wantSecrets) {
				t.Fatalf("SecretFlags = %q, want %q", got, tc.wantSecrets)
			}
			if cfg.NoAuth != tc.wantNoAuth {
				t.Fatalf("NoAuth = %v, want %v", cfg.NoAuth, tc.wantNoAuth)
			}
		})
	}
}

func TestAppEnvPrefersRamenAndFallsBackToLegacy(t *testing.T) {
	// t.Setenv registers the restore; Unsetenv then starts from "not set".
	for _, key := range []string{"RAMEN_ADDR", "ACP_CONNECTOR_ADDR"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	if got := appEnv("ADDR"); got != "RAMEN_ADDR" {
		t.Fatalf("neither set: appEnv = %q, want RAMEN_ADDR", got)
	}
	t.Setenv("ACP_CONNECTOR_ADDR", "127.0.0.1:9000")
	if got := appEnv("ADDR"); got != "ACP_CONNECTOR_ADDR" {
		t.Fatalf("legacy only: appEnv = %q, want ACP_CONNECTOR_ADDR", got)
	}
	t.Setenv("RAMEN_ADDR", "127.0.0.1:9001")
	if got := appEnv("ADDR"); got != "RAMEN_ADDR" {
		t.Fatalf("both set: appEnv = %q, want RAMEN_ADDR", got)
	}
}

func TestDefaultDBPathKeepsAnExistingLegacyInstall(t *testing.T) {
	home := t.TempDir()
	current := filepath.Join(home, ".local", "share", "ramen", "state.db")
	legacy := filepath.Join(home, ".local", "share", "acp-connector", "state.db")
	if got := defaultDBPath(home); got != current {
		t.Fatalf("fresh install: %q, want %q", got, current)
	}
	writeFile := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(legacy)
	if got := defaultDBPath(home); got != legacy {
		t.Fatalf("legacy only: %q, want %q", got, legacy)
	}
	writeFile(current)
	if got := defaultDBPath(home); got != current {
		t.Fatalf("both exist: %q, want %q", got, current)
	}
}

func TestVersionFlag(t *testing.T) {
	oldFlags, oldArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = oldFlags, oldArgs })
	flag.CommandLine = flag.NewFlagSet("test", flag.ContinueOnError)
	os.Args = []string{"ramen", "--version"}
	if cfg := parseConfig(); !cfg.ShowVersion {
		t.Fatal("--version did not set ShowVersion")
	}
}

func TestOpenURLCarriesTokenOnlyOnLoopback(t *testing.T) {
	cases := []struct {
		addr, token, want string
	}{
		{"127.0.0.1:7337", "abc123", "http://127.0.0.1:7337/#token=abc123"},
		{"127.0.0.1:7337", "", "http://127.0.0.1:7337/"},
		{"0.0.0.0:7337", "abc123", "http://0.0.0.0:7337/"},
	}
	for _, tc := range cases {
		if got := openURL(&config{Addr: tc.addr, Token: tc.token}); got != tc.want {
			t.Errorf("openURL(%q, %q) = %q, want %q", tc.addr, tc.token, got, tc.want)
		}
	}
}

func TestOpenCodePasswordSurvivesRestart(t *testing.T) {
	logger := log.New(io.Discard, "", 0)
	dir := t.TempDir()
	cfg := config{DB: filepath.Join(dir, "state.db"), AutoOpenCode: true}

	first := openCodePassword(&cfg, logger)
	if len(first) < minTokenLength {
		t.Fatalf("generated password too short: %d chars", len(first))
	}
	info, err := os.Stat(filepath.Join(dir, openCodePasswordFileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("password file: mode %v, err %v; want 0600", info.Mode().Perm(), err)
	}
	if again := openCodePassword(&cfg, logger); again != first {
		t.Fatal("a restarted daemon must reuse the password its earlier opencode child was started with")
	}

	cfg.OpenCodePassword = "configured"
	if got := openCodePassword(&cfg, logger); got != "configured" {
		t.Fatalf("configured password = %q, want it unchanged", got)
	}
	cfg = config{DB: filepath.Join(t.TempDir(), "state.db")}
	if got := openCodePassword(&cfg, logger); got != "" {
		t.Fatalf("auto-opencode off: password = %q, want none", got)
	}
}
