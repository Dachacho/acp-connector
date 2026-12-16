package mobile

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	ModeOff       = "off"
	ModeTailscale = "tailscale"
	ModeLAN       = "lan"

	lanShutdownTimeout = 3 * time.Second
)

// Status is the current mobile-access state together with live probes.
type Status struct {
	Enabled   bool          `json:"enabled"`
	Mode      string        `json:"mode"`
	URL       string        `json:"url,omitempty"`
	Error     string        `json:"error,omitempty"`
	Tailscale TailscaleInfo `json:"tailscale"`
	LAN       LANInfo       `json:"lan"`
}

// Config configures a Manager. Hook fields are optional and exist for tests.
type Config struct {
	ListenAddr string
	Handler    http.Handler
	Logger     *log.Logger

	LookPath       func(string) (string, error)
	Stat           func(string) (os.FileInfo, error)
	CommandContext func(ctx context.Context, name string, args ...string) *exec.Cmd
	DetectLANIP    func() string
	Listen         func(network, address string) (net.Listener, error)
	OnServeExit    func(error)
}

// Manager owns the lifecycle of the active mobile-access mode.
type Manager struct {
	opMu sync.Mutex
	mu   sync.Mutex

	listenAddr string
	handler    http.Handler
	logger     *log.Logger

	lookPath       func(string) (string, error)
	stat           func(string) (os.FileInfo, error)
	commandContext func(ctx context.Context, name string, args ...string) *exec.Cmd
	detectLANIP    func() string
	listen         func(network, address string) (net.Listener, error)
	onServeExit    func(error)

	enabled        bool
	mode           string
	url            string
	lastErr        string
	tailscaleHost  string
	tailscaleOwner string
	lastTailscale  TailscaleInfo
	lastLAN        LANInfo

	tailscaleReadyTimeout time.Duration

	ts  *serveProcess
	lan *lanServer
}

// NewManager creates a Manager in the disabled state.
func NewManager(cfg Config) *Manager {
	m := &Manager{
		listenAddr:            cfg.ListenAddr,
		handler:               cfg.Handler,
		logger:                cfg.Logger,
		lookPath:              cfg.LookPath,
		stat:                  cfg.Stat,
		commandContext:        cfg.CommandContext,
		detectLANIP:           cfg.DetectLANIP,
		listen:                cfg.Listen,
		onServeExit:           cfg.OnServeExit,
		mode:                  ModeOff,
		tailscaleReadyTimeout: tailscaleReadyTimeout,
	}
	if m.lookPath == nil {
		m.lookPath = exec.LookPath
	}
	if m.stat == nil {
		m.stat = os.Stat
	}
	if m.commandContext == nil {
		m.commandContext = exec.CommandContext
	}
	if m.detectLANIP == nil {
		m.detectLANIP = DetectLANIP
	}
	if m.listen == nil {
		m.listen = net.Listen
	}
	return m
}

// Status probes Tailscale and LAN state and returns the current status.
func (m *Manager) Status(ctx context.Context) Status {
	return m.statusFromState(ctx, true)
}

// Enable switches to the requested mode, disabling any previously active mode
// first. ModeOff disables mobile access.
func (m *Manager) Enable(ctx context.Context, mode string) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.stopActive()
	m.mu.Lock()
	m.lastErr = ""
	m.mu.Unlock()

	switch mode {
	case ModeOff:
		return m.statusFromState(ctx, false), nil
	case ModeTailscale:
		return m.enableTailscale(ctx)
	case ModeLAN:
		return m.enableLAN()
	default:
		return m.failEnable(ctx, fmt.Errorf("unknown mobile mode %q", mode))
	}
}

// Disable stops any active mobile-access mode.
func (m *Manager) Disable() Status {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.stopActive()
	m.mu.Lock()
	m.lastErr = ""
	m.mu.Unlock()
	return m.statusFromState(context.Background(), false)
}

// Close releases any active listener or child process.
func (m *Manager) Close() {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.stopActive()
}

// ActiveTailscaleHost returns the Tailscale DNS name while Tailscale mode is
// active, or an empty string otherwise.
func (m *Manager) ActiveTailscaleHost() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.enabled || m.mode != ModeTailscale {
		return ""
	}
	return m.tailscaleHost
}

// ActiveTailscaleOwner returns the tailnet owner's login name while Tailscale
// mode is active, or an empty string otherwise.
func (m *Manager) ActiveTailscaleOwner() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.enabled || m.mode != ModeTailscale {
		return ""
	}
	return m.tailscaleOwner
}

// Enabled reports whether a mobile-access mode is currently active.
func (m *Manager) Enabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled
}

func (m *Manager) statusFromState(ctx context.Context, probe bool) Status {
	m.mu.Lock()
	cachedTS := m.lastTailscale
	m.mu.Unlock()

	ts := cachedTS
	if probe {
		ts = m.probeTailscale(ctx)
	}
	ip := m.detectLANIP()
	lan := LANInfo{Available: ip != "", IP: ip}

	m.mu.Lock()
	if probe {
		m.lastTailscale = ts
	}
	m.lastLAN = lan
	mode := m.mode
	if !m.enabled {
		mode = ModeOff
	}
	st := Status{
		Enabled:   m.enabled,
		Mode:      mode,
		URL:       m.url,
		Error:     m.lastErr,
		Tailscale: ts,
		LAN:       lan,
	}
	m.mu.Unlock()
	return st
}

func (m *Manager) failEnable(ctx context.Context, err error) (Status, error) {
	m.mu.Lock()
	m.lastErr = err.Error()
	m.mu.Unlock()
	return m.statusFromState(ctx, false), err
}

func (m *Manager) enableTailscale(ctx context.Context) (Status, error) {
	info := m.probeTailscale(ctx)
	m.mu.Lock()
	m.lastTailscale = info
	m.mu.Unlock()

	switch {
	case !info.Installed:
		return m.failEnable(ctx, errors.New("tailscale is not installed"))
	case info.Error != "":
		return m.failEnable(ctx, fmt.Errorf("tailscale status failed: %s", info.Error))
	case !info.Running:
		return m.failEnable(ctx, errors.New("tailscale is not running"))
	case info.DNSName == "":
		return m.failEnable(ctx, errors.New("tailscale DNS name is unavailable"))
	}

	_, port, err := splitListenAddr(m.listenAddr)
	if err != nil {
		return m.failEnable(ctx, err)
	}
	bin, ok := findTailscaleBinary(m.lookPath, m.stat)
	if !ok {
		return m.failEnable(ctx, errors.New("tailscale is not installed"))
	}
	sp, err := m.startTailscaleServe(bin, port)
	if err != nil {
		return m.failEnable(ctx, err)
	}
	// Watch before the readiness wait while sp is not yet assigned to m.ts, so
	// an early exit is observed through done and handleServeExit is a no-op.
	sp.watch(m)
	if err := m.waitServeReady(sp, info.DNSName); err != nil {
		return m.failEnable(ctx, err)
	}

	dnsName := info.DNSName
	var exitedErr error
	m.mu.Lock()
	select {
	case <-sp.done:
		exitedErr = sp.exitError()
	default:
	}
	if exitedErr == nil {
		m.ts = sp
		m.enabled = true
		m.mode = ModeTailscale
		m.url = "https://" + dnsName
		m.tailscaleHost = dnsName
		m.tailscaleOwner = info.OwnerLogin
		m.lastErr = ""
		m.lastTailscale = info
	}
	m.mu.Unlock()
	if exitedErr != nil {
		return m.failEnable(ctx, exitedErr)
	}

	return m.statusFromState(ctx, false), nil
}

func (m *Manager) enableLAN() (Status, error) {
	ip := m.detectLANIP()
	lan := LANInfo{Available: ip != "", IP: ip}
	m.mu.Lock()
	m.lastLAN = lan
	m.mu.Unlock()
	if ip == "" {
		return m.failEnable(context.Background(), errors.New("no private LAN IP available"))
	}

	host, port, err := splitListenAddr(m.listenAddr)
	if err != nil {
		return m.failEnable(context.Background(), err)
	}

	if isWildcardHost(host) {
		url := "http://" + net.JoinHostPort(ip, port)
		m.mu.Lock()
		m.enabled = true
		m.mode = ModeLAN
		m.url = url
		m.lastErr = ""
		m.lastLAN = lan
		m.mu.Unlock()
		return m.statusFromState(context.Background(), false), nil
	}

	ln, boundPort, err := m.listenLAN(ip, port)
	if err != nil {
		return m.failEnable(context.Background(), err)
	}
	url := "http://" + net.JoinHostPort(ip, boundPort)
	ls := &lanServer{
		srv:  newLANHTTPServer(m.handler),
		ln:   ln,
		done: make(chan struct{}),
	}

	m.mu.Lock()
	m.lan = ls
	m.enabled = true
	m.mode = ModeLAN
	m.url = url
	m.lastErr = ""
	m.lastLAN = lan
	m.mu.Unlock()
	ls.watch(m)

	return m.statusFromState(context.Background(), false), nil
}

func (m *Manager) listenLAN(ip, port string) (net.Listener, string, error) {
	addr := net.JoinHostPort(ip, port)
	ln, err := m.listen("tcp", addr)
	if err == nil {
		return ln, listenerPort(ln, port), nil
	}
	fallbackAddr := net.JoinHostPort(ip, "0")
	ln, fallbackErr := m.listen("tcp", fallbackAddr)
	if fallbackErr != nil {
		return nil, "", fmt.Errorf("listen %s: %v (fallback %s: %v)", addr, err, fallbackAddr, fallbackErr)
	}
	return ln, listenerPort(ln, "0"), nil
}

func listenerPort(ln net.Listener, fallback string) string {
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		return strconv.Itoa(tcpAddr.Port)
	}
	if _, port, err := net.SplitHostPort(ln.Addr().String()); err == nil && port != "" {
		return port
	}
	return fallback
}

func (m *Manager) stopActive() {
	m.mu.Lock()
	ts := m.ts
	if ts != nil {
		ts.stopping.Store(true)
	}
	lan := m.lan
	if lan != nil {
		lan.stopping.Store(true)
	}
	m.ts = nil
	m.lan = nil
	m.enabled = false
	m.mode = ModeOff
	m.url = ""
	m.tailscaleHost = ""
	m.tailscaleOwner = ""
	m.mu.Unlock()

	if ts != nil {
		ts.stop()
	}
	if lan != nil {
		lan.stop()
	}
}

func (m *Manager) logf(format string, args ...any) {
	if m.logger != nil {
		m.logger.Printf(format, args...)
	}
}

func splitListenAddr(addr string) (host, port string, err error) {
	if strings.TrimSpace(addr) == "" {
		return "", "", errors.New("listen address is empty")
	}
	host, port, err = net.SplitHostPort(addr)
	if err != nil {
		return "", "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if port == "" {
		return "", "", fmt.Errorf("listen address %q has no port", addr)
	}
	return host, port, nil
}

func isWildcardHost(host string) bool {
	if host == "" || host == "0.0.0.0" || host == "::" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return true
	}
	return false
}

type lanServer struct {
	srv      *http.Server
	ln       net.Listener
	done     chan struct{}
	stopping atomic.Bool
}

func (s *lanServer) watch(m *Manager) {
	go func() {
		err := s.srv.Serve(s.ln)
		close(s.done)
		m.handleLANExit(s, err)
	}()
}

func (s *lanServer) stop() {
	s.stopping.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), lanShutdownTimeout)
	defer cancel()
	if err := s.srv.Shutdown(ctx); err != nil {
		_ = s.srv.Close()
	} else {
		_ = s.ln.Close()
	}
	<-s.done
}

func (m *Manager) handleLANExit(s *lanServer, err error) {
	m.mu.Lock()
	active := m.lan == s && !s.stopping.Load() &&
		err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed)
	if active {
		m.lan = nil
		m.enabled = false
		m.mode = ModeOff
		m.url = ""
		m.lastErr = "LAN server exited unexpectedly: " + err.Error()
	}
	m.mu.Unlock()
	if active {
		m.logf("mobile: %s", m.errorValue())
		if m.onServeExit != nil {
			m.onServeExit(err)
		}
	}
}

// newLANHTTPServer serves the LAN listener with the same request limits as
// the main loopback server: this port is reachable from the whole network,
// so a slow or idle client must not hold a connection forever. There is no
// write timeout because SSE streams stay open.
func newLANHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}
