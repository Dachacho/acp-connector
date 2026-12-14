package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultACPIdleTimeout = 10 * time.Minute
	defaultACPAppDataDir  = ".acp-appdata"
	// acpMaxLineBytes is a safety cap, not a protocol limit: tool outputs can
	// be several megabytes and must not stop the reader (or orphan the child).
	acpMaxLineBytes = 16 * 1024 * 1024
	// acpCancelWaitTimeout bounds how long a cancelled prompt may wait for the
	// agent's terminal response before the turn is released anyway.
	acpCancelWaitTimeout = 10 * time.Second
	// acpReadDrainWait bounds how long process exit waits for the stdout reader
	// to drain the final record before state is cleared anyway.
	acpReadDrainWait = 5 * time.Second
	// acpUsageCacheTTL is how long a live `agy usage --json` answer is reused.
	// The CLI reads the signed-in account's quota; polling it per request would
	// spawn a process every few seconds.
	acpUsageCacheTTL = 30 * time.Second
	// acpUsageProbeTimeout bounds the out-of-band CLI probe.
	acpUsageProbeTimeout = 10 * time.Second
)

// ACPConfig configures the Antigravity ACP stdio adapter.
type ACPConfig struct {
	// Name identifies this provider instance. Defaults to "acp".
	Name string
	// Binary is the antigravity/agy executable. When empty, DetectACPBinary
	// resolves it at spawn time.
	Binary string
	// Args are the base arguments; defaults to ["acp"].
	Args []string
	// AppDataDir is passed to --app-data-dir and MUST be relative
	// (absolute paths break session/new with JSON-RPC -32603).
	AppDataDir string
	// IdleTimeout kills the child process after this long with no active
	// turns. Defaults to 10m.
	IdleTimeout time.Duration
	// TurnIdleTimeout aborts one turn after this long with no session updates.
	// Defaults to 4m; tests inject short values.
	TurnIdleTimeout time.Duration
	// OnReap is invoked after an idle child process has been killed so the
	// caller can mark cached session IDs stale.
	OnReap func()
	// WorkDir is the child process working directory (--app-data-dir is
	// resolved relative to it). Defaults to a stable per-user state directory
	// so a launchd/daemon start does not pollute the CWD.
	WorkDir string
	// CommandFactory overrides process creation, primarily for tests.
	CommandFactory func() (*ACPTransport, error)
	// UsageProbe overrides the out-of-band `agy usage --json` quota probe,
	// primarily for tests. It must not spawn an ACP session.
	UsageProbe func(context.Context) ([]QuotaWindow, error)
}

// ACPTransport abstracts the child process pipes so tests can use io.Pipe.
type ACPTransport struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Kill   func() error
	Wait   func() error
}

// ACPError is a JSON-RPC error returned by the ACP agent.
type ACPError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *ACPError) Error() string {
	if e == nil {
		return "acp: unknown error"
	}
	if e.Code == 0 {
		return "acp: " + e.Message
	}
	return fmt.Sprintf("acp: %s (code %d)", e.Message, e.Code)
}

// ACPProvider speaks ACP over newline-delimited JSON-RPC 2.0 to a lazily
// spawned `antigravity acp` child process. One reader goroutine demuxes
// responses, server-to-client permission requests, and session updates.
type ACPProvider struct {
	cfg ACPConfig

	mu           sync.Mutex
	transport    *ACPTransport
	writeMu      sync.Mutex
	nextID       int64
	pending      map[string]chan acpResponse
	sessions     map[string]string
	modelCache   []ModelInfo
	tier         *TierInfo
	quotaWindows []QuotaWindow
	// usageMu serializes the out-of-band quota probe and guards its cache.
	usageMu        sync.Mutex
	usageWindows   []QuotaWindow
	usageCheckedAt time.Time
	usageProbed    bool
	commands       []CommandInfo
	caps           Capabilities
	broker         *sessionBroker[acpEnvelope]
	activeTurns    int
	idleTimer      *time.Timer
	initialized    bool
	closed         bool
	procDone       chan struct{}
	// transportGen identifies the current child process so a late read-loop
	// exit cannot clear or reap a newer one.
	transportGen uint64

	startMu  sync.Mutex
	modelsMu sync.Mutex
	wg       sync.WaitGroup
	closedCh chan struct{}
	closeOne sync.Once
}

type acpResponse struct {
	Result json.RawMessage
	Err    *ACPError
}

type acpEnvelope struct {
	update json.RawMessage
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *ACPError       `json:"error"`
}

func defaultACPCapabilities() Capabilities {
	return Capabilities{
		SupportsMCP:        true,
		PersistentSessions: false,
		SupportsImages:     true,
	}
}

// NewACP returns an ACP adapter. Call Send or Models to lazy-spawn the child.
func NewACP(cfg ACPConfig) *ACPProvider {
	if cfg.Name == "" {
		cfg.Name = "acp"
	}
	if cfg.Args == nil {
		cfg.Args = []string{"acp"}
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultACPIdleTimeout
	}
	if cfg.TurnIdleTimeout <= 0 {
		cfg.TurnIdleTimeout = defaultTurnIdleTimeout
	}
	if cfg.AppDataDir == "" {
		cfg.AppDataDir = defaultACPAppDataDir
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = defaultACPWorkDir()
	}
	if cfg.CommandFactory == nil {
		cfg.CommandFactory = defaultACPCommandFactory(cfg)
	}
	if cfg.UsageProbe == nil {
		cfg.UsageProbe = defaultACPUsageProbe(cfg)
	}
	return &ACPProvider{
		cfg:      cfg,
		pending:  make(map[string]chan acpResponse),
		sessions: make(map[string]string),
		caps:     defaultACPCapabilities(),
		broker:   newSessionBroker[acpEnvelope](),
		closedCh: make(chan struct{}),
	}
}

// Name implements Provider.
func (o *ACPProvider) Name() string { return o.cfg.Name }

// Capabilities implements CapableProvider.
func (o *ACPProvider) Capabilities() Capabilities {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.caps
}

// DetectACPBinary prefers `agy` on PATH, then the newest vendored T3
// antigravity binary. It returns "" when nothing usable is found.
func DetectACPBinary() string {
	if path, err := exec.LookPath("agy"); err == nil && path != "" {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	pattern := filepath.Join(home, ".t3", "tools", "antigravity-acp", "darwin-arm64", "versions", "*", "antigravity")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return ""
	}
	var best string
	var bestMod time.Time
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			continue
		}
		if best == "" || info.ModTime().After(bestMod) {
			best = match
			bestMod = info.ModTime()
		}
	}
	return best
}

// Models initializes the agent, opens a session in cwd, and returns the
// session's available models. The result is cached for the lifetime of the ACP
// process so repeated /api/models calls never leak a session/new each time.
func (o *ACPProvider) Models(ctx context.Context, cwd string) ([]ModelInfo, error) {
	if cached, ok := o.cachedModels(); ok {
		return cached, nil
	}

	// Serialize probes so a burst of /api/models calls (the UI retries while
	// booting) opens exactly one probe session, not one per request.
	o.modelsMu.Lock()
	defer o.modelsMu.Unlock()
	if cached, ok := o.cachedModels(); ok {
		return cached, nil
	}

	if err := o.beginTurn(); err != nil {
		return nil, err
	}
	defer o.endTurn()

	if err := o.ensureStarted(ctx); err != nil {
		return nil, err
	}
	_, _, available, err := o.createSession(ctx, cwd, "")
	if err != nil {
		return nil, err
	}

	models := make([]ModelInfo, 0, len(available))
	for _, m := range available {
		id := strings.TrimSpace(m.ModelID)
		if id == "" {
			continue
		}
		label := strings.TrimSpace(m.Name)
		if label == "" {
			label = id
		}
		models = append(models, ModelInfo{Provider: "acp", ID: id, Label: label})
	}

	o.mu.Lock()
	if len(models) > 0 {
		o.modelCache = models
	}
	o.mu.Unlock()

	return append([]ModelInfo(nil), models...), nil
}

// cachedModels returns a copy of the process-lifetime model list when known.
func (o *ACPProvider) cachedModels() ([]ModelInfo, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.modelCache == nil {
		return nil, false
	}
	return append([]ModelInfo(nil), o.modelCache...), true
}

// Send runs one prompt turn, streaming session/update notifications.
func (o *ACPProvider) Send(ctx context.Context, p SendParams, emit func(StreamEvent)) (sessionID string, finalText string, summaries []string, err error) {
	if err := o.beginTurn(); err != nil {
		return p.SessionID, "", nil, err
	}
	defer o.endTurn()

	if err := o.ensureStarted(ctx); err != nil {
		return p.SessionID, "", nil, err
	}

	caps := o.Capabilities()
	if len(p.Attachments) > 0 && !caps.SupportsImages {
		return p.SessionID, "", nil, errors.New("acp: provider does not support image attachments")
	}

	mcpURL := ""
	if caps.SupportsMCP {
		mcpURL = p.MCPURL
	}

	sessionID = p.SessionID
	o.mu.Lock()
	currentModel, known := o.sessions[sessionID]
	o.mu.Unlock()

	promptText := p.Prompt
	needCreate := false
	loaded := false
	switch {
	case sessionID == "":
		needCreate = true
	case !known:
		if caps.SupportsSessionLoad {
			params := map[string]any{
				"sessionId":  sessionID,
				"cwd":        p.CWD,
				"mcpServers": acpMCPServers(mcpURL),
			}
			if err := o.call(ctx, "session/load", params, nil); err == nil {
				o.mu.Lock()
				o.sessions[sessionID] = ""
				o.mu.Unlock()
				currentModel = ""
				loaded = true
			}
		}
		if !loaded {
			if p.RecoverContext != nil {
				recovered, err := p.RecoverContext()
				if err != nil {
					return sessionID, "", nil, fmt.Errorf("acp: recover context: %w", err)
				}
				if recovered != "" {
					if promptText != "" {
						promptText = recovered + "\n\n" + promptText
					} else {
						promptText = recovered
					}
				}
			}
			needCreate = true
		}
	}

	if needCreate {
		sid, createdModel, _, err := o.createSession(ctx, p.CWD, mcpURL)
		if err != nil {
			return sessionID, "", nil, err
		}
		sessionID = sid
		currentModel = createdModel
		o.mu.Lock()
		o.sessions[sid] = createdModel
		o.mu.Unlock()
	}

	if p.Model != "" && p.Model != currentModel {
		var out json.RawMessage
		params := map[string]any{"sessionId": sessionID, "modelId": p.Model}
		if err := o.call(ctx, "session/set_model", params, &out); err != nil {
			return sessionID, "", nil, fmt.Errorf("acp: set model: %w", err)
		}
		o.mu.Lock()
		o.sessions[sessionID] = p.Model
		o.mu.Unlock()
	}

	updates, unsubscribe := o.subscribe(sessionID)
	defer unsubscribe()

	// Prompt content blocks: a text block plus one image block per attachment.
	// ACP `promptCapabilities.image: true` is verified in docs/PROTOCOL.md §2.3.
	promptBlocks := make([]map[string]any, 0, 1+len(p.Attachments))
	promptBlocks = append(promptBlocks, map[string]any{"type": "text", "text": promptText})
	for _, att := range p.Attachments {
		data, err := attachmentBase64(att)
		if err != nil {
			return sessionID, "", nil, err
		}
		promptBlocks = append(promptBlocks, map[string]any{
			"type":     "image",
			"data":     data,
			"mimeType": att.MimeType,
		})
	}
	params := map[string]any{
		"sessionId": sessionID,
		"prompt":    promptBlocks,
	}
	o.mu.Lock()
	procDone := o.procDone
	o.mu.Unlock()
	promptKey, responses, err := o.sendRequest("session/prompt", params)
	if err != nil {
		return sessionID, "", nil, err
	}
	defer o.removePending(promptKey)

	turn := newACPTurn(p.ThreadID, p.Model, emit)
	ctxDone := ctx.Done()
	cancelled := false
	// Close out every running native subagent on every exit path, including
	// cancel and provider errors, so no card is left stuck on running.
	defer func() {
		finalStatus := "done"
		if err != nil {
			if cancelled || errors.Is(err, context.Canceled) {
				finalStatus = "cancelled"
			} else {
				finalStatus = "error"
			}
		}
		turn.finalizeSubagents(finalStatus)
	}()

	idle := time.NewTimer(o.cfg.TurnIdleTimeout)
	defer idle.Stop()
	var cancelWait <-chan time.Time
	var cancelTimer *time.Timer
	defer func() {
		if cancelTimer != nil {
			cancelTimer.Stop()
		}
	}()

	applyPromptResponse := func(resp acpResponse) error {
		idle.Reset(o.cfg.TurnIdleTimeout)
		// The reader writes updates before the prompt response. If both
		// are already buffered, drain the updates so the final chunks
		// are not lost to select ordering.
		drainUpdates(updates, turn)
		if resp.Err != nil {
			return resp.Err
		}
		var result struct {
			Usage *struct {
				InputTokens       int64 `json:"inputTokens"`
				OutputTokens      int64 `json:"outputTokens"`
				CachedReadTokens  int64 `json:"cachedReadTokens"`
				CachedWriteTokens int64 `json:"cachedWriteTokens"`
				ThoughtTokens     int64 `json:"thoughtTokens"`
				TotalTokens       int64 `json:"totalTokens"`
			} `json:"usage"`
		}
		if len(resp.Result) > 0 {
			_ = json.Unmarshal(resp.Result, &result)
		}
		if result.Usage != nil {
			total := result.Usage.TotalTokens
			if total == 0 {
				total = result.Usage.InputTokens + result.Usage.OutputTokens + result.Usage.ThoughtTokens
			}
			emit(StreamEvent{
				Type:     EventUsage,
				ThreadID: p.ThreadID,
				Usage: &UsageInfo{
					Provider:          "acp",
					Model:             p.Model,
					InputTokens:       result.Usage.InputTokens,
					OutputTokens:      result.Usage.OutputTokens,
					CachedReadTokens:  result.Usage.CachedReadTokens,
					CachedWriteTokens: result.Usage.CachedWriteTokens,
					ThoughtTokens:     result.Usage.ThoughtTokens,
					TotalTokens:       total,
					ContextUsed:       turn.contextUsed,
					ContextSize:       turn.contextSize,
					Final:             true,
				},
			})
		}
		if cancelled {
			return ctx.Err()
		}
		return nil
	}

	for {
		select {
		case <-ctxDone:
			_ = o.sendNotification("session/cancel", map[string]any{"sessionId": sessionID})
			cancelled = true
			ctxDone = nil
			// An unresponsive agent must not lock the thread forever: give the
			// prompt response a bounded window, then release the turn.
			cancelTimer = time.NewTimer(acpCancelWaitTimeout)
			cancelWait = cancelTimer.C
		case <-cancelWait:
			return sessionID, turn.text(), turn.summaries, ctx.Err()
		case <-idle.C:
			_ = o.sendNotification("session/cancel", map[string]any{"sessionId": sessionID})
			return sessionID, turn.text(), turn.summaries,
				fmt.Errorf("acp: turn idle for %s with no updates", o.cfg.TurnIdleTimeout)
		case env := <-updates:
			idle.Reset(o.cfg.TurnIdleTimeout)
			turn.apply(env.update)
		case resp := <-responses:
			err := applyPromptResponse(resp)
			return sessionID, turn.text(), turn.summaries, err
		case <-procDone:
			// A response written just before the process exited is already in
			// the channel; prefer it over reporting a spurious exit.
			select {
			case resp := <-responses:
				err := applyPromptResponse(resp)
				return sessionID, turn.text(), turn.summaries, err
			default:
				return sessionID, turn.text(), turn.summaries, errors.New("acp: process exited during turn")
			}
		case <-o.closedCh:
			return sessionID, turn.text(), turn.summaries, errProviderClosed
		}
	}
}

// Cancel sends the session/cancel notification (no response is expected).
func (o *ACPProvider) Cancel(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	err := o.sendNotification("session/cancel", map[string]any{"sessionId": sessionID})
	if errors.Is(err, errNoProcess) {
		return nil // nothing spawned, nothing to cancel
	}
	return err
}

// Close stops the idle reaper, kills the child process, and waits for the
// reader goroutine to exit.
func (o *ACPProvider) Close() error {
	o.closeOne.Do(func() {
		o.mu.Lock()
		o.closed = true
		if o.idleTimer != nil {
			o.idleTimer.Stop()
			o.idleTimer = nil
		}
		transport := o.transport
		o.transport = nil
		o.initialized = false
		o.procDone = nil
		o.caps = defaultACPCapabilities()
		o.transportGen++
		o.mu.Unlock()

		close(o.closedCh)
		killTransport(transport)
		o.wg.Wait()
	})
	return nil
}

func acpMCPServers(mcpURL string) []any {
	servers := []any{}
	if mcpURL != "" {
		servers = append(servers, map[string]any{
			"type":    "http",
			"name":    "acp-connector",
			"url":     mcpURL,
			"headers": []any{},
		})
	}
	return servers
}

func (o *ACPProvider) createSession(ctx context.Context, cwd, mcpURL string) (string, string, []struct {
	ModelID string `json:"modelId"`
	Name    string `json:"name"`
}, error) {
	servers := acpMCPServers(mcpURL)
	var result struct {
		SessionID string `json:"sessionId"`
		Models    struct {
			AvailableModels []struct {
				ModelID string `json:"modelId"`
				Name    string `json:"name"`
			} `json:"availableModels"`
			CurrentModelID string `json:"currentModelId"`
		} `json:"models"`
		Meta *struct {
			Antigravity *struct {
				Tier  *TierInfo       `json:"tier"`
				Quota json.RawMessage `json:"quota"`
			} `json:"antigravity"`
		} `json:"_meta"`
	}
	params := map[string]any{"cwd": cwd, "mcpServers": servers}
	if err := o.call(ctx, "session/new", params, &result); err != nil {
		return "", "", nil, err
	}
	if result.SessionID == "" {
		return "", "", nil, errors.New("acp: session/new returned no sessionId")
	}
	if result.Meta != nil && result.Meta.Antigravity != nil {
		anti := result.Meta.Antigravity
		o.mu.Lock()
		if anti.Tier != nil {
			tierCopy := *anti.Tier
			o.tier = &tierCopy
		}
		if windows := parseACPQuotaWindows(anti.Quota); len(windows) > 0 {
			o.quotaWindows = windows
		}
		o.mu.Unlock()
	}
	return result.SessionID, result.Models.CurrentModelID, result.Models.AvailableModels, nil
}

// Commands returns the latest slash commands advertised by Antigravity ACP.
func (o *ACPProvider) Commands() []CommandInfo {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.commands) == 0 {
		return nil
	}
	out := make([]CommandInfo, len(o.commands))
	copy(out, o.commands)
	return out
}

func initializeParams() map[string]any {
	return map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  true,
				"writeTextFile": true,
			},
			"terminal": true,
		},
		"clientInfo": map[string]any{"name": "acp-connector", "version": "0.1.0"},
	}
}
