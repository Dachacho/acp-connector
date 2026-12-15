// Package httpapi serves the REST/SSE API, the embedded web UI, and the
// delegation MCP endpoint described by SPEC.md §5.
package httpapi

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/mobile"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	defaultModelsTimeout   = 5 * time.Second
	defaultGitTimeout      = 10 * time.Second
	defaultWorktreeDirName = "acp-connector"
	maxRequestBody         = 2 << 20 // 2 MiB
	closeDrainWait         = 5 * time.Second
	janitorInterval        = time.Minute
)

var (
	errServerClosed     = errors.New("server is shutting down")
	errTurnRunning      = errors.New("a turn is already running in this thread")
	errRequestCancelled = errors.New("request cancelled")
)

// Config wires the HTTP API to its store and providers.
type Config struct {
	Store     *store.Store
	Providers map[string]provider.Provider
	// Token enables bearer auth for /api/* when non-empty.
	Token string
	// MCPBaseURL is the externally reachable base URL, e.g.
	// "http://127.0.0.1:7337". ACP sessions receive "<base>/mcp?thread_id=...".
	MCPBaseURL string
	// WorktreeRoot overrides where `git worktree add` destinations are placed.
	WorktreeRoot string
	// ProjectRoots overrides the directories scanned by GET /api/projects.
	// Defaults to ~/Desktop, ~/Projects, ~/Developer, ~/code, ~/src, ~/workspace.
	ProjectRoots []string
	// PickFolder overrides the native folder picker used by
	// POST /api/pick-folder. Tests inject a stub so no GUI dialog opens.
	PickFolder FolderPicker
	// OpenTarget overrides the local file/folder opener used by POST /api/open.
	// Tests inject a stub so no GUI application is launched.
	OpenTarget TargetOpener
	// AttachmentsDir is where uploaded image bytes are stored. Defaults to a
	// directory under the OS temp dir when empty.
	AttachmentsDir string
	// ListenAddr is the daemon's own listen address, used by the mobile manager
	// to target `tailscale serve` and LAN listeners.
	ListenAddr string
	// Mobile overrides the mobile-access manager. Tests inject one with fake
	// hooks; when nil New creates a real manager.
	Mobile *mobile.Manager
	Logger *log.Logger
}

// Server implements http.Handler and mcp.Delegator.
type Server struct {
	catalog     modelCatalog
	checkpoints checkpointManager
	store       *store.Store
	providers   map[string]provider.Provider
	token       string
	mcpBase     string
	worktrees   string
	mobile      *mobile.Manager

	mobileTokenMu sync.Mutex
	mobileToken   string

	pairingMu                 sync.Mutex
	pairingCodes              []pairingCode
	mobileExchangeFailures    int
	mobileExchangeWindowStart time.Time

	// attachmentsDir roots the per-thread image bytes on disk.
	attachmentsDir string
	logger         *log.Logger
	mux            *http.ServeMux

	projectRoots []string
	pickFolder   FolderPicker
	openTarget   TargetOpener

	// mcpKey authenticates the loopback MCP endpoint. It is generated per
	// process and handed to ACP sessions inside their mcpServers URL.
	mcpKey string

	queueMu sync.Mutex
	queues  map[string]*promptQueue

	mu    sync.Mutex
	hubs  map[string]*hub
	turns map[string]*turnState
	tasks map[string]*delegateTask
	// mcpCalls counts in-flight MCP tool calls per calling thread, so a turn
	// blocked in one (ask_question, a task wait) is not mistaken for idle.
	mcpCalls map[string]int
	// wakes holds finished delegated tasks owed to a busy parent (wake.go).
	wakes map[string][]*delegateTask
	// taskWaitLimit overrides defaultTaskWaitLimit and cancelWait overrides
	// cancelReleaseWait (tests).
	taskWaitLimit time.Duration
	cancelWait    time.Duration
	questions     map[string]*pendingQuestionState
	threadUsage   map[string]*usageRecord
	nativeMirrors map[string]*nativeMirror
	// worktreeRepoMisses caches worktree cwds whose source-repo backfill
	// failed, so a deleted worktree does not spawn git on every list request.
	worktreeRepoMisses map[string]struct{}
	// deleted remembers thread ids whose rows are gone, so a late ask_question
	// defer (or a finishing turn) cannot resurrect a zombie hub.
	deleted map[string]struct{}
	// Count writes, stream setup and background jobs that can still publish
	// after a delete. Long-lived SSE readers only hold their original hub.
	publishers int

	// closed rejects new turns, streams, questions, and delegations while the
	// daemon drains. wg tracks the turn goroutines that must exit before the
	// store and providers are closed.
	closed    bool
	wg        sync.WaitGroup
	stop      chan struct{}
	closeDone chan struct{}
}

// New returns a Server. The provider map keys are store.Provider* names
// ("opencode", "acp", "claude", "codex").
func New(cfg Config) *Server {
	logger := cfg.Logger
	if logger == nil {
		logger = log.New(os.Stderr, "httpapi: ", log.LstdFlags)
	}
	worktreeRoot := cfg.WorktreeRoot
	if worktreeRoot == "" {
		cacheDir, err := os.UserCacheDir()
		if err != nil {
			cacheDir = os.TempDir()
		}
		worktreeRoot = filepath.Join(cacheDir, defaultWorktreeDirName, "worktrees")
	}

	attachmentsDir := strings.TrimSpace(cfg.AttachmentsDir)
	if attachmentsDir == "" {
		attachmentsDir = filepath.Join(os.TempDir(), "acp-connector-attachments")
	}
	if err := os.MkdirAll(attachmentsDir, 0o700); err != nil {
		logger.Printf("attachments: cannot create %s: %v (uploads disabled)", attachmentsDir, err)
		attachmentsDir = ""
	}

	s := &Server{
		store:              cfg.Store,
		providers:          cfg.Providers,
		token:              strings.TrimSpace(cfg.Token),
		mcpBase:            strings.TrimRight(strings.TrimSpace(cfg.MCPBaseURL), "/"),
		mcpKey:             newMCPKey(),
		worktrees:          worktreeRoot,
		attachmentsDir:     attachmentsDir,
		logger:             logger,
		mux:                http.NewServeMux(),
		hubs:               make(map[string]*hub),
		turns:              make(map[string]*turnState),
		queues:             make(map[string]*promptQueue),
		tasks:              make(map[string]*delegateTask),
		wakes:              make(map[string][]*delegateTask),
		mcpCalls:           make(map[string]int),
		questions:          make(map[string]*pendingQuestionState),
		threadUsage:        make(map[string]*usageRecord),
		nativeMirrors:      make(map[string]*nativeMirror),
		worktreeRepoMisses: make(map[string]struct{}),
		deleted:            make(map[string]struct{}),
		stop:               make(chan struct{}),
		closeDone:          make(chan struct{}),
	}
	s.mobile = cfg.Mobile
	if s.mobile == nil {
		s.mobile = mobile.NewManager(mobile.Config{
			ListenAddr: cfg.ListenAddr,
			Handler:    s,
			Logger:     logger,
		})
	}
	s.projectRoots = projectRoots(cfg.ProjectRoots)
	switch {
	case cfg.PickFolder != nil:
		s.pickFolder = cfg.PickFolder
	case runtime.GOOS == "darwin":
		s.pickFolder = darwinFolderPicker
	}
	switch {
	case cfg.OpenTarget != nil:
		s.openTarget = cfg.OpenTarget
	case runtime.GOOS == "darwin" || runtime.GOOS == "linux":
		s.openTarget = defaultTargetOpener
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.janitor()
	}()
	s.routes()
	return s
}

// newMCPKey returns a per-process 256-bit hex secret. crypto/rand failure means
// the host has no working entropy source, so there is no safe way to serve.
func newMCPKey() string {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("httpapi: crypto/rand unavailable: " + err.Error())
	}
	return fmt.Sprintf("%x", raw)
}

// projectRoots returns the explicit roots or the home-relative defaults.
func projectRoots(configured []string) []string {
	if configured != nil {
		return configured
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	roots := make([]string, 0, len(defaultProjectRootNames))
	for _, name := range defaultProjectRootNames {
		roots = append(roots, filepath.Join(home, name))
	}
	return roots
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /", s.handleStatic)
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/prefs", s.handlePrefs)
	s.mux.HandleFunc("PATCH /api/prefs", s.handlePrefs)
	s.mux.HandleFunc("GET /api/models", s.handleModels)
	s.mux.HandleFunc("GET /api/projects", s.handleListProjects)
	s.mux.HandleFunc("POST /api/pick-folder", s.handlePickFolder)
	s.mux.HandleFunc("POST /api/open", s.handleOpen)
	s.mux.HandleFunc("GET /api/file", s.handleReadFile)
	s.mux.HandleFunc("GET /api/threads", s.handleListThreads)
	s.mux.HandleFunc("POST /api/threads", s.handleCreateThread)
	s.mux.HandleFunc("GET /api/threads/{id}", s.handleGetThread)
	s.mux.HandleFunc("PATCH /api/threads/{id}", s.handlePatchThread)
	s.mux.HandleFunc("DELETE /api/threads/{id}", s.handleDeleteThread)
	s.mux.HandleFunc("POST /api/threads/{id}/messages", s.handleSendMessage)
	s.mux.HandleFunc("POST /api/threads/{id}/messages/{mid}/edit", s.handleEditMessage)
	s.mux.HandleFunc("GET /api/threads/{id}/attachments/{aid}", s.handleGetAttachment)
	s.mux.HandleFunc("POST /api/threads/{id}/cancel", s.handleCancelTurn)
	s.mux.HandleFunc("GET /api/threads/{id}/queue", s.handleGetQueue)
	s.mux.HandleFunc("PATCH /api/threads/{id}/queue/{qid}", s.handlePatchQueueItem)
	s.mux.HandleFunc("DELETE /api/threads/{id}/queue/{qid}", s.handleDeleteQueueItem)
	s.mux.HandleFunc("DELETE /api/threads/{id}/queue", s.handleClearQueue)
	s.mux.HandleFunc("POST /api/threads/{id}/queue/reorder", s.handleReorderQueue)
	s.mux.HandleFunc("POST /api/threads/{id}/queue/resume", s.handleResumeQueue)
	s.mux.HandleFunc("POST /api/threads/{id}/queue/{qid}/send-now", s.handleSendNow)
	s.mux.HandleFunc("GET /api/threads/{id}/events", s.handleEvents)
	s.mux.HandleFunc("GET /api/threads/{id}/handoff", s.handleHandoffPreview)
	s.mux.HandleFunc("GET /api/threads/{id}/checkpoint", s.handleCheckpoint)
	s.mux.HandleFunc("POST /api/threads/{id}/revert", s.handleRevert)
	s.mux.HandleFunc("GET /api/threads/{id}/git/status", s.gitAction(s.gitStatus))
	s.mux.HandleFunc("POST /api/threads/{id}/git/suggest", s.gitAction(s.gitSuggest))
	s.mux.HandleFunc("POST /api/threads/{id}/git/commit", s.gitAction(s.gitCommit))
	s.mux.HandleFunc("POST /api/threads/{id}/git/push", s.gitAction(s.gitPush))
	s.mux.HandleFunc("POST /api/threads/{id}/git/pr", s.gitAction(s.gitPR))
	s.mux.HandleFunc("POST /api/threads/{id}/git/merge", s.gitAction(s.gitMerge))
	s.mux.HandleFunc("GET /api/threads/{id}/diff", s.handleDiff)
	s.mux.HandleFunc("POST /api/threads/{id}/questions/{qid}", s.handleAnswerQuestion)
	s.mux.HandleFunc("GET /api/commands", s.handleCommands)
	s.mux.HandleFunc("GET /api/usage", s.handleUsage)
	s.mux.HandleFunc("GET /api/mobile/status", s.handleMobileStatus)
	s.mux.HandleFunc("POST /api/mobile/enable", s.handleMobileEnable)
	s.mux.HandleFunc("POST /api/mobile/disable", s.handleMobileDisable)
	s.mux.HandleFunc("POST /api/mobile/pair", s.handleMobilePair)
	s.mux.HandleFunc("POST /api/mobile/pair/exchange", s.handleMobilePairExchange)
	s.mux.Handle("POST /mcp", s.trackMCP(mcp.NewServer(s)))
}

// ServeHTTP applies cross-site protection, the internal MCP secret, and the
// optional bearer token to /api/*. Static assets stay public.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.allowedHost(r.Host) {
		writeError(w, http.StatusMisdirectedRequest, "host not allowed")
		return
	}
	// Browsers always send Origin (or Sec-Fetch-Site) on cross-origin writes.
	// curl and local ACP agents send neither, and pass through.
	if !sameSiteRequest(r) && !s.tailscaleSameSiteAllowed(r) {
		writeError(w, http.StatusForbidden, "cross-site request rejected")
		return
	}
	if r.URL.Path == "/mcp" && !s.mcpAuthorized(r) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") && !isMobilePairExchange(r) {
		authorized := true
		switch {
		case s.token != "":
			authorized = s.authorizedWithToken(r, s.token)
		case s.mobile != nil && s.mobile.Enabled():
			authorized = s.directLoopbackRequest(r) ||
				s.tailscaleUserRequest(r) ||
				s.authorizedWithToken(r, s.effectiveMobileToken())
		}
		if !authorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="acp-connector"`)
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.startPublisher()
		defer s.finishPublisher()
	}
	if gzipEligible(r) {
		gw := newGzipResponseWriter(w)
		defer gw.finish()
		w = gw
	}
	s.mux.ServeHTTP(w, r)
}

// --- API response compression -------------------------------------------

// gzipMinBytes is the smallest JSON body worth compressing; below it the gzip
// header/trailer overhead and CPU cost outweigh the savings.
const gzipMinBytes = 1024

var gzipWriterPool = sync.Pool{New: func() any {
	zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return zw
}}

// gzipEligible selects /api/ requests whose JSON responses may be compressed.
// SSE streams and attachment downloads are excluded: the former must flush
// frame-by-frame, the latter are binary and often already compressed.
func gzipEligible(r *http.Request) bool {
	path := r.URL.Path
	return r.Method != http.MethodHead &&
		strings.HasPrefix(path, "/api/") &&
		!strings.HasSuffix(path, "/events") &&
		!strings.Contains(path, "/attachments/") &&
		acceptsGzip(r)
}

// gzipResponseWriter buffers the first gzipMinBytes of a response to decide
// whether to compress it. Only application/json bodies at or above the
// threshold are gzipped, using a pooled *gzip.Writer; everything else passes
// through unchanged.
type gzipResponseWriter struct {
	http.ResponseWriter
	status    int
	buf       []byte
	zw        *gzip.Writer
	committed bool
}

func newGzipResponseWriter(w http.ResponseWriter) *gzipResponseWriter {
	return &gzipResponseWriter{ResponseWriter: w}
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

func (g *gzipResponseWriter) WriteHeader(status int) {
	if g.committed || g.status != 0 {
		return
	}
	if status < 200 || status == http.StatusNoContent || status == http.StatusNotModified {
		// Informational and bodiless responses go straight through.
		if status >= 200 {
			g.committed = true
		}
		g.ResponseWriter.WriteHeader(status)
		return
	}
	g.status = status
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if g.committed {
		if g.zw != nil {
			return g.zw.Write(p)
		}
		return g.ResponseWriter.Write(p)
	}
	if g.status == 0 {
		g.status = http.StatusOK
	}
	if !g.compressible() {
		g.commit(false)
		return g.ResponseWriter.Write(p)
	}
	if len(g.buf) == 0 && len(p) >= gzipMinBytes {
		// Common case: writeJSON hands over the whole body in one call.
		g.commit(true)
		return g.zw.Write(p)
	}
	g.buf = append(g.buf, p...)
	if len(g.buf) >= gzipMinBytes {
		g.commit(true)
		if _, err := g.zw.Write(g.buf); err != nil {
			return 0, err
		}
		g.buf = nil
	}
	return len(p), nil
}

func (g *gzipResponseWriter) compressible() bool {
	header := g.Header()
	if header.Get("Content-Encoding") != "" {
		return false
	}
	mediaType, _, _ := strings.Cut(header.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "application/json")
}

// commit sends the headers, switching to gzip when compress is true.
func (g *gzipResponseWriter) commit(compress bool) {
	g.committed = true
	header := g.Header()
	if g.compressible() {
		header.Add("Vary", "Accept-Encoding")
	}
	if compress {
		header.Set("Content-Encoding", "gzip")
		header.Del("Content-Length")
		g.zw = gzipWriterPool.Get().(*gzip.Writer)
		g.zw.Reset(g.ResponseWriter)
	}
	g.ResponseWriter.WriteHeader(g.status)
}

// Flush commits whatever is buffered and pushes it to the client.
func (g *gzipResponseWriter) Flush() {
	if !g.committed && g.status != 0 {
		g.flushBuffered()
	}
	if g.zw != nil {
		_ = g.zw.Flush()
	}
	if flusher, ok := g.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (g *gzipResponseWriter) flushBuffered() {
	g.commit(false)
	if len(g.buf) > 0 {
		_, _ = g.ResponseWriter.Write(g.buf)
		g.buf = nil
	}
}

// finish writes any small buffered body uncompressed and returns the gzip
// writer to the pool.
func (g *gzipResponseWriter) finish() {
	if !g.committed && g.status != 0 {
		g.flushBuffered()
	}
	if g.zw != nil {
		_ = g.zw.Close()
		g.zw.Reset(io.Discard)
		gzipWriterPool.Put(g.zw)
		g.zw = nil
	}
}

// sameSiteRequest rejects state-changing requests that a browser marks as
// cross-origin. It deliberately accepts requests with neither header so
// non-browser clients (curl, ACP, tests) keep working.
func sameSiteRequest(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return true
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host == "" || !strings.EqualFold(parsed.Host, r.Host) {
			return false
		}
	}
	if site := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); site != "" {
		if !strings.EqualFold(site, "same-origin") && !strings.EqualFold(site, "none") {
			return false
		}
	}
	return true
}

// tailscaleSameSiteAllowed accepts Origin values for the active Tailscale DNS
// name from loopback requests, because `tailscale serve` rewrites r.Host to the
// local loopback address before forwarding.
func (s *Server) tailscaleSameSiteAllowed(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return false
	}
	if s.mobile == nil || !isLoopbackRemote(r.RemoteAddr) {
		return false
	}
	allowedHost := strings.TrimSuffix(s.mobile.ActiveTailscaleHost(), ".")
	if allowedHost == "" {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" || !strings.EqualFold(parsed.Hostname(), allowedHost) {
		return false
	}
	if site := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); site != "" {
		if !strings.EqualFold(site, "same-origin") && !strings.EqualFold(site, "none") {
			return false
		}
	}
	return true
}

// trackMCP counts the request as an in-flight MCP call of its thread.
func (s *Server) trackMCP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		thread := strings.TrimSpace(firstNonEmpty(r.URL.Query().Get("thread_id"), r.Header.Get("X-Thread-ID")))
		if thread == "" {
			next.ServeHTTP(w, r)
			return
		}
		s.mu.Lock()
		s.mcpCalls[thread]++
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			if s.mcpCalls[thread]--; s.mcpCalls[thread] <= 0 {
				delete(s.mcpCalls, thread)
			}
			s.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

// mcpBusy reports whether threadID has an MCP tool call in flight.
func (s *Server) mcpBusy(threadID string) func() bool {
	return func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.mcpCalls[threadID] > 0
	}
}

// allowedHost blocks DNS rebinding: a hostile page whose domain resolves to
// loopback reaches us with its own name in Host. IP literals cannot be
// rebound, so they (loopback, LAN, Tailscale IPs) pass, as do localhost, the
// configured base URL host and the active Tailscale DNS name.
func (s *Server) allowedHost(hostport string) bool {
	host := strings.TrimSuffix(strings.TrimSpace(hostPart(hostport)), ".")
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	if net.ParseIP(host) != nil {
		return true
	}
	if base, err := url.Parse(s.mcpBase); err == nil && base.Hostname() != "" &&
		strings.EqualFold(host, strings.TrimSuffix(base.Hostname(), ".")) {
		return true
	}
	if s.mobile != nil {
		if ts := strings.TrimSuffix(s.mobile.ActiveTailscaleHost(), "."); ts != "" && strings.EqualFold(host, ts) {
			return true
		}
	}
	return false
}

func isMobilePairExchange(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == mobilePairExchangePath
}

func isLoopbackRemote(remoteAddr string) bool {
	host := hostPart(strings.TrimSpace(remoteAddr))
	if host == "" {
		return false
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackHost(hostport string) bool {
	host := strings.TrimSpace(hostPart(hostport))
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hostPart(addr string) string {
	if addr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return strings.Trim(addr, "[]")
}

// directLoopbackRequest reports whether a request came directly from the
// local machine and was not proxied by Tailscale or another forwarder.
func (s *Server) directLoopbackRequest(r *http.Request) bool {
	if !isLoopbackRemote(r.RemoteAddr) || !isLoopbackHost(r.Host) {
		return false
	}
	for _, header := range []string{"X-Forwarded-For", "X-Forwarded-Host", "Tailscale-User-Login"} {
		if strings.TrimSpace(r.Header.Get(header)) != "" {
			return false
		}
	}
	return true
}

// tailscaleUserRequest reports whether r arrived via the local `tailscale serve`
// proxy from the tailnet owner while Tailscale mode is active. Tailscale strips
// client-supplied Tailscale-User-Login headers before proxying, so a loopback
// request carrying the owner's login is authenticated by the local Tailscale
// daemon. Only the owner is trusted: every other tailnet member and share can
// reach the Mac but must fall back to the bearer token. If the owner login is
// unknown, return false so the client falls back to the bearer token as well.
func (s *Server) tailscaleUserRequest(r *http.Request) bool {
	if s.mobile == nil || s.mobile.ActiveTailscaleHost() == "" {
		return false
	}
	if !isLoopbackRemote(r.RemoteAddr) {
		return false
	}
	owner := strings.TrimSpace(s.mobile.ActiveTailscaleOwner())
	if owner == "" {
		return false
	}
	login := strings.TrimSpace(r.Header.Get("Tailscale-User-Login"))
	return login != "" && strings.EqualFold(login, owner)
}

// mcpAuthorized constant-time matches the per-process MCP secret. ACP sessions
// receive it in the mcpServers URL built by mcpURL.
func (s *Server) mcpAuthorized(r *http.Request) bool {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		key = strings.TrimSpace(r.Header.Get("X-MCP-Key"))
	}
	if key == "" || s.mcpKey == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(key), []byte(s.mcpKey)) == 1
}

// Close shuts the API down: it rejects new work, cancels active turns, tasks,
// and questions, closes SSE clients, and waits (bounded) for background turn
// goroutines to exit before returning. Callers may then close the store.
// Close is idempotent; a second caller waits for the first to finish draining.
func (s *Server) Close() {
	s.mu.Lock()
	if s.closed {
		done := s.closeDone
		s.mu.Unlock()
		<-done
		return
	}
	s.closed = true
	turns := make([]*turnState, 0, len(s.turns))
	for _, turn := range s.turns {
		turns = append(turns, turn)
	}
	taskCancels := make([]context.CancelFunc, 0, len(s.tasks))
	for _, task := range s.tasks {
		if task.cancel != nil {
			taskCancels = append(taskCancels, task.cancel)
		}
	}
	hubs := make([]*hub, 0, len(s.hubs))
	for _, h := range s.hubs {
		hubs = append(hubs, h)
	}
	questions := make([]*pendingQuestionState, 0, len(s.questions))
	for _, question := range s.questions {
		questions = append(questions, question)
	}
	s.nativeMirrors = make(map[string]*nativeMirror)
	s.mu.Unlock()

	if s.mobile != nil {
		s.mobile.Close()
	}

	close(s.stop)
	for _, turn := range turns {
		turn.cancel()
	}
	for _, cancel := range taskCancels {
		cancel()
	}
	// Unblock every ask_question tool so an in-flight MCP call never leaks.
	for _, question := range questions {
		deliverQuestionResult(question, mcp.AskQuestionResult{Cancelled: true})
	}
	for _, h := range hubs {
		h.close()
	}

	// Turn goroutines may still persist a terminal status; bound the wait so a
	// wedged provider cannot hang shutdown forever.
	drained := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(closeDrainWait):
		s.logger.Printf("shutdown: background goroutines still running after %s", closeDrainWait)
	}
	close(s.closeDone)
}

func (s *Server) startPublisher()  { s.mu.Lock(); s.publishers++; s.mu.Unlock() }
func (s *Server) finishPublisher() { s.mu.Lock(); s.publishers--; s.mu.Unlock() }

// spawn runs fn as a tracked goroutine, or reports false when the server is
// already shutting down so the caller can unwind without starting new work.
func (s *Server) spawn(fn func()) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	s.wg.Add(1)
	s.publishers++
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer s.finishPublisher()
		fn()
	}()
	return true
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// janitor periodically drops idle runtime state so a long-lived daemon stays
// within its memory budget.
func (s *Server) janitor() {
	ticker := time.NewTicker(janitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case now := <-ticker.C:
			s.prune(now)
		}
	}
}

// prune removes replay rings for threads with no active turn or subscriber,
// finished tasks past the retention window, and stale usage readings.
func (s *Server) prune(now time.Time) {
	s.mu.Lock()
	if s.publishers == 0 && len(s.deleted) > 0 {
		s.deleted = make(map[string]struct{})
	}
	for id, h := range s.hubs {
		if s.turns[id] != nil {
			continue
		}
		if h.evictIdle(now, hubIdleTTL) {
			delete(s.hubs, id)
		}
	}

	cutoff := now.Add(-taskRetainTTL)
	type retainedTask struct {
		id      string
		created time.Time
	}
	finished := make([]retainedTask, 0, len(s.tasks))
	for id, task := range s.tasks {
		if task.terminalBefore(cutoff) {
			delete(s.tasks, id)
			continue
		}
		if !task.active() {
			finished = append(finished, retainedTask{id: id, created: task.createdAt})
		}
	}
	if len(s.tasks) > maxRetainedTasks {
		sort.Slice(finished, func(i, j int) bool { return finished[i].created.Before(finished[j].created) })
		for _, old := range finished {
			if len(s.tasks) <= maxRetainedTasks {
				break
			}
			delete(s.tasks, old.id)
		}
	}

	for id, record := range s.threadUsage {
		if now.Sub(record.updated) > usageIdleTTL {
			delete(s.threadUsage, id)
		}
	}
	s.mu.Unlock()
}

func (s *Server) authorizedWithToken(r *http.Request, expected string) bool {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if token == "" {
		token = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if token == "" || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

// --- health & models ----------------------------------------------------

type providerHealth struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	names := sortedProviders(s.providers)
	providers := make([]providerHealth, 0, len(names))
	for _, name := range names {
		providers = append(providers, providerHealth{Name: name, OK: s.providers[name] != nil})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"rssMB":     peakRSSMB(),
		"providers": providers,
	})
}

// peakRSSMB reports the process's peak resident set size. Current RSS on
// Darwin needs Mach task_info (CGO), so the badge is labelled as a peak.
func peakRSSMB() float64 {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err == nil {
		bytes := float64(usage.Maxrss)
		// Darwin reports Maxrss in bytes; Linux reports KiB.
		if runtime.GOOS != "darwin" {
			bytes *= 1024
		}
		return bytes / (1024 * 1024)
	}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return float64(stats.Sys) / (1024 * 1024)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	cwd, _ := os.Getwd()
	models, fallbackProviders := s.fetchModels(r.Context(), cwd)
	writeJSON(w, http.StatusOK, map[string]any{
		"models":            models,
		"fallback":          len(fallbackProviders) > 0,
		"fallbackProviders": fallbackProviders,
	})
}

func (s *Server) fetchModels(parent context.Context, cwd string) ([]provider.ModelInfo, []string) {
	names := sortedProviders(s.providers)

	// Each provider probes independently with its own timeout, in parallel, so
	// one slow (or still booting) server cannot starve the other's list.
	type providerModels struct {
		name     string
		models   []provider.ModelInfo
		fellBack bool
	}
	results := make([]providerModels, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		p := s.providers[name]
		if p == nil {
			continue
		}
		wg.Add(1)
		go func(i int, name string, p provider.Provider) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					s.logger.Printf("models: %s: panic: %v", name, r)
					results[i] = providerModels{name: name, models: fallbackModels(name), fellBack: true}
				}
			}()
			ctx, cancel := context.WithTimeout(parent, defaultModelsTimeout)
			defer cancel()

			found, err := p.Models(ctx, cwd)
			fellBack := false
			if err != nil || len(found) == 0 {
				// ErrNoModels is expected while OpenCode boots or is signed out;
				// only real transport failures are worth logging.
				if err != nil && !errors.Is(err, provider.ErrNoModels) {
					s.logger.Printf("models: %s: %v", name, err)
				}
				found = fallbackModels(name)
				fellBack = true
			}
			results[i] = providerModels{name: name, models: found, fellBack: fellBack}
		}(i, name, p)
	}
	wg.Wait()

	models := make([]provider.ModelInfo, 0, 8)
	seen := make(map[string]bool)
	for _, result := range results {
		for _, model := range result.models {
			model.Provider = result.name
			key := model.Provider + "\x00" + model.ID
			if model.ID == "" || seen[key] {
				continue
			}
			seen[key] = true
			models = append(models, model)
		}
	}

	// Any provider can serve a hardcoded placeholder while its real catalog is
	// unavailable (OpenCode booting, Codex signed out, ACP probing). Tell the UI
	// so it never shrinks a populated picker to that placeholder.
	fallbackProviders := make([]string, 0, len(results))
	for _, result := range results {
		if result.fellBack {
			fallbackProviders = append(fallbackProviders, result.name)
		}
	}
	if parent.Err() == nil || errors.Is(parent.Err(), context.DeadlineExceeded) {
		s.catalog.update(models, fallbackProviders)
	}
	return models, fallbackProviders
}

func fallbackModels(providerName string) []provider.ModelInfo {
	switch providerName {
	case store.ProviderOpenCode:
		return []provider.ModelInfo{
			{Provider: store.ProviderOpenCode, ID: store.DefaultOpenCodeModel, Label: "DeepSeek V4.1 Flash"},
			{Provider: store.ProviderOpenCode, ID: "opencode-go/deepseek-v4-pro", Label: "DeepSeek V4 Pro"},
		}
	case store.ProviderCodex:
		return []provider.ModelInfo{{Provider: store.ProviderCodex, ID: store.DefaultCodexModel, Label: "Codex (default)"}}
	case store.ProviderACP:
		return []provider.ModelInfo{
			{Provider: store.ProviderACP, ID: store.DefaultACPModel, Label: "Gemini 4 Neon (High)"},
		}
	case store.ProviderClaude:
		return []provider.ModelInfo{{Provider: store.ProviderClaude, ID: store.DefaultClaudeModel, Label: "Claude (default)"}}
	default:
		return nil
	}
}

func sortedProviders(providers map[string]provider.Provider) []string {
	// The UI orders ACP (Gemini), Claude, then OpenCode (DeepSeek); any other
	// providers follow in deterministic alphabetical order.
	order := []string{store.ProviderACP, store.ProviderClaude, store.ProviderOpenCode}
	names := make([]string, 0, len(providers))
	for _, name := range order {
		if _, ok := providers[name]; ok {
			names = append(names, name)
		}
	}
	var rest []string
	for name := range providers {
		if !slices.Contains(order, name) {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	return append(names, rest...)
}

// --- shared helpers -----------------------------------------------------

func (s *Server) hubFor(threadID string) *hub {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		h := newHub()
		h.close()
		return h
	}
	if _, gone := s.deleted[threadID]; gone {
		// A deleted thread gets a throwaway closed hub: late publishers no-op
		// and no map entry can resurrect a zombie stream.
		h := newHub()
		h.close()
		return h
	}
	h := s.hubs[threadID]
	if h == nil {
		h = newHub()
		s.hubs[threadID] = h
	}
	return h
}

func (s *Server) turnActive(threadID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turns[threadID] != nil
}

func (s *Server) mcpURL(threadID string) string {
	if s.mcpBase == "" {
		return ""
	}
	return s.mcpBase + "/mcp?thread_id=" + url.QueryEscape(threadID) + "&key=" + url.QueryEscape(s.mcpKey)
}

func (s *Server) knownProvider(name string) bool {
	if s != nil && s.providers[name] != nil {
		return true
	}
	return name == store.ProviderOpenCode || name == store.ProviderACP || name == store.ProviderCodex
}

func defaultModel(providerName string) string {
	switch providerName {
	case store.ProviderCodex:
		return store.DefaultCodexModel
	case store.ProviderACP:
		return store.DefaultACPModel
	case store.ProviderClaude:
		return store.DefaultClaudeModel
	case store.ProviderOpenCode:
		return store.DefaultOpenCodeModel
	default:
		return "default"
	}
}

func (s *Server) providerSession(thread *store.Thread, providerName string) (string, int) {
	if thread == nil {
		return "", 0
	}
	if s != nil && s.store != nil {
		if sid, seq, err := s.store.GetProviderSession(thread.ID, providerName); err == nil {
			return sid, seq
		}
	}
	return sessionIDFor(thread, providerName), 0
}

func sessionIDFor(thread *store.Thread, providerName string) string {
	if thread == nil {
		return ""
	}
	if providerName == store.ProviderACP {
		if thread.ACPSessionID != nil {
			return *thread.ACPSessionID
		}
		return ""
	}
	if providerName == store.ProviderCodex {
		if thread.CodexSessionID != nil {
			return *thread.CodexSessionID
		}
		return ""
	}
	// Only OpenCode owns the remaining legacy column: a generic provider
	// (such as claude) must never resume another provider's session id.
	if providerName == store.ProviderOpenCode && thread.OpenCodeSessionID != nil {
		return *thread.OpenCodeSessionID
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func firstStringPtr(values ...*string) *string {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

func shortID() string {
	const alphabet = "0123456789abcdef"
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano()&0xffffffff)
	}
	out := make([]byte, len(raw)*2)
	for i, b := range raw {
		out[i*2] = alphabet[b>>4]
		out[i*2+1] = alphabet[b&0x0f]
	}
	return string(out)
}

// decodeJSON parses exactly one non-null JSON value with a JSON content type.
// Rejecting other media types blocks preflight-free cross-site form posts; the
// strict trailing check keeps a valid object from smuggling a second payload.
func decodeJSON(w http.ResponseWriter, r *http.Request, out any) error {
	return decodeJSONLimit(w, r, out, maxRequestBody)
}

// decodeJSONLimit is decodeJSON with an explicit body cap. Only the message
// upload route needs the larger limit; every other route stays at 2 MiB.
func decodeJSONLimit(w http.ResponseWriter, r *http.Request, out any, limit int64) error {
	contentType := strings.TrimSpace(r.Header.Get("Content-Type"))
	if contentType == "" {
		return errors.New("content-type must be application/json")
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return errors.New("content-type must be application/json")
	}

	body := http.MaxBytesReader(w, r.Body, limit)
	defer body.Close()

	reader := bufio.NewReader(body)
	var first byte
	for {
		peeked, err := reader.Peek(1)
		if err != nil {
			break
		}
		switch peeked[0] {
		case ' ', '\t', '\r', '\n':
			_, _ = reader.Discard(1)
			continue
		}
		first = peeked[0]
		break
	}

	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if first == 'n' {
		// The only JSON value starting with 'n' is the null literal, which
		// silently leaves struct targets untouched if we let Decode accept it.
		return errors.New("invalid JSON body: null is not allowed")
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("invalid JSON body: trailing data after the first value")
		}
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": message})
}

func writeStoreError(w http.ResponseWriter, err error, notFound string) {
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, notFound)
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}
