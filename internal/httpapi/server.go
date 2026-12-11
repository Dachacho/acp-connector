// Package httpapi serves the REST/SSE API, the embedded web UI, and the
// delegation MCP endpoint described by SPEC.md §5.
package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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
	Logger     *log.Logger
}

// Server implements http.Handler and mcp.Delegator.
type Server struct {
	store     *store.Store
	providers map[string]provider.Provider
	token     string
	mcpBase   string
	worktrees string
	logger    *log.Logger
	mux       *http.ServeMux

	projectRoots []string
	pickFolder   FolderPicker
	openTarget   TargetOpener

	mu          sync.Mutex
	hubs        map[string]*hub
	turns       map[string]*turnState
	tasks       map[string]*delegateTask
	questions   map[string]*pendingQuestionState
	threadUsage map[string]*provider.UsageInfo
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

	s := &Server{
		store:       cfg.Store,
		providers:   cfg.Providers,
		token:       strings.TrimSpace(cfg.Token),
		mcpBase:     strings.TrimRight(strings.TrimSpace(cfg.MCPBaseURL), "/"),
		worktrees:   worktreeRoot,
		logger:      logger,
		mux:         http.NewServeMux(),
		hubs:        make(map[string]*hub),
		turns:       make(map[string]*turnState),
		tasks:       make(map[string]*delegateTask),
		questions:   make(map[string]*pendingQuestionState),
		threadUsage: make(map[string]*provider.UsageInfo),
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
	s.routes()
	return s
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
	s.mux.HandleFunc("POST /api/threads/{id}/cancel", s.handleCancelTurn)
	s.mux.HandleFunc("GET /api/threads/{id}/events", s.handleEvents)
	s.mux.HandleFunc("GET /api/threads/{id}/diff", s.handleDiff)
	s.mux.HandleFunc("POST /api/threads/{id}/questions/{qid}", s.handleAnswerQuestion)
	s.mux.HandleFunc("GET /api/commands", s.handleCommands)
	s.mux.HandleFunc("GET /api/usage", s.handleUsage)
	s.mux.HandleFunc("PUT /api/usage/limits", s.handleUsageLimits)
	s.mux.Handle("POST /mcp", mcp.NewServer(s))
}

// ServeHTTP applies the optional bearer token to /api/*. Static assets and the
// local delegation MCP endpoint stay open so ACP agents can reach /mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.token != "" && strings.HasPrefix(r.URL.Path, "/api/") && !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="acp-connector"`)
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	s.mux.ServeHTTP(w, r)
}

// Close cancels active turns and disconnects SSE clients so shutdown is prompt.
func (s *Server) Close() {
	s.mu.Lock()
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
	s.mu.Unlock()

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
	switch r.URL.Path {
	case "/", "/index.html":
		name = "index.html"
		contentType = "text/html; charset=utf-8"
	case "/app.js":
		name = "app.js"
		contentType = "text/javascript; charset=utf-8"
	case "/style.css":
		name = "style.css"
		contentType = "text/css; charset=utf-8"
	case "/favicon.ico":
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
			ctx, cancel := context.WithTimeout(r.Context(), defaultModelsTimeout)
			defer cancel()

			found, err := p.Models(ctx, cwd)
			fellBack := false
			if err != nil || len(found) == 0 {
				if err != nil {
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

func (s *Server) handleListThreads(w http.ResponseWriter, _ *http.Request) {
	threads, err := s.store.ListThreads()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"threads": threads})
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

	worktreeBranch := ""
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
		cwd = dest
		worktreeBranch = branch
	}

	thread, err := s.store.CreateThread(store.CreateThreadParams{
		Title:          firstNonEmpty(req.Title, placeholderTitle),
		CWD:            cwd,
		WorktreeBranch: worktreeBranch,
		ParentThreadID: parent,
		ActiveProvider: providerName,
		ActiveModel:    model,
	})
	if err != nil {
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
	// Read the in-flight snapshot BEFORE the transcript. A turn that completes
	// between the two reads may then appear both in the snapshot and as its
	// persisted answer, but it can never be missing from both.
	active := s.activeTurn(id)
	messages, err := s.store.ListMessages(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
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

	params := store.UpdateThreadParams{
		Title:          req.Title,
		ActiveProvider: firstStringPtr(req.ActiveProvider, req.ActiveProviderCamel),
		ActiveModel:    firstStringPtr(req.ActiveModel, req.ActiveModelCamel),
		WorktreeBranch: firstStringPtr(req.WorktreeBranch, req.WorktreeBranchCamel),
		Status:         req.Status,
		Resolved:       req.Resolved,
	}
	thread, err := s.store.UpdateThread(id, params)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"thread": thread})
}

func (s *Server) handleDeleteThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	if err := s.store.DeleteThread(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.mu.Lock()
	if h := s.hubs[id]; h != nil {
		delete(s.hubs, id)
		h.close()
	}
	delete(s.threadUsage, id)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// --- shared helpers -----------------------------------------------------

func (s *Server) hubFor(threadID string) *hub {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hubs[threadID]
	if h == nil {
		h = newHub()
		s.hubs[threadID] = h
	}
	return h
}

func (s *Server) mcpURL(threadID string) string {
	if s.mcpBase == "" {
		return ""
	}
	return s.mcpBase + "/mcp?thread_id=" + threadID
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

func decodeJSON(w http.ResponseWriter, r *http.Request, out any) error {
	body := http.MaxBytesReader(w, r.Body, maxRequestBody)
	defer body.Close()
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(out); err != nil {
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
