// Package httpapi serves the REST/SSE API, the embedded web UI, and the
// delegation MCP endpoint described by SPEC.md §5.
package httpapi

import (
	"bytes"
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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
	"github.com/Dachacho/acp-connector/web"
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
	Logger         *log.Logger
}

// Server implements http.Handler and mcp.Delegator.
type Server struct {
	store     *store.Store
	providers map[string]provider.Provider
	token     string
	mcpBase   string
	worktrees string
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

	mu            sync.Mutex
	hubs          map[string]*hub
	turns         map[string]*turnState
	queues        map[string]*promptQueue
	tasks         map[string]*delegateTask
	questions     map[string]*pendingQuestionState
	threadUsage   map[string]*usageRecord
	nativeMirrors map[string]*nativeMirror
	// deleted remembers thread ids whose rows are gone, so a late ask_question
	// defer (or a finishing turn) cannot resurrect a zombie hub.
	deleted map[string]struct{}

	// closed rejects new turns, streams, questions, and delegations while the
	// daemon drains. wg tracks the turn goroutines that must exit before the
	// store and providers are closed.
	closed    bool
	wg        sync.WaitGroup
	stop      chan struct{}
	closeDone chan struct{}
}

// New returns a Server. The provider map keys are "opencode" and "acp".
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
		store:          cfg.Store,
		providers:      cfg.Providers,
		token:          strings.TrimSpace(cfg.Token),
		mcpBase:        strings.TrimRight(strings.TrimSpace(cfg.MCPBaseURL), "/"),
		mcpKey:         newMCPKey(),
		worktrees:      worktreeRoot,
		attachmentsDir: attachmentsDir,
		logger:         logger,
		mux:            http.NewServeMux(),
		hubs:           make(map[string]*hub),
		turns:          make(map[string]*turnState),
		queues:         make(map[string]*promptQueue),
		tasks:          make(map[string]*delegateTask),
		questions:      make(map[string]*pendingQuestionState),
		threadUsage:    make(map[string]*usageRecord),
		nativeMirrors:  make(map[string]*nativeMirror),
		deleted:        make(map[string]struct{}),
		stop:           make(chan struct{}),
		closeDone:      make(chan struct{}),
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
	s.mux.HandleFunc("GET /api/threads/{id}/attachments/{aid}", s.handleGetAttachment)
	s.mux.HandleFunc("POST /api/threads/{id}/cancel", s.handleCancelTurn)
	s.mux.HandleFunc("GET /api/threads/{id}/queue", s.handleGetQueue)
	s.mux.HandleFunc("PATCH /api/threads/{id}/queue/{qid}", s.handlePatchQueueItem)
	s.mux.HandleFunc("DELETE /api/threads/{id}/queue/{qid}", s.handleDeleteQueueItem)
	s.mux.HandleFunc("DELETE /api/threads/{id}/queue", s.handleClearQueue)
	s.mux.HandleFunc("POST /api/threads/{id}/queue/resume", s.handleResumeQueue)
	s.mux.HandleFunc("POST /api/threads/{id}/queue/{qid}/send-now", s.handleSendNow)
	s.mux.HandleFunc("GET /api/threads/{id}/events", s.handleEvents)
	s.mux.HandleFunc("GET /api/threads/{id}/diff", s.handleDiff)
	s.mux.HandleFunc("POST /api/threads/{id}/questions/{qid}", s.handleAnswerQuestion)
	s.mux.HandleFunc("GET /api/commands", s.handleCommands)
	s.mux.HandleFunc("GET /api/usage", s.handleUsage)
	s.mux.HandleFunc("PUT /api/usage/limits", s.handleUsageLimits)
	s.mux.Handle("POST /mcp", mcp.NewServer(s))
}

// ServeHTTP applies cross-site protection, the internal MCP secret, and the
// optional bearer token to /api/*. Static assets stay public.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Browsers always send Origin (or Sec-Fetch-Site) on cross-origin writes.
	// curl and local ACP agents send neither, and pass through.
	if !sameSiteRequest(r) {
		writeError(w, http.StatusForbidden, "cross-site request rejected")
		return
	}
	if r.URL.Path == "/mcp" && !s.mcpAuthorized(r) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if s.token != "" && strings.HasPrefix(r.URL.Path, "/api/") && !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="acp-connector"`)
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	s.mux.ServeHTTP(w, r)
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
	// Queued follow-ups die with the process: they are in-memory only and no
	// persisted message references their attachment bytes yet.
	queued := make([]provider.QueuedPrompt, 0, len(s.queues))
	for _, q := range s.queues {
		queued = append(queued, q.items...)
	}
	s.queues = make(map[string]*promptQueue)
	s.mu.Unlock()

	close(s.stop)
	for _, item := range queued {
		s.removeAttachmentFiles(queueAttachments(item))
	}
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

// spawn runs fn as a tracked goroutine, or reports false when the server is
// already shutting down so the caller can unwind without starting new work.
func (s *Server) spawn(fn func()) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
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

func (s *Server) authorized(r *http.Request) bool {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if token == "" {
		token = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) == 1
}

// --- static assets ------------------------------------------------------

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	name := ""
	contentType := ""
	switch {
	case r.URL.Path == "/" || r.URL.Path == "/index.html":
		name = "index.html"
		contentType = "text/html; charset=utf-8"
	case strings.HasPrefix(r.URL.Path, "/js/"):
		// Native ES modules are served as flat, single-segment files only:
		// no subdirectories, no dot-segments, so the embed FS cannot be walked.
		asset := strings.TrimPrefix(r.URL.Path, "/js/")
		if asset == "" || asset == "." || asset == ".." ||
			strings.ContainsAny(asset, `/\`) || !strings.HasSuffix(asset, ".js") {
			http.NotFound(w, r)
			return
		}
		name = "js/" + asset
		contentType = "text/javascript; charset=utf-8"
	case r.URL.Path == "/style.css":
		name = "style.css"
		contentType = "text/css; charset=utf-8"
	case r.URL.Path == "/favicon.ico":
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		http.NotFound(w, r)
		return
	}

	data, err := web.Assets.ReadFile(name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "asset unavailable: "+name)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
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
		"rssMB":     residentRSSMB(),
		"providers": providers,
	})
}

func residentRSSMB() float64 {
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
			ctx, cancel := context.WithTimeout(r.Context(), defaultModelsTimeout)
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
			key := model.Provider + "\x00" + model.ID
			if model.ID == "" || seen[key] {
				continue
			}
			seen[key] = true
			models = append(models, model)
		}
	}

	// OpenCode serves two hardcoded models when /api/model is not answering
	// yet (typical during boot). Tell the UI so it can retry the real catalog.
	fallback := false
	for _, result := range results {
		if result.name == store.ProviderOpenCode && result.fellBack {
			fallback = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models, "fallback": fallback})
}

func fallbackModels(providerName string) []provider.ModelInfo {
	switch providerName {
	case store.ProviderOpenCode:
		return []provider.ModelInfo{
			{Provider: store.ProviderOpenCode, ID: store.DefaultOpenCodeModel, Label: "DeepSeek V4.1 Flash"},
			{Provider: store.ProviderOpenCode, ID: "opencode-go/deepseek-v4-pro", Label: "DeepSeek V4 Pro"},
		}
	case store.ProviderACP:
		return []provider.ModelInfo{
			{Provider: store.ProviderACP, ID: store.DefaultACPModel, Label: "Gemini 4 Neon (High)"},
		}
	default:
		return nil
	}
}

func sortedProviders(providers map[string]provider.Provider) []string {
	// The UI orders ACP (Gemini) before OpenCode (DeepSeek).
	order := []string{store.ProviderACP, store.ProviderOpenCode}
	names := make([]string, 0, len(providers))
	for _, name := range order {
		if _, ok := providers[name]; ok {
			names = append(names, name)
		}
	}
	for name := range providers {
		if name != store.ProviderACP && name != store.ProviderOpenCode {
			names = append(names, name)
		}
	}
	return names
}

// --- threads ------------------------------------------------------------

type createThreadRequest struct {
	Title             string `json:"title"`
	CWD               string `json:"cwd"`
	Provider          string `json:"provider"`
	ActiveProvider    string `json:"activeProvider"`
	Model             string `json:"model"`
	ActiveModel       string `json:"activeModel"`
	CreateWorktree    bool   `json:"createWorktree"`
	Branch            string `json:"branch"`
	ParentThreadID    string `json:"parentThreadId"`
	ParentThreadIDSnk string `json:"parent_thread_id"`
}

// threadSummary is a thread row plus the live prompt (if any) blocking it, so
// the sidebar can show "needs input" even after a reload.
type threadSummary struct {
	store.Thread
	PendingQuestion *provider.PendingQuestion `json:"pendingQuestion,omitempty"`
}

// listThreads returns top-level threads and lazily records the source repo of
// worktree threads created before worktree_repo existed. Backfill is
// best-effort: a failure leaves the column empty and the UI groups by cwd.
func (s *Server) listThreads() ([]store.Thread, error) {
	threads, err := s.store.ListThreads()
	if err != nil {
		return nil, err
	}
	for i := range threads {
		s.backfillWorktreeRepo(&threads[i])
	}
	return threads, nil
}

// backfillWorktreeRepo resolves and stores a worktree's source repository once.
// SetThreadWorktreeRepo leaves updated_at untouched, so the sidebar order holds.
func (s *Server) backfillWorktreeRepo(thread *store.Thread) {
	if thread.WorktreeBranch == nil || thread.WorktreeRepo != nil {
		return
	}
	repo, err := worktreeSourceRepo(thread.CWD)
	if err != nil || repo == "" {
		return
	}
	if err := s.store.SetThreadWorktreeRepo(thread.ID, repo); err != nil {
		return
	}
	thread.WorktreeRepo = &repo
}

func (s *Server) handleListThreads(w http.ResponseWriter, _ *http.Request) {
	threads, err := s.listThreads()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pending := s.pendingQuestions()
	rows := make([]threadSummary, len(threads))
	for i, thread := range threads {
		rows[i] = threadSummary{Thread: thread, PendingQuestion: pending[thread.ID]}
	}
	writeJSON(w, http.StatusOK, map[string]any{"threads": rows})
}

func (s *Server) handleCreateThread(w http.ResponseWriter, r *http.Request) {
	var req createThreadRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	cwd := strings.TrimSpace(req.CWD)
	if cwd == "" {
		writeError(w, http.StatusBadRequest, "cwd is required")
		return
	}
	if !filepath.IsAbs(cwd) {
		writeError(w, http.StatusBadRequest, "cwd must be an absolute path: "+cwd)
		return
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		writeError(w, http.StatusBadRequest, "cwd is invalid: "+cwd)
		return
	}
	cwd = filepath.Clean(abs)
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		writeError(w, http.StatusBadRequest, "cwd is not a directory: "+cwd)
		return
	}

	providerName := firstNonEmpty(req.Provider, req.ActiveProvider, store.ProviderOpenCode)
	if !knownProvider(providerName) {
		writeError(w, http.StatusBadRequest, "unknown provider: "+providerName)
		return
	}
	model := firstNonEmpty(req.Model, req.ActiveModel, defaultModel(providerName))
	parent := firstNonEmpty(req.ParentThreadID, req.ParentThreadIDSnk)

	// Validate the parent before touching git: a bad request must never leave a
	// fresh worktree behind on disk.
	if parent != "" {
		if _, err := s.store.GetThread(parent); err != nil {
			writeError(w, http.StatusBadRequest, "parent thread not found: "+parent)
			return
		}
	}

	worktreeBranch := ""
	worktreeRepo := ""
	if req.CreateWorktree {
		branch := strings.TrimSpace(req.Branch)
		if branch == "" {
			branch = "acp/" + shortID()
		}
		dest := s.worktreeDestination(cwd, branch)
		ctx, cancel := context.WithTimeout(r.Context(), defaultGitTimeout)
		err := gitWorktreeAdd(ctx, cwd, branch, dest)
		cancel()
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		worktreeRepo = cwd
		if repo, err := worktreeSourceRepo(cwd); err == nil && repo != "" {
			worktreeRepo = repo
		}
		cwd = dest
		worktreeBranch = branch
	}

	thread, err := s.store.CreateThread(store.CreateThreadParams{
		Title:          firstNonEmpty(req.Title, placeholderTitle),
		CWD:            cwd,
		WorktreeBranch: worktreeBranch,
		WorktreeRepo:   worktreeRepo,
		ParentThreadID: parent,
		ActiveProvider: providerName,
		ActiveModel:    model,
	})
	if err != nil {
		if worktreeBranch != "" {
			removeWorktree(cwd)
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"thread": thread})
}

func (s *Server) worktreeDestination(cwd, branch string) string {
	repo := filepath.Base(filepath.Clean(cwd))
	name := sanitizeBranch(repo) + "-" + sanitizeBranch(branch)
	return filepath.Join(s.worktrees, name+"-"+shortID())
}

func (s *Server) handleGetThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	/* The topbar breadcrumb wants repo / branch / title. Worktree threads
	   already record their branch; for a normal checkout ask git once here
	   (list polling never pays this cost). */
	if thread.WorktreeBranch != nil {
		thread.GitBranch = *thread.WorktreeBranch
	} else {
		thread.GitBranch = gitCurrentBranch(r.Context(), thread.CWD)
	}
	// Read the in-flight snapshot BEFORE the transcript. A turn that completes
	// between the two reads may then appear both in the snapshot and as its
	// persisted answer, but it can never be missing from both.
	active := s.activeTurn(id)
	messages, err := s.store.ListMessages(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.decorateMessages(messages)
	children, err := s.store.ListChildThreads(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	response := map[string]any{
		"thread":   thread,
		"messages": messages,
		"children": children,
	}
	// A running turn's in-flight text/tools/thoughts are not persisted yet, so
	// clients that switch back to (or reload on) this thread hydrate from here.
	if active != nil {
		response["activeTurn"] = active
	}
	if question := s.pendingQuestion(id); question != nil {
		response["pendingQuestion"] = question
	}
	if queue := s.queueSnapshot(id); queue != nil {
		response["queue"] = queue.Items
		response["queuePaused"] = queue.Paused
	}
	if usage := s.threadUsageFor(id); usage != nil {
		response["usage"] = usage
	}
	writeJSON(w, http.StatusOK, response)
}

type patchThreadRequest struct {
	Title               *string `json:"title"`
	ActiveProvider      *string `json:"active_provider"`
	ActiveProviderCamel *string `json:"activeProvider"`
	ActiveModel         *string `json:"active_model"`
	ActiveModelCamel    *string `json:"activeModel"`
	WorktreeBranch      *string `json:"worktree_branch"`
	WorktreeBranchCamel *string `json:"worktreeBranch"`
	Status              *string `json:"status"`
	Resolved            *bool   `json:"resolved"`
}

func (s *Server) handlePatchThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req patchThreadRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	params := store.UpdateThreadParams{
		WorktreeBranch: firstStringPtr(req.WorktreeBranch, req.WorktreeBranchCamel),
		Resolved:       req.Resolved,
	}

	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			writeError(w, http.StatusBadRequest, "title must not be blank")
			return
		}
		params.Title = &title
	}

	if provider := firstStringPtr(req.ActiveProvider, req.ActiveProviderCamel); provider != nil {
		name := strings.TrimSpace(*provider)
		if !knownProvider(name) {
			writeError(w, http.StatusBadRequest, "unknown provider: "+name)
			return
		}
		if name != thread.ActiveProvider && s.turnActive(id) {
			writeError(w, http.StatusConflict, "cannot switch provider while a turn is running")
			return
		}
		params.ActiveProvider = &name
	}

	if model := firstStringPtr(req.ActiveModel, req.ActiveModelCamel); model != nil {
		activeModel := strings.TrimSpace(*model)
		if activeModel == "" {
			writeError(w, http.StatusBadRequest, "activeModel must not be blank")
			return
		}
		params.ActiveModel = &activeModel
	}

	if req.Status != nil {
		status := strings.TrimSpace(*req.Status)
		switch status {
		case store.StatusIdle, store.StatusError:
			params.Status = &status
		default:
			writeError(w, http.StatusBadRequest, "status must be idle or error")
			return
		}
	}

	thread, err = s.store.UpdateThread(id, params)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"thread": thread})
}

// errThreadDeleted rejects work addressed to a thread whose DELETE has already
// committed. Callers surface it to the tool that raced the deletion.
var errThreadDeleted = errors.New("thread was deleted")

func (s *Server) handleDeleteThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	// One transaction removes the thread and every delegated descendant.
	threads, err := s.store.DeleteThreadTree(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	deleted := make(map[string]struct{}, len(threads))
	ids := make([]string, 0, len(threads))
	for _, thread := range threads {
		deleted[thread.ID] = struct{}{}
		ids = append(ids, thread.ID)
	}

	// Collect runtime state under the map lock, then tear it down outside so a
	// provider goroutine can never deadlock against a gated cancellation.
	s.mu.Lock()
	turns := make(map[string]*turnState, len(ids))
	hubs := make([]*hub, 0, len(ids))
	taskCancels := make([]context.CancelFunc, 0, len(s.tasks))
	orphanChildren := make([]string, 0, len(s.tasks))
	for _, threadID := range ids {
		s.deleted[threadID] = struct{}{}
		if turn := s.turns[threadID]; turn != nil {
			turns[threadID] = turn
		}
		if h := s.hubs[threadID]; h != nil {
			delete(s.hubs, threadID)
			hubs = append(hubs, h)
		}
		delete(s.threadUsage, threadID)
		delete(s.queues, threadID)
	}
	for taskID, task := range s.tasks {
		_, parentGone := deleted[task.parentID]
		childID := task.childID()
		_, childGone := deleted[childID]
		if !parentGone && !childGone {
			continue
		}
		if childID != "" && !childGone {
			// The child row appeared after DeleteThreadTree ran, so its cascade
			// missed it; delete it below to leave no orphan behind.
			orphanChildren = append(orphanChildren, childID)
			deleted[childID] = struct{}{}
			s.deleted[childID] = struct{}{}
		}
		if task.cancel != nil {
			taskCancels = append(taskCancels, task.cancel)
		}
		delete(s.tasks, taskID)
	}
	s.mu.Unlock()

	for threadID, turn := range turns {
		s.endTurn(threadID, turn)
	}
	// Unblock any ask_question tool waiting on a deleted thread. Its defer now
	// publishes into the throwaway hub returned by hubFor, not a live one.
	for _, threadID := range ids {
		s.cancelPendingQuestion(threadID)
	}
	for _, cancel := range taskCancels {
		cancel()
	}
	for _, childID := range orphanChildren {
		_, _ = s.store.DeleteThreadTree(childID)
	}
	for _, h := range hubs {
		h.close()
	}
	for _, thread := range threads {
		s.removeThreadAttachments(thread.ID)
		s.removeThreadWorktree(thread)
	}
	w.WriteHeader(http.StatusNoContent)
}

// removeThreadWorktree deletes a worktree created by POST /api/threads, but only
// for paths under the server's own worktree root. User directories are never
// touched.
func (s *Server) removeThreadWorktree(thread store.Thread) {
	if thread.WorktreeBranch == nil {
		return
	}
	cwd := filepath.Clean(thread.CWD)
	root := filepath.Clean(s.worktrees)
	if cwd == root || !strings.HasPrefix(cwd, root+string(os.PathSeparator)) {
		return
	}
	removeWorktree(cwd)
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

// removeWorktree removes a worktree created by handleCreateThread. Running git
// from inside the worktree resolves the shared repository metadata; on any
// failure (already removed, not a repo) fall back to the filesystem so the
// directory is still gone.
func removeWorktree(dest string) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
	defer cancel()
	if _, err := runGit(ctx, dest, "worktree", "remove", "--force", dest); err != nil {
		_ = os.RemoveAll(dest)
	}
}

func knownProvider(name string) bool {
	return name == store.ProviderOpenCode || name == store.ProviderACP
}

func defaultModel(providerName string) string {
	if providerName == store.ProviderACP {
		return store.DefaultACPModel
	}
	return store.DefaultOpenCodeModel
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
	if thread.OpenCodeSessionID != nil {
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

	decoder := json.NewDecoder(body)
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("invalid JSON body: null is not allowed")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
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
