// Command server runs the acp-connector daemon: SQLite store, OpenCode,
// Antigravity ACP, Claude Code (ACP) and Codex providers, REST/SSE API,
// embedded web UI, and delegation MCP.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Dachacho/acp-connector/internal/httpapi"
	"github.com/Dachacho/acp-connector/internal/mobile"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	defaultAddr          = "127.0.0.1:7337"
	defaultOpenCodeURL   = "http://127.0.0.1:4096"
	openCodeStartTimeout = 12 * time.Second
	shutdownTimeout      = 5 * time.Second
)

type config struct {
	Addr             string
	DB               string
	OpenCodeURL      string
	OpenCodePassword string
	AutoOpenCode     bool
	ACPBin           string
	ACPIdleTimeout   time.Duration
	ClaudeBin        string
	Token            string
	Mobile           string
	MobileExplicit   bool
}

func main() {
	if err := run(); err != nil {
		log.Fatalf("acp-connector: %v", err)
	}
}

// Keep the lock file in place so competing daemons always lock the same inode.
func lockDatabase(path string) (*os.File, error) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another daemon is using %s: %w", path, err)
		}
		return nil, fmt.Errorf("lock daemon database: %w", err)
	}
	return f, nil
}

func run() error {
	cfg := parseConfig()

	// Install the signal handler before the (possibly 12s) OpenCode boot wait
	// so SIGINT still reaches cleanup and stops a child `opencode serve`.
	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	if err := os.MkdirAll(filepath.Dir(cfg.DB), 0o755); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}
	lock, err := lockDatabase(cfg.DB)
	if err != nil {
		return err
	}
	defer lock.Close()
	st, err := store.Open(cfg.DB)
	if err != nil {
		return err
	}
	defer st.Close()

	logger := log.New(os.Stderr, "acp-connector: ", log.LstdFlags)

	// A previous daemon may have been killed mid-turn. Those threads must never
	// stay `running` forever: surface them as errored and let the user retry.
	if reset, err := st.ResetRunningThreads(); err != nil {
		logger.Printf("reset stale running threads: %v", err)
	} else if reset > 0 {
		logger.Printf("reset %d thread(s) left running by a previous session", reset)
	}

	password, stopOpenCode := ensureOpenCode(ctx, cfg.OpenCodeURL, cfg.OpenCodePassword, cfg.AutoOpenCode, logger)
	defer stopOpenCode()

	opencode := provider.NewOpenCode(provider.OpenCodeConfig{
		BaseURL:  cfg.OpenCodeURL,
		Password: password,
	})
	defer opencode.Close()

	acp := provider.NewACP(provider.ACPConfig{
		Binary:      cfg.ACPBin,
		IdleTimeout: cfg.ACPIdleTimeout,
		OnReap: func() {
			if err := st.ClearACPSessions(); err != nil {
				logger.Printf("clear acp sessions after reap: %v", err)
			}
		},
	})
	defer acp.Close()

	providers := map[string]provider.Provider{
		store.ProviderOpenCode: opencode,
		store.ProviderACP:      acp,
	}
	if bin := cfg.ClaudeBin; bin != "" {
		logger.Printf("claude acp binary: %s", bin)
		providers[store.ProviderClaude] = newClaudeProvider(bin, cfg.ACPIdleTimeout)
		defer providers[store.ProviderClaude].Close()
	} else {
		logger.Printf("claude acp binary: not found (install with `npm i -g @agentclientprotocol/claude-agent-acp`, then sign in with `claude-agent-acp --cli auth login --claudeai`)")
	}
	if bin := codexBinary(); bin != "" {
		logger.Printf("codex binary: %s", bin)
		codex := provider.NewCodex(bin)
		defer codex.Close()
		providers[store.ProviderCodex] = codex
	}

	// Clear cached sessions for ephemeral providers (Antigravity ACP) so a
	// daemon restart forces a full context handoff instead of assuming an
	// in-memory session survived the previous process. Claude keeps its
	// sessions on disk and resumes them with session/load.
	for name, p := range providers {
		if p != nil && !provider.CapabilitiesOf(p).PersistentSessions {
			if err := st.ClearProviderSessions(name); err != nil {
				logger.Printf("clear %s sessions on startup: %v", name, err)
			}
		}
	}
	api := httpapi.New(httpapi.Config{
		Store:      st,
		Providers:  providers,
		Token:      cfg.Token,
		MCPBaseURL: mcpBaseURL(cfg.Addr),
		ListenAddr: cfg.Addr,
		// Image bytes live next to the SQLite database so a single data
		// directory backup captures the whole conversation state.
		AttachmentsDir: filepath.Join(filepath.Dir(cfg.DB), "attachments"),
		Logger:         logger,
	})
	defer api.Close()

	mobileMode := cfg.Mobile
	if !cfg.MobileExplicit {
		if saved := api.SavedMobileMode(); saved != "" {
			mobileMode = saved
			logger.Printf("mobile: restoring saved mode %s", saved)
		}
	}
	if mobileMode != "" && mobileMode != mobile.ModeOff {
		st, err := api.EnableMobile(ctx, mobileMode)
		if err != nil {
			logger.Printf("mobile: enable %s failed: %v", mobileMode, err)
		} else if st.URL != "" {
			logger.Printf("mobile: enabled (%s) at %s", st.Mode, st.URL)
		} else {
			logger.Printf("mobile: enabled (%s)", st.Mode)
		}
	}

	if acpBinary := cfg.ACPBin; acpBinary != "" {
		logger.Printf("acp binary: %s", acpBinary)
	} else {
		logger.Printf("acp binary: not found (ACP provider disabled until installed)")
	}

	server := &http.Server{
		Addr:              cfg.Addr,
		Handler:           api,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20, // cap request headers at 1 MiB
		WriteTimeout:      0,       // SSE streams stay open indefinitely
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Printf("listening on http://%s (db %s)", cfg.Addr, cfg.DB)
		serveErr <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		logger.Printf("received shutdown signal, shutting down")
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}

	api.Close()
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Printf("http shutdown: %v", err)
		_ = server.Close()
	}
	return nil
}

func parseConfig() config {
	home, _ := os.UserHomeDir()
	envMobile, envMobileSet := os.LookupEnv("ACP_CONNECTOR_MOBILE")
	cfg := config{
		Addr:             envOr("ACP_CONNECTOR_ADDR", defaultAddr),
		DB:               envOr("ACP_CONNECTOR_DB", filepath.Join(home, ".local", "share", "acp-connector", "state.db")),
		OpenCodeURL:      envOr("OPENCODE_URL", defaultOpenCodeURL),
		OpenCodePassword: os.Getenv("OPENCODE_PASSWORD"),
		AutoOpenCode:     envBool("ACP_CONNECTOR_AUTO_OPENCODE", true),
		ACPBin:           os.Getenv("ACP_BIN"),
		ACPIdleTimeout:   10 * time.Minute,
		ClaudeBin:        os.Getenv("CLAUDE_ACP_BIN"),
		Token:            os.Getenv("ACP_CONNECTOR_TOKEN"),
		Mobile:           envOr("ACP_CONNECTOR_MOBILE", mobile.ModeOff),
	}

	flag.StringVar(&cfg.Addr, "addr", cfg.Addr, "listen address (ACP_CONNECTOR_ADDR)")
	flag.StringVar(&cfg.DB, "db", cfg.DB, "SQLite database path (ACP_CONNECTOR_DB)")
	flag.StringVar(&cfg.OpenCodeURL, "opencode-url", cfg.OpenCodeURL, "OpenCode server URL (OPENCODE_URL)")
	flag.StringVar(&cfg.OpenCodePassword, "opencode-password", cfg.OpenCodePassword, "OpenCode basic-auth password (OPENCODE_PASSWORD)")
	flag.BoolVar(&cfg.AutoOpenCode, "auto-opencode", cfg.AutoOpenCode, "spawn `opencode serve` when unreachable")
	flag.StringVar(&cfg.ACPBin, "acp-bin", cfg.ACPBin, "antigravity/agy binary (ACP_BIN; auto-detected when empty)")
	flag.DurationVar(&cfg.ACPIdleTimeout, "acp-idle-timeout", cfg.ACPIdleTimeout, "kill idle ACP child after this long")
	flag.StringVar(&cfg.ClaudeBin, "claude-bin", cfg.ClaudeBin, "claude-agent-acp binary (CLAUDE_ACP_BIN; auto-detected when empty, \"off\" disables)")
	flag.StringVar(&cfg.Token, "token", cfg.Token, "optional bearer token for /api/* (ACP_CONNECTOR_TOKEN)")
	flag.StringVar(&cfg.Mobile, "mobile", cfg.Mobile, "mobile access at startup: off, tailscale, or lan (ACP_CONNECTOR_MOBILE)")
	flag.Parse()

	flag.Visit(func(f *flag.Flag) {
		if f.Name == "mobile" {
			cfg.MobileExplicit = true
		}
	})
	if envMobileSet && strings.TrimSpace(envMobile) != "" {
		cfg.MobileExplicit = true
	}

	cfg.Addr = strings.TrimSpace(cfg.Addr)
	cfg.DB = expandHome(strings.TrimSpace(cfg.DB))
	cfg.OpenCodeURL = strings.TrimRight(strings.TrimSpace(cfg.OpenCodeURL), "/")
	cfg.Mobile = strings.ToLower(strings.TrimSpace(cfg.Mobile))
	if cfg.Mobile == "" {
		cfg.Mobile = mobile.ModeOff
	}
	cfg.ACPBin = strings.TrimSpace(cfg.ACPBin)
	if cfg.ACPBin == "" {
		cfg.ACPBin = provider.DetectACPBinary()
	}
	switch cfg.ClaudeBin = strings.TrimSpace(cfg.ClaudeBin); cfg.ClaudeBin {
	case "":
		cfg.ClaudeBin = provider.DetectClaudeACPBinary()
	case "off", "none", "0", "false":
		cfg.ClaudeBin = ""
	}
	if cfg.ACPIdleTimeout <= 0 {
		cfg.ACPIdleTimeout = 10 * time.Minute
	}
	return cfg
}

// ensureOpenCode returns the password the OpenCode provider must use and a
// stop function for a child it launched. When OpenCode already answers, nothing
// is spawned.
func ensureOpenCode(ctx context.Context, baseURL, password string, auto bool, logger *log.Logger) (string, func()) {
	noop := func() {}
	switch state, status := probeOpenCode(ctx, baseURL, password); state {
	case openCodeUp:
		return password, noop
	case openCodeInvalidURL:
		logger.Printf("invalid opencode URL %q: expected http(s)://host[:port]; OpenCode requests will fail", baseURL)
		return password, noop
	case openCodeRejected:
		// The port is taken by a server we cannot use; spawning another one
		// would only fail to bind. Surface the misconfiguration instead.
		if status == http.StatusUnauthorized {
			logger.Printf("opencode at %s rejected credentials (HTTP 401): check OPENCODE_PASSWORD; OpenCode requests will fail", baseURL)
		} else {
			logger.Printf("opencode at %s returned HTTP %d: check OPENCODE_URL or what owns the port; OpenCode requests will fail", baseURL, status)
		}
		return password, noop
	}
	if !auto {
		logger.Printf("opencode unreachable at %s (auto-opencode disabled)", baseURL)
		return password, noop
	}
	if err := ctx.Err(); err != nil {
		return password, noop
	}

	binary, err := exec.LookPath("opencode")
	if err != nil {
		logger.Printf("auto-opencode: opencode not found on PATH: %v", err)
		return password, noop
	}

	port := portOf(baseURL)
	generated := randomToken()
	cmd := exec.Command(binary, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "OPENCODE_PASSWORD="+generated)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		logger.Printf("auto-opencode: start: %v", err)
		return password, noop
	}
	logger.Printf("auto-opencode: started pid %d on port %d", cmd.Process.Pid, port)

	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		_ = cmd.Wait()
	}()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			select {
			case <-waitDone:
				return
			default:
			}
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			}
			select {
			case <-waitDone:
			case <-time.After(3 * time.Second):
				if cmd.Process != nil {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
				<-waitDone
			}
		})
	}

	deadline := time.Now().Add(openCodeStartTimeout)
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		switch state, status := probeOpenCode(ctx, baseURL, generated); state {
		case openCodeUp:
			return generated, stop
		case openCodeRejected:
			// Another server owns the port and does not accept our password.
			logger.Printf("auto-opencode: %s is served by another process (HTTP %d)", baseURL, status)
			stop()
			return password, noop
		}
		if time.Now().After(deadline) {
			logger.Printf("auto-opencode: timed out waiting for %s", baseURL)
			stop()
			return password, noop
		}
		select {
		case <-ctx.Done():
			logger.Printf("auto-opencode: startup canceled")
			stop()
			return password, noop
		case <-ticker.C:
		}
	}
}

type openCodeProbe int

const (
	openCodeDown openCodeProbe = iota
	openCodeUp
	openCodeRejected
	openCodeInvalidURL
)

// probeOpenCode reports whether OpenCode answers at baseURL with the given
// password, along with the HTTP status code when a response was received.
// Any non-2xx is distinct from "down": the server exists but is unusable
// (wrong password, or another service owns the port).
func probeOpenCode(ctx context.Context, baseURL, password string) (openCodeProbe, int) {
	reqCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/api/info", nil)
	if err != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Host == "" {
		return openCodeInvalidURL, 0
	}
	if password != "" {
		req.SetBasicAuth("opencode", password)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return openCodeDown, 0
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return openCodeRejected, resp.StatusCode
	}
	return openCodeUp, resp.StatusCode
}

// mcpBaseURL turns the listen address into a URL an ACP child can dial. A
// wildcard or empty host is not dialable, so it maps to loopback.
func mcpBaseURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func portOf(baseURL string) int {
	parsed, err := url.Parse(baseURL)
	if err == nil {
		if port, err := strconv.Atoi(parsed.Port()); err == nil && port > 0 {
			return port
		}
	}
	return 4096
}

func randomToken() string {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(raw[:])
}

func envOr(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok && strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	value, ok := os.LookupEnv(key)
	if !ok {
		return fallback
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	if err != nil {
		return fallback
	}
	return parsed
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			if path == "~" {
				return home
			}
			return filepath.Join(home, path[2:])
		}
	}
	return path
}
