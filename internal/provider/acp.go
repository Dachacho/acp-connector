package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultACPIdleTimeout = 10 * time.Minute
	// defaultACPTurnSilentCap bounds how long a turn may stay silent with an
	// active tool call before it is treated as wedged and released.
	defaultACPTurnSilentCap = 30 * time.Minute
	defaultACPAppDataDir    = ".acp-appdata"
	// acpMaxLineBytes is a safety cap, not a protocol limit: tool outputs can
	// be several megabytes and must not stop the reader (or orphan the child).
	acpMaxLineBytes = 16 * 1024 * 1024
	// acpCancelWaitTimeout bounds how long a cancelled prompt may wait for the
	// agent's terminal response before the turn is released anyway.
	acpCancelWaitTimeout = 10 * time.Second
	// defaultACPWriteTimeout bounds one stdin write. An agent that stops
	// reading its stdin for this long is wedged; its process is killed so
	// every caller blocked on it is released.
	defaultACPWriteTimeout = 10 * time.Second
	// defaultACPDrainWait bounds how long a new turn waits for the previous
	// turn on the same session to really finish after a cancel or idle
	// timeout released it. Past it the agent is treated as wedged.
	defaultACPDrainWait = 60 * time.Second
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
	// InstallHint is shown to the user when no agent binary can be found.
	InstallHint string
	// Binary is the agent executable. When empty, DetectBinary (default
	// DetectACPBinary) resolves it at spawn time.
	Binary string
	// DetectBinary resolves the executable when Binary is empty. Defaults to
	// DetectACPBinary (antigravity/agy).
	DetectBinary func() string
	// Args are the base arguments; defaults to ["acp"].
	Args []string
	// AppDataDir is passed to --app-data-dir and MUST be relative
	// (absolute paths break session/new with JSON-RPC -32603).
	AppDataDir string
	// NoAppDataDir omits --app-data-dir for agents that do not accept it
	// (for example claude-agent-acp).
	NoAppDataDir bool
	// SessionMode, when set, is applied to every created or loaded session
	// through the "mode" config option (claude-agent-acp: "bypassPermissions"
	// for the same full access Antigravity runs with).
	SessionMode string
	// AuthHint is appended to an "Authentication required" prompt error so
	// the UI tells the user how to sign in.
	AuthHint string
	// PersistentSessions declares that the agent keeps sessions on disk, so
	// a saved session id survives a process exit and is resumed with
	// session/load (claude-agent-acp). The daemon then keeps those ids across
	// restarts instead of clearing them. Antigravity sessions die with the
	// process, so it leaves this false.
	PersistentSessions bool
	// SessionIdleTimeout closes one session (ACP session/close) after this
	// long without a turn, when the agent supports it. The next turn reloads
	// it with session/load. claude-agent-acp runs one ~150 MB Claude Code
	// process per open session, so idle ones must not pile up. 0 disables.
	SessionIdleTimeout time.Duration
	// IdleTimeout kills the child process after this long with no active
	// turns. Defaults to 10m.
	IdleTimeout time.Duration
	// TurnIdleTimeout aborts one turn after this long with no session updates.
	// Defaults to 4m; tests inject short values. SendParams.Busy suspends it.
	TurnIdleTimeout time.Duration
	// TurnSilentCap bounds how long a turn with active tool calls may stay
	// silent before it is treated as wedged and released. Defaults to 30m.
	TurnSilentCap time.Duration
	// WriteTimeout bounds one stdin write (default 10s); DrainWait bounds the
	// wait for a released turn's prompt to finish (default 60s). Tests inject
	// short values.
	WriteTimeout time.Duration
	DrainWait    time.Duration
	// OnReap is invoked after a child process was reaped or died with the
	// session ids that process served, so the caller can mark exactly those
	// stale. Ids handed out by a newer process are never included, so a late
	// callback cannot wipe a session that is still alive.
	OnReap func(sessionIDs []string)
	// WorkDir is the child process working directory (--app-data-dir is
	// resolved relative to it). Defaults to a stable per-user state directory
	// so a launchd/daemon start does not pollute the CWD.
	WorkDir string
	// CommandFactory overrides process creation, primarily for tests.
	CommandFactory func() (*ACPTransport, error)
	// UsageProbe overrides the out-of-band `agy usage --json` quota probe,
	// primarily for tests. It must not spawn an ACP session.
	UsageProbe func(context.Context) ([]QuotaWindow, error)
	// QuotaProbe, when set, overrides UsageProbe with a full out-of-band quota
	// snapshot (plan plus windows).
	QuotaProbe func(context.Context) (*QuotaInfo, error)
	// NoUsageProbe disables out-of-band quota probing entirely. Quota then
	// comes only from what the adapter pushes over the wire
	// (`quota/status_update`, `_auth/status_update`).
	NoUsageProbe bool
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

	mu        sync.Mutex
	transport *ACPTransport
	writeMu   sync.Mutex
	nextID    int64
	pending   map[string]chan acpResponse
	sessions  map[string]string
	// sessionCost is the last cumulative session spend an agent reported
	// (claude-agent-acp usage_update.cost); turns emit only the delta.
	sessionCost map[string]float64
	// sessionBusy counts in-flight turns per session and sessionTimers holds
	// the pending idle close; both are guarded by mu.
	sessionBusy   map[string]int
	sessionTimers map[string]*time.Timer
	// draining holds sessions whose turn was released (cancel or idle
	// timeout) before the agent answered session/prompt. The channel closes
	// once that prompt is really over; the next turn on the session waits
	// for it so late updates never leak into it and prompts never overlap.
	draining map[string]chan struct{}
	// closeMu serializes an idle session/close with the next turn's lookup,
	// so a close can never land after that turn reloaded the session.
	closeMu        sync.Mutex
	modelCache     []ModelInfo
	tier           *TierInfo
	quotaWindows   []QuotaWindow
	quotaWindowsAt time.Time
	// usageMu guards the cached out-of-band quota snapshot.
	usageMu        sync.Mutex
	usageQuota     *QuotaInfo
	usageCheckedAt time.Time
	usageProbed    bool
	usageFlight    quotaFlight
	commands       []CommandInfo
	// modelConfigID is the config option id that selects the model when the
	// agent exposes models through configOptions instead of `models`.
	modelConfigID string
	// effortConfigID and efforts describe the agent's thought_level option
	// when models come from configOptions; models then carry
	// "<id>#effort=<level>" variants like Codex.
	effortConfigID string
	efforts        []string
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

// acpEnvelope is one brokered session/update. payload is the update the
// reader already decoded (shared read-only by every subscriber); update is the
// raw object, set only when the single-pass decode failed and the subscriber
// must fall back to decoding it itself.
type acpEnvelope struct {
	payload *acpUpdatePayload
	update  json.RawMessage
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

// baseCaps is the capability set before (or between) initialize handshakes.
func (o *ACPProvider) baseCaps() Capabilities {
	caps := defaultACPCapabilities()
	caps.PersistentSessions = o.cfg.PersistentSessions
	return caps
}

// NewACP returns an ACP adapter. Call Send or Models to lazy-spawn the child.
func NewACP(cfg ACPConfig) *ACPProvider {
	if cfg.Name == "" {
		cfg.Name = "acp"
	}
	if cfg.Args == nil {
		cfg.Args = []string{"acp"}
	}
	if cfg.DetectBinary == nil {
		cfg.DetectBinary = DetectACPBinary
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
	if cfg.UsageProbe == nil && cfg.QuotaProbe == nil && !cfg.NoUsageProbe {
		cfg.UsageProbe = defaultACPUsageProbe(cfg)
	}
	return &ACPProvider{
		cfg:           cfg,
		pending:       make(map[string]chan acpResponse),
		sessions:      make(map[string]string),
		sessionCost:   make(map[string]float64),
		sessionBusy:   make(map[string]int),
		draining:      make(map[string]chan struct{}),
		sessionTimers: make(map[string]*time.Timer),
		caps:          Capabilities{SupportsMCP: true, SupportsImages: true, PersistentSessions: cfg.PersistentSessions},
		broker:        newSessionBroker[acpEnvelope](),
		closedCh:      make(chan struct{}),
	}
}

// Name implements Provider.
func (o *ACPProvider) Name() string { return o.cfg.Name }

func (o *ACPProvider) turnSilentCap() time.Duration {
	if o.cfg.TurnSilentCap > 0 {
		return o.cfg.TurnSilentCap
	}
	return defaultACPTurnSilentCap
}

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
	probeID, _, available, err := o.createSession(ctx, cwd, "")
	if err != nil {
		return nil, err
	}
	if o.Capabilities().SupportsSessionClose {
		// The probe only lists models; do not keep its agent process alive.
		if err := o.call(ctx, "session/close", map[string]any{"sessionId": probeID}, nil); err != nil {
			log.Printf("%s: close model probe session: %v", o.cfg.Name, err)
		}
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
		models = append(models, ModelInfo{Provider: o.cfg.Name, ID: id, Label: label})
	}

	o.mu.Lock()
	if len(o.efforts) > 0 {
		for i := range models {
			models[i].ReasoningEfforts = append([]string(nil), o.efforts...)
		}
	}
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
	if err := o.awaitDrain(ctx, p.SessionID); err != nil {
		return p.SessionID, "", nil, err
	}
	// A wedged agent killed by awaitDrain is restarted here.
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
	if origSessionID := p.SessionID; origSessionID != "" {
		o.markSessionBusy(origSessionID)
		// Not the named result: a failed session/load replaces sessionID
		// with a new session, which is claimed and released separately.
		defer o.releaseSession(origSessionID)
		// Wait out an idle close that already claimed this session.
		o.closeMu.Lock()
		//lint:ignore SA2001 intentional barrier waiting for an in-flight idle close
		o.closeMu.Unlock()
	}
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
			// The load response carries the same models/configOptions as
			// session/new: a fresh process learns how to switch models here.
			var result acpSessionResult
			err := o.call(ctx, "session/load", params, &result)
			switch {
			case err == nil:
				currentModel, _ = o.applySessionResult(result)
				o.mu.Lock()
				o.sessions[sessionID] = currentModel
				o.mu.Unlock()
				loaded = true
			case ctx.Err() != nil:
				// A cancelled turn must not start a replacement session.
				return sessionID, "", nil, ctx.Err()
			case isACPAuthRequired(err):
				// session/new would fail the same way; say how to sign in.
				return sessionID, "", nil, o.authHint(err)
			}
			// Anything else (typically a session the agent no longer has)
			// falls back to a fresh session seeded with recovered context.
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
		o.markSessionBusy(sid)
		defer func() { o.releaseSession(sid) }()
	}
	if (needCreate || loaded) && o.cfg.SessionMode != "" {
		params := map[string]any{"sessionId": sessionID, "configId": "mode", "value": o.cfg.SessionMode}
		if err := o.call(ctx, "session/set_config_option", params, nil); err != nil {
			// The agent's own default mode still works; only log it.
			log.Printf("%s: set session mode %q: %v", o.cfg.Name, o.cfg.SessionMode, err)
		}
	}

	if p.Model != "" && p.Model != currentModel {
		var out json.RawMessage
		method := "session/set_model"
		params := map[string]any{"sessionId": sessionID, "modelId": p.Model}
		o.mu.Lock()
		configID := o.modelConfigID
		o.mu.Unlock()
		if configID != "" {
			// Agents that expose the model as a session config option (for
			// example claude-agent-acp) have no session/set_model handler.
			if err := o.applyConfigModel(ctx, sessionID, configID, currentModel, p.Model); err != nil {
				return sessionID, "", nil, err
			}
		} else if err := o.call(ctx, method, params, &out); err != nil {
			return sessionID, "", nil, fmt.Errorf("acp: set model: %w", err)
		}
		o.mu.Lock()
		o.sessions[sessionID] = p.Model
		o.mu.Unlock()
	}

	updates, unsubscribe := o.subscribe(sessionID)
	// handedOff moves the subscription and the pending prompt to a drain
	// goroutine when the turn is released before the agent answered.
	handedOff := false
	defer func() {
		if !handedOff {
			unsubscribe()
		}
	}()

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
	defer func() {
		if !handedOff {
			o.removePending(promptKey)
		}
	}()
	release := func() {
		handedOff = true
		o.startDrain(sessionID, promptKey, responses, updates, unsubscribe, procDone)
	}

	turn := newACPTurn(p.ThreadID, p.Model, emit)
	turn.provider = o.cfg.Name
	o.mu.Lock()
	turn.costSeen = o.sessionCost[sessionID]
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		if _, live := o.sessions[sessionID]; live {
			o.sessionCost[sessionID] = turn.costSeen
		}
		o.mu.Unlock()
	}()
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
	lastUpdateAt := time.Now()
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
			Usage *acpPromptUsage `json:"usage"`
		}
		if len(resp.Result) > 0 {
			_ = json.Unmarshal(resp.Result, &result)
		}
		if result.Usage == nil && turn.turnCost > 0 {
			// Agents that report spend only on usage_update (claude-agent-acp)
			// still close the turn with one billable usage record.
			result.Usage = &acpPromptUsage{}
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
					Provider:          o.cfg.Name,
					Model:             p.Model,
					InputTokens:       result.Usage.InputTokens,
					OutputTokens:      result.Usage.OutputTokens,
					CachedReadTokens:  result.Usage.CachedReadTokens,
					CachedWriteTokens: result.Usage.CachedWriteTokens,
					ThoughtTokens:     result.Usage.ThoughtTokens,
					TotalTokens:       total,
					ContextUsed:       turn.contextUsed,
					ContextSize:       turn.contextSize,
					CostUSD:           turn.turnCost,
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
			release()
			return sessionID, turn.text(), turn.summaries, ctx.Err()
		case <-idle.C:
			if p.Busy != nil && p.Busy() {
				// A long blocking MCP call (ask_question, bounded task wait)
				// is in flight: silence is expected for as long as it runs.
				lastUpdateAt = time.Now()
				idle.Reset(o.cfg.TurnIdleTimeout)
				continue
			}
			if turn.hasActiveTools() && time.Since(lastUpdateAt) < o.turnSilentCap() {
				// A running tool call is in flight, but a wedged one must not
				// hold the parent turn forever: cap the silent wait.
				idle.Reset(o.cfg.TurnIdleTimeout)
				continue
			}
			_ = o.sendNotification("session/cancel", map[string]any{"sessionId": sessionID})
			release()
			return sessionID, turn.text(), turn.summaries,
				fmt.Errorf("acp: turn idle for %s with no updates", o.cfg.TurnIdleTimeout)
		case env := <-updates:
			lastUpdateAt = time.Now()
			idle.Reset(o.cfg.TurnIdleTimeout)
			turn.applyEnvelope(env)
		case resp := <-responses:
			err := o.authHint(applyPromptResponse(resp))
			return sessionID, turn.text(), turn.summaries, err
		case <-procDone:
			// A response written just before the process exited is already in
			// the channel; prefer it over reporting a spurious exit.
			select {
			case resp := <-responses:
				err := o.authHint(applyPromptResponse(resp))
				return sessionID, turn.text(), turn.summaries, err
			default:
				return sessionID, turn.text(), turn.summaries, errors.New("acp: process exited during turn")
			}
		case <-o.closedCh:
			return sessionID, turn.text(), turn.summaries, errProviderClosed
		}
	}
}

// Cancel sends the session/cancel notification (no response is expected),
// giving up when ctx ends.
func (o *ACPProvider) Cancel(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	err := o.writeMessageCtx(ctx, map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params":  map[string]any{"sessionId": sessionID},
	})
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
		o.stopSessionTimersLocked()
		if o.idleTimer != nil {
			o.idleTimer.Stop()
			o.idleTimer = nil
		}
		transport := o.transport
		o.transport = nil
		o.initialized = false
		o.procDone = nil
		o.caps = o.baseCaps()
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
			"name":    "ramen",
			"url":     mcpURL,
			"headers": []any{},
		})
	}
	return servers
}

// acpModelEntry is one selectable model reported by the agent.
type acpModelEntry struct {
	ModelID string `json:"modelId"`
	Name    string `json:"name"`
}

// acpSessionResult is the shared shape of session/new and session/load
// responses (docs/PROTOCOL.md §2.4, §4.3).
type acpSessionResult struct {
	SessionID string `json:"sessionId"`
	Models    struct {
		AvailableModels []acpModelEntry `json:"availableModels"`
		CurrentModelID  string          `json:"currentModelId"`
	} `json:"models"`
	ConfigOptions []acpConfigOption `json:"configOptions"`
	Meta          *struct {
		Antigravity *struct {
			Tier  *TierInfo       `json:"tier"`
			Quota json.RawMessage `json:"quota"`
		} `json:"antigravity"`
	} `json:"_meta"`
}

func (o *ACPProvider) createSession(ctx context.Context, cwd, mcpURL string) (string, string, []acpModelEntry, error) {
	var result acpSessionResult
	params := map[string]any{"cwd": cwd, "mcpServers": acpMCPServers(mcpURL)}
	if err := o.call(ctx, "session/new", params, &result); err != nil {
		return "", "", nil, err
	}
	if result.SessionID == "" {
		return "", "", nil, errors.New("acp: session/new returned no sessionId")
	}
	current, available := o.applySessionResult(result)
	return result.SessionID, current, available, nil
}

// applySessionResult records what a session/new or session/load response says
// about models and account metadata, and returns the session's current model
// selection plus the selectable models. Agents that expose the model as a
// config option (claude-agent-acp) report the selection as "<model>" or
// "<model>#effort=<level>", the same form Send receives, so an unchanged
// selection sends no calls and a dropped effort is reset.
func (o *ACPProvider) applySessionResult(result acpSessionResult) (string, []acpModelEntry) {
	if result.Meta != nil && result.Meta.Antigravity != nil {
		anti := result.Meta.Antigravity
		o.mu.Lock()
		if anti.Tier != nil {
			tierCopy := *anti.Tier
			o.tier = &tierCopy
		}
		if windows := parseACPQuotaWindows(anti.Quota); len(windows) > 0 {
			o.quotaWindows = windows
			o.quotaWindowsAt = time.Now()
		}
		o.mu.Unlock()
	}
	available := result.Models.AvailableModels
	current := result.Models.CurrentModelID
	if len(available) > 0 {
		return current, available
	}
	opt, ok := modelConfigOption(result.ConfigOptions)
	if !ok {
		return current, nil
	}
	current = opt.CurrentValue
	for _, v := range opt.values() {
		available = append(available, acpModelEntry{ModelID: v.Value, Name: v.Name})
	}
	effortID, efforts := "", []string(nil)
	if eff, ok := configOptionByCategory(result.ConfigOptions, "thought_level"); ok {
		effortID = eff.ID
		for _, v := range eff.values() {
			if v.Value != "default" {
				efforts = append(efforts, v.Value)
			}
		}
		if level := strings.TrimSpace(eff.CurrentValue); current != "" && level != "" && level != "default" {
			current += "#effort=" + level
		}
	}
	o.mu.Lock()
	o.modelConfigID = opt.ID
	o.effortConfigID, o.efforts = effortID, efforts
	o.mu.Unlock()
	return current, available
}

// markSessionBusy records an in-flight turn on sessionID and cancels its
// pending idle close.
func (o *ACPProvider) markSessionBusy(sessionID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sessionBusy[sessionID]++
	if t := o.sessionTimers[sessionID]; t != nil {
		t.Stop()
		delete(o.sessionTimers, sessionID)
	}
}

// releaseSession ends one turn's claim and, once the session is idle, arms
// the idle close when the agent supports it.
func (o *ACPProvider) releaseSession(sessionID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sessionBusy[sessionID] > 1 {
		o.sessionBusy[sessionID]--
		return
	}
	delete(o.sessionBusy, sessionID)
	if o.closed || o.cfg.SessionIdleTimeout <= 0 || !o.caps.SupportsSessionClose {
		return
	}
	if _, live := o.sessions[sessionID]; !live {
		return
	}
	gen := o.transportGen
	o.sessionTimers[sessionID] = time.AfterFunc(o.cfg.SessionIdleTimeout, func() {
		o.closeIdleSession(sessionID, gen)
	})
}

// closeIdleSession ends an idle session so the agent frees its process. The
// session id stays valid in the store: the next turn reloads it.
func (o *ACPProvider) closeIdleSession(sessionID string, gen uint64) {
	o.closeMu.Lock()
	defer o.closeMu.Unlock()
	o.mu.Lock()
	_, live := o.sessions[sessionID]
	if o.closed || o.transportGen != gen || o.sessionBusy[sessionID] > 0 || !live {
		o.mu.Unlock()
		return
	}
	delete(o.sessionTimers, sessionID)
	delete(o.sessions, sessionID)
	delete(o.sessionCost, sessionID)
	o.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), acpCancelWaitTimeout)
	defer cancel()
	if err := o.call(ctx, "session/close", map[string]any{"sessionId": sessionID}, nil); err != nil && !errors.Is(err, errNoProcess) {
		log.Printf("%s: close idle session %s: %v", o.cfg.Name, sessionID, err)
	}
}

// stopSessionTimersLocked drops every pending idle close; callers hold mu and
// are discarding the process (and so every session) anyway.
func (o *ACPProvider) stopSessionTimersLocked() {
	for id, t := range o.sessionTimers {
		t.Stop()
		delete(o.sessionTimers, id)
	}
}

// acpPromptUsage is the optional token tally on a session/prompt result.
type acpPromptUsage struct {
	InputTokens       int64 `json:"inputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	CachedReadTokens  int64 `json:"cachedReadTokens"`
	CachedWriteTokens int64 `json:"cachedWriteTokens"`
	ThoughtTokens     int64 `json:"thoughtTokens"`
	TotalTokens       int64 `json:"totalTokens"`
}

// acpConfigOption is one session config option (docs/PROTOCOL.md §4.3).
// Select options may be flat {value,name} entries or groups whose own
// `options` hold the entries.
type acpConfigOption struct {
	ID           string           `json:"id"`
	Category     string           `json:"category"`
	Type         string           `json:"type"`
	CurrentValue string           `json:"currentValue"`
	Options      []acpConfigValue `json:"options"`
}

type acpConfigValue struct {
	Value   string           `json:"value"`
	Name    string           `json:"name"`
	Options []acpConfigValue `json:"options"`
}

func (c acpConfigOption) values() []acpConfigValue {
	var out []acpConfigValue
	for _, entry := range c.Options {
		if entry.Value != "" {
			out = append(out, entry)
			continue
		}
		for _, nested := range entry.Options {
			if nested.Value != "" {
				out = append(out, nested)
			}
		}
	}
	return out
}

// configOptionByCategory finds the first select option in category.
func configOptionByCategory(options []acpConfigOption, category string) (acpConfigOption, bool) {
	for _, opt := range options {
		if opt.Type == "select" && opt.Category == category {
			return opt, true
		}
	}
	return acpConfigOption{}, false
}

// applyConfigModel switches a config-option model selection ("<model>" or
// "<model>#effort=<level>") from current to want. The effort option survives
// a model change, so an effort-less pick resets it to "default".
func (o *ACPProvider) applyConfigModel(ctx context.Context, sessionID, modelID, current, want string) error {
	base, effort, _ := strings.Cut(want, "#effort=")
	prevBase, prevEffort, _ := strings.Cut(current, "#effort=")
	if base != prevBase {
		params := map[string]any{"sessionId": sessionID, "configId": modelID, "value": base}
		if err := o.call(ctx, "session/set_config_option", params, nil); err != nil {
			return fmt.Errorf("%s: set model: %w", o.cfg.Name, err)
		}
	}
	o.mu.Lock()
	effortID := o.effortConfigID
	o.mu.Unlock()
	if effortID == "" || effort == prevEffort {
		return nil
	}
	value := effort
	if value == "" {
		value = "default"
	}
	params := map[string]any{"sessionId": sessionID, "configId": effortID, "value": value}
	if err := o.call(ctx, "session/set_config_option", params, nil); err != nil {
		return fmt.Errorf("%s: set effort: %w", o.cfg.Name, err)
	}
	return nil
}

// isACPAuthRequired reports an agent error asking the user to sign in.
func isACPAuthRequired(err error) bool {
	var acpErr *ACPError
	return errors.As(err, &acpErr) && strings.Contains(strings.ToLower(acpErr.Message), "authentication required")
}

// authHint makes a signed-out agent's prompt error actionable.
func (o *ACPProvider) authHint(err error) error {
	var acpErr *ACPError
	if o.cfg.AuthHint == "" || !isACPAuthRequired(err) || !errors.As(err, &acpErr) {
		return err
	}
	return fmt.Errorf("%s: %s. %s", o.cfg.Name, acpErr.Message, o.cfg.AuthHint)
}

// modelConfigOption finds the select option that picks the session model.
func modelConfigOption(options []acpConfigOption) (acpConfigOption, bool) {
	for _, opt := range options {
		if opt.Type == "select" && (opt.Category == "model" || opt.ID == "model") {
			return opt, true
		}
	}
	return acpConfigOption{}, false
}

// Commands returns the latest slash commands advertised by the ACP agent.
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

// initializeParams advertises only what handleServerRequest serves: the
// client fs/* and terminal/* methods are not implemented (they get -32601), so
// they are declared false and the agent uses its own built-in tools.
func initializeParams() map[string]any {
	return map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  false,
				"writeTextFile": false,
			},
			"terminal": false,
		},
		"clientInfo": map[string]any{"name": "ramen", "version": "0.1.0"},
	}
}
