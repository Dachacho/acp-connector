// Command ramen runs the ramen daemon: SQLite store, OpenCode,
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

	"github.com/Dachacho/ramen/internal/httpapi"
	"github.com/Dachacho/ramen/internal/mobile"
	"github.com/Dachacho/ramen/internal/provider"
	"github.com/Dachacho/ramen/internal/store"
)

const (
	defaultAddr          = "127.0.0.1:7337"
	defaultOpenCodeURL   = "http://127.0.0.1:4096"
	openCodeStartTimeout = 12 * time.Second
	shutdownTimeout      = 5 * time.Second

	// minTokenLength is the shortest bearer token accepted off loopback.
	minTokenLength = 16
	// tokenFileName holds the auto-generated loopback token next to the DB.
	tokenFileName = "token"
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
	NoAuth           bool
	Mobile           string
	MobileExplicit   bool
	// SecretFlags lists secret-bearing flags given on argv, which leak to
	// every local user through `ps` and to shell history.
	SecretFlags []string
	ShowVersion bool
}

// version is stamped at build time (-ldflags "-X main.version=v0.1.0");
// source builds report "dev".
var version = "dev"

func main() {
	if err := run(); err != nil {
		log.Fatalf("ramen: %v", err)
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
	if cfg.ShowVersion {
		fmt.Println("ramen", version)
		return nil
	}
	logger := log.New(os.Stderr, "ramen: ", log.LstdFlags)

	for _, name := range cfg.SecretFlags {
		logger.Printf("warning: --%s on the command line is visible to other local users (ps) and shell history; prefer the %s environment variable", name, secretFlagEnv[name])
	}
	if err := checkListenAuth(cfg); err != nil {
		return err
	}

	// Install the signal handler before the (possibly 12s) OpenCode boot wait
	// so SIGINT still reaches cleanup and stops a child `opencode serve`.
	// SIGHUP (the terminal window closing) shuts down cleanly too, unless the
	// daemon was started under nohup, which asks to keep running.
	sigs := []os.Signal{syscall.SIGINT, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), sigs...)
	defer stopSignals()

	if err := os.MkdirAll(filepath.Dir(cfg.DB), 0o700); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}
	lock, err := lockDatabase(cfg.DB)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := ensureLoopbackToken(&cfg, logger); err != nil {
		return err
	}
	st, err := store.Open(cfg.DB)
	if err != nil {
		return err
	}
	defer st.Close()

	// A previous daemon may have been killed mid-turn. Those threads must never
	// stay `running` forever: surface them as errored and let the user retry.
	if reset, err := st.ResetRunningThreads(); err != nil {
		logger.Printf("reset stale running threads: %v", err)
	} else if reset > 0 {
		logger.Printf("reset %d thread(s) left running by a previous session", reset)
	}

	password, stopOpenCode := ensureOpenCode(ctx, cfg.OpenCodeURL, openCodePassword(&cfg, logger), cfg.AutoOpenCode, logger)
	defer stopOpenCode()

	opencode := provider.NewOpenCode(provider.OpenCodeConfig{
		BaseURL:  cfg.OpenCodeURL,
		Password: password,
	})
	defer opencode.Close()

	acp := provider.NewACP(provider.ACPConfig{
		Binary:      cfg.ACPBin,
		InstallHint: "gemini isn't installed here. install antigravity so `agy` is on your PATH, sign in once, then try again.",
		IdleTimeout: cfg.ACPIdleTimeout,
		OnReap: func(sessionIDs []string) {
			if err := st.ClearProviderSessionIDs(store.ProviderACP, sessionIDs); err != nil {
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
		Store:                    st,
		DisableDefaultImageRoots: !envBool(appEnv("DEFAULT_IMAGE_ROOTS"), true),
		ImageRoots:               filepath.SplitList(os.Getenv(appEnv("IMAGE_ROOTS"))),
		Providers:                providers,
		Token:                    cfg.Token,
		MCPBaseURL:               mcpBaseURL(cfg.Addr),
		ListenAddr:               cfg.Addr,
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
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20, // cap request headers at 1 MiB
		WriteTimeout:      0,       // SSE streams stay open indefinitely
	}

	// Bind before printing the sign-in link: if the port is taken (often by a
	// ramen that is already running), a printed link would open that other
	// daemon with this one's token.
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("%s is already in use (is ramen already running? open http://%s/ or pick another port with --addr): %w", cfg.Addr, cfg.Addr, err)
		}
		return err
	}
	logger.Printf("listening on http://%s (db %s)", cfg.Addr, cfg.DB)
	logger.Printf("open %s", openURL(&cfg))
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(ln)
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
	envMobile, envMobileSet := os.LookupEnv(appEnv("MOBILE"))
	cfg := config{
		Addr:             envOr(appEnv("ADDR"), defaultAddr),
		DB:               envOr(appEnv("DB"), defaultDBPath(home)),
		OpenCodeURL:      envOr("OPENCODE_URL", defaultOpenCodeURL),
		OpenCodePassword: os.Getenv("OPENCODE_PASSWORD"),
		AutoOpenCode:     envBool(appEnv("AUTO_OPENCODE"), true),
		ACPBin:           os.Getenv("ACP_BIN"),
		ACPIdleTimeout:   10 * time.Minute,
		ClaudeBin:        os.Getenv("CLAUDE_ACP_BIN"),
		Token:            os.Getenv(appEnv("TOKEN")),
		NoAuth:           envBool(appEnv("NO_AUTH"), false),
		Mobile:           envOr(appEnv("MOBILE"), mobile.ModeOff),
	}

	flag.StringVar(&cfg.Addr, "addr", cfg.Addr, "listen address (RAMEN_ADDR)")
	flag.StringVar(&cfg.DB, "db", cfg.DB, "SQLite database path (RAMEN_DB)")
	flag.StringVar(&cfg.OpenCodeURL, "opencode-url", cfg.OpenCodeURL, "OpenCode server URL (OPENCODE_URL)")
	flag.StringVar(&cfg.OpenCodePassword, "opencode-password", cfg.OpenCodePassword, "OpenCode basic-auth password (OPENCODE_PASSWORD)")
	flag.BoolVar(&cfg.AutoOpenCode, "auto-opencode", cfg.AutoOpenCode, "spawn `opencode serve` when unreachable")
	flag.StringVar(&cfg.ACPBin, "acp-bin", cfg.ACPBin, "antigravity/agy binary (ACP_BIN; auto-detected when empty)")
	flag.DurationVar(&cfg.ACPIdleTimeout, "acp-idle-timeout", cfg.ACPIdleTimeout, "kill idle ACP child after this long")
	flag.StringVar(&cfg.ClaudeBin, "claude-bin", cfg.ClaudeBin, "claude-agent-acp binary (CLAUDE_ACP_BIN; auto-detected when empty, \"off\" disables)")
	flag.StringVar(&cfg.Token, "token", cfg.Token, "bearer token for /api/* (RAMEN_TOKEN; auto-generated on loopback when empty)")
	flag.BoolVar(&cfg.NoAuth, "no-auth", cfg.NoAuth, "disable the auto-generated API token; loopback --addr only (RAMEN_NO_AUTH)")
	flag.StringVar(&cfg.Mobile, "mobile", cfg.Mobile, "mobile access at startup: off, tailscale, or lan (RAMEN_MOBILE)")
	flag.BoolVar(&cfg.ShowVersion, "version", false, "print the version and exit")
	flag.Parse()

	flag.Visit(func(f *flag.Flag) {
		if f.Name == "mobile" {
			cfg.MobileExplicit = true
		}
		if _, secret := secretFlagEnv[f.Name]; secret {
			cfg.SecretFlags = append(cfg.SecretFlags, f.Name)
		}
	})
	if envMobileSet && strings.TrimSpace(envMobile) != "" {
		cfg.MobileExplicit = true
	}

	cfg.Addr = strings.TrimSpace(cfg.Addr)
	cfg.Token = strings.TrimSpace(cfg.Token)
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

// secretFlagEnv maps each secret-bearing flag to the env var to use instead.
var secretFlagEnv = map[string]string{
	"token":             "RAMEN_TOKEN",
	"opencode-password": "OPENCODE_PASSWORD",
}

// isLoopbackListenAddr reports whether addr only accepts local connections.
// An empty host (":7337") and the wildcards bind every interface.
func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		host = strings.Trim(strings.TrimSpace(addr), "[]")
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkListenAuth refuses configurations that would expose the API (which
// can run agents and shell commands) to the network without a strong token.
func checkListenAuth(cfg config) error {
	if isLoopbackListenAddr(cfg.Addr) {
		return nil
	}
	if cfg.NoAuth {
		return fmt.Errorf("--no-auth is only allowed on a loopback --addr, not %q", cfg.Addr)
	}
	if cfg.Token == "" {
		return fmt.Errorf("refusing to listen on non-loopback address %q without a token: set RAMEN_TOKEN (%d+ chars), or keep --addr on 127.0.0.1 and use --mobile lan / --mobile tailscale for remote access", cfg.Addr, minTokenLength)
	}
	if len(cfg.Token) < minTokenLength {
		return fmt.Errorf("RAMEN_TOKEN is too short for non-loopback address %q: use at least %d characters", cfg.Addr, minTokenLength)
	}
	return nil
}

// ensureLoopbackToken gives a loopback daemon a bearer token unless the user
// set one or opted out with --no-auth: other local users and any process that
// can reach 127.0.0.1 must not drive the agents. The token is persisted
// owner-only next to the database so it survives restarts and the browser's
// saved copy keeps working.
func ensureLoopbackToken(cfg *config, logger *log.Logger) error {
	if !isLoopbackListenAddr(cfg.Addr) {
		return nil
	}
	if cfg.Token != "" {
		if len(cfg.Token) < minTokenLength {
			logger.Printf("warning: RAMEN_TOKEN is shorter than %d characters and easy to guess", minTokenLength)
		}
		return nil
	}
	if cfg.NoAuth {
		logger.Printf("warning: API authentication disabled (--no-auth); any local process can use the API")
		return nil
	}
	path := filepath.Join(filepath.Dir(cfg.DB), tokenFileName)
	token, created, err := loadOrCreateToken(path)
	if err != nil {
		return fmt.Errorf("api token: %w", err)
	}
	cfg.Token = token
	if created {
		logger.Printf("api token: generated and stored in %s", path)
	} else {
		logger.Printf("api token: loaded from %s", path)
	}
	return nil
}

// openURL is the link to print on startup. On loopback it carries the API
// token in the fragment, which the browser never sends to the server; the web
// UI saves it and strips it from the address bar.
func openURL(cfg *config) string {
	u := "http://" + cfg.Addr + "/"
	if cfg.Token != "" && isLoopbackListenAddr(cfg.Addr) {
		u += "#token=" + url.QueryEscape(cfg.Token)
	}
	return u
}

// loadOrCreateToken returns the token stored at path, creating a 256-bit hex
// token with mode 0600 when the file is missing, empty, or too short.
func loadOrCreateToken(path string) (string, bool, error) {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return "", false, fmt.Errorf("%s is not a regular file", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", false, err
		}
		if token := strings.TrimSpace(string(data)); len(token) >= minTokenLength {
			if info.Mode().Perm() != 0o600 {
				if err := os.Chmod(path, 0o600); err != nil {
					return "", false, err
				}
			}
			return token, false, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", false, fmt.Errorf("generate: %w", err)
	}
	token := hex.EncodeToString(raw[:])

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+tokenFileName+"-*")
	if err != nil {
		return "", false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", false, err
	}
	if _, err := tmp.WriteString(token + "\n"); err != nil {
		tmp.Close()
		return "", false, err
	}
	if err := tmp.Close(); err != nil {
		return "", false, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return "", false, err
	}
	return token, true, nil
}

// openCodeChildEnv is the environment for a spawned `opencode serve`: the
// daemon's own API token never leaks to it, and the password is ours.
func openCodeChildEnv(environ []string, password string) []string {
	env := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		if key == "RAMEN_TOKEN" || key == "ACP_CONNECTOR_TOKEN" || key == "OPENCODE_PASSWORD" {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "OPENCODE_PASSWORD="+password)
}

const openCodePasswordFileName = "opencode-password"

// openCodePassword is the password for OpenCode. Unless one is configured, a
// daemon that may start `opencode serve` keeps a generated one next to the
// database, so if it dies without stopping its child the next daemon can still
// use that child instead of being locked out of the port.
func openCodePassword(cfg *config, logger *log.Logger) string {
	if cfg.OpenCodePassword != "" || !cfg.AutoOpenCode {
		return cfg.OpenCodePassword
	}
	password, _, err := loadOrCreateToken(filepath.Join(filepath.Dir(cfg.DB), openCodePasswordFileName))
	if err != nil {
		logger.Printf("auto-opencode: keep password: %v", err)
		return ""
	}
	return password
}

// ensureOpenCode returns the password the OpenCode provider must use and a
// stop function for a child it launched. When OpenCode already answers, nothing
// is spawned.
func ensureOpenCode(ctx context.Context, baseURL, password string, auto bool, logger *log.Logger) (string, func()) {
	noop := func() {}
	switch state, status := probeOpenCode(ctx, baseURL, password); state {
	case openCodeUp:
		if password == "" {
			logger.Printf("warning: opencode at %s accepts requests without a password; any local process can drive it (set OPENCODE_PASSWORD on both sides)", baseURL)
		}
		return password, noop
	case openCodeInvalidURL:
		logger.Printf("invalid opencode URL %q: expected http(s)://host[:port]; OpenCode requests will fail", baseURL)
		return password, noop
	case openCodeRejected:
		// The port is taken by a server we cannot use; spawning another one
		// would only fail to bind. Surface the misconfiguration instead.
		if status == http.StatusUnauthorized {
			logger.Printf("opencode at %s rejected credentials (HTTP 401): check OPENCODE_PASSWORD, or stop the `opencode serve` another ramen started and restart this one; OpenCode requests will fail", baseURL)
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
	generated := password
	if generated == "" {
		generated = randomToken()
	}
	cmd := exec.Command(binary, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = openCodeChildEnv(os.Environ(), generated)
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

// appEnv returns the environment variable to read for a ramen setting:
// RAMEN_<suffix>, or the pre-rename ACP_CONNECTOR_<suffix> when only that one
// is set, so existing shell profiles and scripts keep working.
func appEnv(suffix string) string {
	name := "RAMEN_" + suffix
	if _, ok := os.LookupEnv(name); ok {
		return name
	}
	if legacy := "ACP_CONNECTOR_" + suffix; os.Getenv(legacy) != "" {
		return legacy
	}
	return name
}

// defaultDBPath is ~/.local/share/ramen/state.db, unless only a pre-rename
// ~/.local/share/acp-connector/state.db exists: that install keeps its data
// where it is, since stored worktree, checkpoint and attachment paths point
// into it.
func defaultDBPath(home string) string {
	return preferExisting(
		filepath.Join(home, ".local", "share", "ramen", "state.db"),
		filepath.Join(home, ".local", "share", "acp-connector", "state.db"),
	)
}

// preferExisting returns current unless it is missing and legacy exists.
func preferExisting(current, legacy string) string {
	if _, err := os.Stat(current); err == nil {
		return current
	}
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return current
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
