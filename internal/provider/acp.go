package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
	sessions     map[string]*acpSession
	modelCache   []ModelInfo
	tier         *TierInfo
	quotaWindows []QuotaWindow
	// usageMu serializes the out-of-band quota probe and guards its cache.
	usageMu        sync.Mutex
	usageWindows   []QuotaWindow
	usageCheckedAt time.Time
	usageProbed    bool
	commands       []CommandInfo
	subs           map[string]map[uint64]chan acpEnvelope
	nextSubID      uint64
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

type acpSession struct {
	id    string
	cwd   string
	model string
}

type acpResponse struct {
	Result json.RawMessage
	Err    *ACPError
}

type acpEnvelope struct {
	sessionID string
	update    json.RawMessage
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *ACPError       `json:"error"`
}

// NewACP returns an ACP adapter. Call Send or Models to lazy-spawn the child.
func NewACP(cfg ACPConfig) *ACPProvider {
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
		sessions: make(map[string]*acpSession),
		subs:     make(map[string]map[uint64]chan acpEnvelope),
		closedCh: make(chan struct{}),
	}
}

// Name implements Provider.
func (o *ACPProvider) Name() string { return "acp" }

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
	sid, current, available, err := o.createSession(ctx, cwd, "")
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
	// Keep the probe session: it is a live session the agent knows about, and
	// reusing it costs nothing. It is dropped with the process.
	o.sessions[sid] = &acpSession{id: sid, cwd: cwd, model: current}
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

	sessionID = p.SessionID
	o.mu.Lock()
	sess := o.sessions[sessionID]
	o.mu.Unlock()

	if sessionID == "" || sess == nil {
		sid, currentModel, _, err := o.createSession(ctx, p.CWD, p.MCPURL)
		if err != nil {
			return sessionID, "", nil, err
		}
		sessionID = sid
		sess = &acpSession{id: sid, cwd: p.CWD, model: currentModel}
		o.mu.Lock()
		o.sessions[sid] = sess
		o.mu.Unlock()
	}

	o.mu.Lock()
	currentModel := sess.model
	o.mu.Unlock()
	if p.Model != "" && p.Model != currentModel {
		var out json.RawMessage
		params := map[string]any{"sessionId": sessionID, "modelId": p.Model}
		if err := o.call(ctx, "session/set_model", params, &out); err != nil {
			return sessionID, "", nil, fmt.Errorf("acp: set model: %w", err)
		}
		o.mu.Lock()
		sess.model = p.Model
		o.mu.Unlock()
	}

	updates, unsubscribe := o.subscribe(sessionID)
	defer unsubscribe()

	// Prompt content blocks: a text block plus one image block per attachment.
	// ACP `promptCapabilities.image: true` is verified in docs/PROTOCOL.md §2.3.
	promptBlocks := make([]map[string]any, 0, 1+len(p.Attachments))
	promptBlocks = append(promptBlocks, map[string]any{"type": "text", "text": p.Prompt})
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
		resetTimer(idle, o.cfg.TurnIdleTimeout)
		// The reader writes updates before the prompt response. If both
		// are already buffered, drain the updates so the final chunks
		// are not lost to select ordering.
		drainUpdates(updates, turn)
		if resp.Err != nil {
			return resp.Err
		}
		var result struct {
			StopReason string `json:"stopReason"`
			Usage      *struct {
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
			resetTimer(idle, o.cfg.TurnIdleTimeout)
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
		o.transportGen++
		o.mu.Unlock()

		close(o.closedCh)
		killTransport(transport)
		o.wg.Wait()
	})
	return nil
}

var errNoProcess = errors.New("acp: process not started")

func (o *ACPProvider) beginTurn() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return errProviderClosed
	}
	o.activeTurns++
	if o.idleTimer != nil {
		o.idleTimer.Stop()
		o.idleTimer = nil
	}
	return nil
}

func (o *ACPProvider) endTurn() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.activeTurns > 0 {
		o.activeTurns--
	}
	if o.activeTurns == 0 && !o.closed && o.transport != nil && o.cfg.IdleTimeout > 0 {
		if o.idleTimer != nil {
			o.idleTimer.Stop()
		}
		o.idleTimer = time.AfterFunc(o.cfg.IdleTimeout, o.reap)
	}
}

func (o *ACPProvider) reap() {
	// Serialize with ensureStarted/spawnLocked: the killed child's
	// --app-data-dir must be fully released before a new process may reuse it.
	o.startMu.Lock()
	defer o.startMu.Unlock()

	o.mu.Lock()
	if o.closed || o.activeTurns > 0 || o.transport == nil {
		o.idleTimer = nil
		o.mu.Unlock()
		return
	}
	transport := o.transport
	o.transport = nil
	o.initialized = false
	o.sessions = make(map[string]*acpSession)
	o.modelCache = nil
	// Forget the current process handle so its readLoop's exit is not treated
	// as an unexpected death (OnReap already fired below).
	o.procDone = nil
	o.transportGen++
	o.idleTimer = nil
	o.mu.Unlock()

	killTransport(transport)
	if o.cfg.OnReap != nil {
		o.cfg.OnReap()
	}
}

func (o *ACPProvider) ensureStarted(ctx context.Context) error {
	o.startMu.Lock()
	defer o.startMu.Unlock()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return errProviderClosed
	}
	if o.transport != nil && o.initialized {
		o.mu.Unlock()
		return nil
	}
	if o.transport == nil {
		if err := o.spawnLocked(); err != nil {
			o.mu.Unlock()
			return err
		}
	}
	o.mu.Unlock()

	var result json.RawMessage
	if err := o.call(ctx, "initialize", initializeParams(), &result); err != nil {
		return fmt.Errorf("acp: initialize: %w", err)
	}

	o.mu.Lock()
	closed := o.closed
	if !closed {
		o.initialized = true
	}
	o.mu.Unlock()
	if closed {
		return errProviderClosed
	}
	return nil
}

// spawnLocked starts the child process, a dedicated process watcher, and the
// reader goroutine. The caller must hold o.mu.
func (o *ACPProvider) spawnLocked() error {
	if o.closed {
		return errProviderClosed
	}
	transport, err := o.cfg.CommandFactory()
	if err != nil {
		return fmt.Errorf("acp: start process: %w", err)
	}
	if transport == nil || transport.Stdin == nil || transport.Stdout == nil {
		if transport != nil {
			killTransport(transport)
		}
		return errors.New("acp: command factory returned an invalid transport")
	}
	done := make(chan struct{})
	o.transport = transport
	o.initialized = false
	o.procDone = done
	o.transportGen++
	gen := o.transportGen

	var exitOnce sync.Once
	exited := func() {
		exitOnce.Do(func() { o.transportExited(done, gen) })
	}

	// The watcher may not clear pending requests until the reader has drained
	// the final record: the process can exit immediately after writing the
	// prompt response, and clearing first would turn a successful turn into
	// "process exited".
	readDone := make(chan struct{})
	o.wg.Add(1)
	go o.readLoop(transport, func() {
		close(readDone)
		exited()
	})
	if transport.Wait != nil {
		// Wait() runs in its own goroutine for the whole process lifetime, so a
		// crashed child is always reaped (no <defunct>) even when the reader
		// stops first.
		o.wg.Add(1)
		go func() {
			defer o.wg.Done()
			_ = transport.Wait()
			select {
			case <-readDone:
			case <-time.After(acpReadDrainWait):
				// A descendant that inherited stdout can keep the pipe open.
				// Do not let that hang shutdown forever.
			}
			exited()
		}()
	}
	return nil
}

var errACPLineTooLong = errors.New("acp: stdout line exceeds limit")

func (o *ACPProvider) readLoop(transport *ACPTransport, exited func()) {
	defer o.wg.Done()

	reader := bufio.NewReaderSize(transport.Stdout, 64*1024)
	for {
		line, err := readACPLine(reader, acpMaxLineBytes)
		if len(line) > 0 {
			if trimmed := strings.TrimSpace(string(line)); trimmed != "" {
				var msg rpcMessage
				if jsonErr := json.Unmarshal([]byte(trimmed), &msg); jsonErr != nil {
					log.Printf("acp: drop invalid stdout line: %v", jsonErr)
				} else {
					o.handleMessage(msg)
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("acp: stdout reader stopped: %v", err)
			}
			break
		}
	}

	// Whatever ended the reader, the child must not outlive it. Without this a
	// too-long line, a closed pipe, or a protocol error leaves an orphaned
	// `antigravity acp` process (and possibly workers) behind.
	_ = transport.Stdout.Close()
	killTransport(transport)
	exited()
}

// readACPLine reads one newline-terminated record without a scanner token cap.
// It returns the bytes read (which may be a partial final line) and the
// underlying error. A record above limit stops the reader deliberately with
// errACPLineTooLong instead of growing memory or draining forever.
func readACPLine(reader *bufio.Reader, limit int) ([]byte, error) {
	line := make([]byte, 0, 256)
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(line)+len(chunk) > limit {
			return nil, errACPLineTooLong
		}
		line = append(line, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return line, err
	}
}

func (o *ACPProvider) transportExited(done chan struct{}, gen uint64) {
	o.mu.Lock()
	current := o.procDone == done && o.transportGen == gen
	var pending map[string]chan acpResponse
	if current {
		o.procDone = nil
		o.transport = nil
		o.initialized = false
		// The child process died: every session id handed out by it is dead too.
		// Dropping them makes the next turn cleanly call session/new, and the
		// model cache is invalidated with the process that produced it.
		o.sessions = make(map[string]*acpSession)
		o.modelCache = nil
		pending = o.pending
		o.pending = make(map[string]chan acpResponse)
	}
	o.mu.Unlock()

	if current {
		for _, ch := range pending {
			select {
			case ch <- acpResponse{Err: &ACPError{Code: -32000, Message: "acp: process exited"}}:
			default:
			}
		}
		if o.cfg.OnReap != nil {
			o.cfg.OnReap()
		}
	}
	close(done)
}

func (o *ACPProvider) handleMessage(msg rpcMessage) {
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	if msg.Method != "" {
		if hasID {
			// Never wait for a server request inside readLoop: writing the
			// reply takes writeMu (and may block on a busy child stdin), which
			// would deadlock the only goroutine reading the child's stdout.
			go o.handleServerRequest(msg)
			return
		}
		if msg.Method == "session/update" {
			o.handleSessionUpdate(msg.Params)
		}
		return
	}
	if hasID {
		o.handleResponse(msg)
	}
}

func (o *ACPProvider) handleResponse(msg rpcMessage) {
	key := pendingKey(msg.ID)
	o.mu.Lock()
	ch := o.pending[key]
	delete(o.pending, key)
	o.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- acpResponse{Result: msg.Result, Err: msg.Error}:
	default:
	}
}

func (o *ACPProvider) handleServerRequest(msg rpcMessage) {
	if msg.Method == "session/request_permission" {
		// Full-access mode: answer immediately or the tool hangs forever.
		// Prefer the agent's own allow option; the option id is not always
		// "allow" (and the first entry may be a deny).
		optionID := "allow"
		var params struct {
			Options []struct {
				OptionID string `json:"optionId"`
				Kind     string `json:"kind"`
			} `json:"options"`
		}
		if err := json.Unmarshal(msg.Params, &params); err == nil {
			for _, opt := range params.Options {
				if opt.Kind == "allow_once" || opt.Kind == "allow_always" {
					if strings.TrimSpace(opt.OptionID) != "" {
						optionID = opt.OptionID
					}
					break
				}
			}
		}
		if err := o.writeMessage(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result": map[string]any{
				"outcome": map[string]string{"outcome": "selected", "optionId": optionID},
			},
		}); err != nil {
			log.Printf("acp: reply to %s: %v", msg.Method, err)
		}
		return
	}
	if err := o.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"error":   map[string]any{"code": -32601, "message": "method not found: " + msg.Method},
	}); err != nil {
		log.Printf("acp: reply to %s: %v", msg.Method, err)
	}
}

func (o *ACPProvider) handleSessionUpdate(raw json.RawMessage) {
	var params struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return
	}
	if params.SessionID == "" || len(params.Update) == 0 {
		return
	}

	// Capture session-independent metadata such as available_commands_update
	// even when no turn is actively subscribed (it fires right after session/new).
	var meta struct {
		SessionUpdate     string `json:"sessionUpdate"`
		AvailableCommands []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"availableCommands"`
	}
	if err := json.Unmarshal(params.Update, &meta); err == nil && meta.SessionUpdate == "available_commands_update" {
		cmds := make([]CommandInfo, 0, len(meta.AvailableCommands))
		for _, c := range meta.AvailableCommands {
			name := strings.TrimSpace(strings.TrimPrefix(c.Name, "/"))
			if name == "" {
				continue
			}
			cmds = append(cmds, CommandInfo{
				Name:        name,
				Description: strings.TrimSpace(c.Description),
				Kind:        "acp",
				Source:      "acp",
			})
		}
		o.mu.Lock()
		o.commands = cmds
		o.mu.Unlock()
	}

	// Snapshot under the lock, deliver outside it so the reader goroutine never
	// couples one session's turn to another's subscriber bookkeeping.
	o.mu.Lock()
	subs := o.subs[params.SessionID]
	targets := make([]chan acpEnvelope, 0, len(subs))
	for _, ch := range subs {
		targets = append(targets, ch)
	}
	o.mu.Unlock()

	// Tool state updates are small and loss-prone: if a subscriber is full,
	// evict its oldest frame and retry so the latest status is never silently
	// dropped. Text deltas fall back to best-effort (the snapshot reconciles).
	keepLatest := meta.SessionUpdate == "tool_call" || meta.SessionUpdate == "tool_call_update"
	for _, ch := range targets {
		envelope := acpEnvelope{sessionID: params.SessionID, update: params.Update}
		select {
		case ch <- envelope:
		default:
			if keepLatest {
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- envelope:
				default:
				}
			}
		}
	}
}

func drainUpdates(updates <-chan acpEnvelope, turn *acpTurn) {
	for {
		select {
		case env := <-updates:
			turn.apply(env.update)
		default:
			return
		}
	}
}

func (o *ACPProvider) subscribe(sessionID string) (<-chan acpEnvelope, func()) {
	o.mu.Lock()
	o.nextSubID++
	id := o.nextSubID
	ch := make(chan acpEnvelope, 256)
	if o.subs[sessionID] == nil {
		o.subs[sessionID] = make(map[uint64]chan acpEnvelope)
	}
	o.subs[sessionID][id] = ch
	o.mu.Unlock()

	unsubscribe := func() {
		o.mu.Lock()
		if m := o.subs[sessionID]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(o.subs, sessionID)
			}
		}
		o.mu.Unlock()
	}
	return ch, unsubscribe
}

func (o *ACPProvider) sendRequest(method string, params any) (string, chan acpResponse, error) {
	o.mu.Lock()
	if o.transport == nil {
		o.mu.Unlock()
		return "", nil, errNoProcess
	}
	o.nextID++
	id := o.nextID
	key := "n:" + strconv.FormatInt(id, 10)
	ch := make(chan acpResponse, 1)
	o.pending[key] = ch
	o.mu.Unlock()

	err := o.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		o.removePending(key)
		return "", nil, err
	}
	return key, ch, nil
}

func (o *ACPProvider) removePending(key string) {
	o.mu.Lock()
	delete(o.pending, key)
	o.mu.Unlock()
}

func (o *ACPProvider) call(ctx context.Context, method string, params any, out any) error {
	o.mu.Lock()
	procDone := o.procDone
	o.mu.Unlock()
	key, responses, err := o.sendRequest(method, params)
	if err != nil {
		return err
	}
	defer o.removePending(key)

	apply := func(resp acpResponse) error {
		if resp.Err != nil {
			return resp.Err
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	}

	select {
	case resp := <-responses:
		return apply(resp)
	case <-procDone:
		// Prefer a response the reader delivered just before the child exited.
		select {
		case resp := <-responses:
			return apply(resp)
		default:
			return errors.New("acp: process exited")
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-o.closedCh:
		return errProviderClosed
	}
}

func (o *ACPProvider) sendNotification(method string, params any) error {
	return o.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (o *ACPProvider) writeMessage(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	o.mu.Lock()
	transport := o.transport
	o.mu.Unlock()
	if transport == nil || transport.Stdin == nil {
		return errNoProcess
	}

	o.writeMu.Lock()
	defer o.writeMu.Unlock()
	_, err = transport.Stdin.Write(data)
	return err
}

func (o *ACPProvider) createSession(ctx context.Context, cwd, mcpURL string) (string, string, []struct {
	ModelID string `json:"modelId"`
	Name    string `json:"name"`
}, error) {
	servers := []any{}
	if mcpURL != "" {
		servers = append(servers, map[string]any{
			"type":    "http",
			"name":    "acp-connector",
			"url":     mcpURL,
			"headers": []any{},
		})
	}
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

// Tier returns the subscription tier reported by Antigravity ACP, if observed.
func (o *ACPProvider) Tier() *TierInfo {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.tier == nil {
		return nil
	}
	cp := *o.tier
	return &cp
}

// Quota implements QuotaProvider without spawning an ACP child. Antigravity
// reports the subscription tier on session/new; live percentages come from
// `agy usage --json`, which reads the same signed-in account out of band.
// When the CLI cannot answer (signed out, too old, or no binary) the tier
// snapshot is still returned.
func (o *ACPProvider) Quota(ctx context.Context) (*QuotaInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o.mu.Lock()
	tier := o.tier
	windows := append([]QuotaWindow(nil), o.quotaWindows...)
	o.mu.Unlock()

	if len(windows) == 0 {
		windows = o.liveUsageWindows(ctx)
	}

	if tier == nil && len(windows) == 0 {
		return nil, nil
	}
	info := &QuotaInfo{
		Provider:  "acp",
		Source:    "tier",
		FetchedAt: time.Now().UnixMilli(),
	}
	if tier != nil {
		info.Plan = tier.Name
		info.UsageURL = tier.UpgradeURI
	}
	if len(windows) > 0 {
		info.Source = "live"
		info.Windows = windows
	}
	return info, nil
}

// liveUsageWindows returns the CLI-reported quota, cached for acpUsageCacheTTL.
// Failures are cached too: a signed-out account must not spawn a probe on
// every /api/usage poll.
func (o *ACPProvider) liveUsageWindows(ctx context.Context) []QuotaWindow {
	if err := ctx.Err(); err != nil {
		return nil
	}

	o.usageMu.Lock()
	defer o.usageMu.Unlock()

	if o.usageProbed && time.Since(o.usageCheckedAt) < acpUsageCacheTTL {
		return append([]QuotaWindow(nil), o.usageWindows...)
	}

	windows, _ := o.cfg.UsageProbe(ctx)
	// A caller-cancelled request says nothing about the account; retry later.
	if err := ctx.Err(); err != nil {
		return nil
	}
	o.usageWindows = append([]QuotaWindow(nil), windows...)
	o.usageCheckedAt = time.Now()
	o.usageProbed = true
	return windows
}

// defaultACPUsageProbe shells out to the vendor CLI instead of guessing a
// private Google endpoint. Credential variables that would switch the CLI into
// API-key/Vertex mode are stripped so the probe reads the same account as the
// ACP child.
func defaultACPUsageProbe(cfg ACPConfig) func(context.Context) ([]QuotaWindow, error) {
	return func(ctx context.Context) ([]QuotaWindow, error) {
		binary := strings.TrimSpace(cfg.Binary)
		if binary == "" {
			binary = DetectACPBinary()
		}
		if binary == "" {
			return nil, errors.New("acp: no antigravity binary for usage probe")
		}

		probeCtx, cancel := context.WithTimeout(ctx, acpUsageProbeTimeout)
		defer cancel()

		cmd := exec.CommandContext(probeCtx, binary, "usage", "--json")
		cmd.Dir = cfg.WorkDir
		cmd.Env = acpUsageEnvironment(os.Environ())
		// Never let a helper that inherited stdout keep Output blocked.
		cmd.WaitDelay = 2 * time.Second
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("acp: usage probe: %w", err)
		}
		return parseACPUsageOutput(out, time.Now())
	}
}

// acpUsageEnvBlocklist are the variables that change which account or backend
// the CLI talks to. An inherited API key must not shadow the OAuth sign-in.
var acpUsageEnvBlocklist = map[string]struct{}{
	"AGY_ACP_CCPA_PROJECT":           {},
	"AGY_ACP_ENABLE_OAUTH":           {},
	"AGY_ACP_FORCE_FILE_STORAGE":     {},
	"AGY_CLI_DISABLE_AUTO_UPDATE":    {},
	"CLOUDSDK_CORE_PROJECT":          {},
	"GCLOUD_PROJECT":                 {},
	"GEMINI_API_KEY":                 {},
	"GEMINI_HOME":                    {},
	"GOOGLE_API_KEY":                 {},
	"GOOGLE_APPLICATION_CREDENTIALS": {},
	"GOOGLE_CLOUD_LOCATION":          {},
	"GOOGLE_CLOUD_PROJECT":           {},
	"GOOGLE_CLOUD_QUOTA_PROJECT":     {},
	"GOOGLE_GENAI_USE_VERTEXAI":      {},
}

func acpUsageEnvironment(environ []string) []string {
	out := make([]string, 0, len(environ)+1)
	for _, entry := range environ {
		key := entry
		if i := strings.IndexByte(entry, '='); i >= 0 {
			key = entry[:i]
		}
		if _, blocked := acpUsageEnvBlocklist[strings.ToUpper(key)]; blocked {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "AGY_CLI_DISABLE_AUTO_UPDATE=true")
}

// acpUsageOutput mirrors `agy usage --json`. Only the fields needed for the
// meters are decoded; the CLI also returns human-readable descriptions.
type acpUsageOutput struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Groups []acpUsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type acpUsageGroup struct {
	Name    string           `json:"name"`
	Buckets []acpUsageBucket `json:"buckets"`
}

type acpUsageBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

// parseACPUsageOutput converts the CLI's quota groups into UI meters. Groups
// stay in CLI order; within a group the 5-hour window precedes the weekly one.
func parseACPUsageOutput(raw []byte, now time.Time) ([]QuotaWindow, error) {
	var payload acpUsageOutput
	if err := json.Unmarshal(bytes.TrimSpace(raw), &payload); err != nil {
		return nil, fmt.Errorf("acp: decode usage probe: %w", err)
	}
	if payload.Status != "SUCCESS" {
		return nil, fmt.Errorf("acp: usage probe status %q", payload.Status)
	}

	var windows []QuotaWindow
	for _, group := range payload.Command.Data.Groups {
		prefix := strings.TrimSpace(group.Name)
		if prefix == "" {
			prefix = "Antigravity"
		}

		type ranked struct {
			rank   int
			window QuotaWindow
		}
		rankedWindows := make([]ranked, 0, len(group.Buckets))
		for _, bucket := range group.Buckets {
			if bucket.RemainingFraction == nil || math.IsNaN(*bucket.RemainingFraction) || math.IsInf(*bucket.RemainingFraction, 0) {
				continue
			}
			remaining := math.Max(0, math.Min(1, *bucket.RemainingFraction))
			name, rank := acpUsageWindowName(bucket)
			window := quotaWindowFromPercent(prefix+" · "+name, (1-remaining)*100, remaining <= 0, 0)
			if reset := acpUsageResetMillis(bucket.ResetTime, now); reset > 0 {
				window.ResetsAt = reset
			}
			rankedWindows = append(rankedWindows, ranked{rank: rank, window: window})
		}
		sort.SliceStable(rankedWindows, func(i, j int) bool {
			return rankedWindows[i].rank < rankedWindows[j].rank
		})
		for _, item := range rankedWindows {
			windows = append(windows, item.window)
		}
	}
	if len(windows) == 0 {
		return nil, errors.New("acp: usage probe returned no usable windows")
	}
	return windows, nil
}

func acpUsageWindowName(bucket acpUsageBucket) (string, int) {
	switch bucket.Window {
	case "5h":
		return "5-hour", 0
	case "weekly":
		return "Weekly", 1
	case "monthly":
		return "Monthly", 2
	}
	name := strings.TrimSpace(bucket.Name)
	if name == "" {
		name = strings.TrimSpace(bucket.ID)
	}
	if name == "" {
		name = "Quota"
	}
	return name, 3
}

func acpUsageResetMillis(value string, now time.Time) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	reset, err := time.Parse(time.RFC3339, value)
	if err != nil || !reset.After(now) {
		return 0
	}
	return reset.UnixMilli()
}

// acpQuotaWindow is the optional quota window shape a future ACP version may
// include under _meta.antigravity.quota. Unknown fields are ignored.
type acpQuotaWindow struct {
	Label            string   `json:"label"`
	Name             string   `json:"name"`
	Percent          *float64 `json:"percent"`
	UsedPercent      *float64 `json:"usedPercent"`
	RemainingPercent *float64 `json:"remainingPercent"`
	Limited          bool     `json:"limited"`
	ResetsAt         int64    `json:"resetsAt"`
}

// parseACPQuotaWindows extracts quota windows from _meta.antigravity.quota.
// It accepts named rolling/weekly/monthly objects or a generic windows array.
func parseACPQuotaWindows(raw json.RawMessage) []QuotaWindow {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var payload struct {
		Rolling *acpQuotaWindow  `json:"rolling"`
		Weekly  *acpQuotaWindow  `json:"weekly"`
		Monthly *acpQuotaWindow  `json:"monthly"`
		Windows []acpQuotaWindow `json:"windows"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}

	var windows []QuotaWindow
	add := func(label string, window *acpQuotaWindow) {
		if window == nil {
			return
		}
		if converted, ok := window.toQuotaWindow(label); ok {
			windows = append(windows, converted)
		}
	}
	add("Rolling", payload.Rolling)
	add("Weekly", payload.Weekly)
	add("Monthly", payload.Monthly)
	for i, window := range payload.Windows {
		if converted, ok := window.toQuotaWindow("Window " + strconv.Itoa(i+1)); ok {
			windows = append(windows, converted)
		}
	}
	return windows
}

// toQuotaWindow converts one flexible ACP quota entry, deriving the missing
// percentage from used/remaining when necessary.
func (w acpQuotaWindow) toQuotaWindow(fallbackLabel string) (QuotaWindow, bool) {
	label := strings.TrimSpace(firstNonEmpty(w.Label, w.Name, fallbackLabel))
	var used float64
	switch {
	case w.UsedPercent != nil:
		used = *w.UsedPercent
	case w.Percent != nil:
		used = *w.Percent
	case w.RemainingPercent != nil:
		used = 100 - *w.RemainingPercent
	default:
		return QuotaWindow{}, false
	}
	return quotaWindowFromPercent(label, used, w.Limited, w.ResetsAt), true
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

func rawIDKey(id json.RawMessage) string {
	raw := strings.TrimSpace(string(id))
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		var s string
		if err := json.Unmarshal(id, &s); err == nil {
			return s
		}
	}
	return raw
}

// pendingKey distinguishes a string id ("1") from a numeric id (1). JSON-RPC
// lets both exist in the same space, and rawIDKey alone would conflate them.
func pendingKey(id json.RawMessage) string {
	raw := strings.TrimSpace(string(id))
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		var s string
		if err := json.Unmarshal(id, &s); err == nil {
			return "s:" + s
		}
	}
	return "n:" + raw
}

func killTransport(t *ACPTransport) {
	if t == nil {
		return
	}
	if t.Stdin != nil {
		_ = t.Stdin.Close()
	}
	// Closing the read end unblocks a reader whose child (or a descendant that
	// inherited stdout) refuses to exit. It is only called on shutdown/reap or
	// after the reader has already stopped, so it cannot truncate a live turn.
	if t.Stdout != nil {
		_ = t.Stdout.Close()
	}
	if t.Kill != nil {
		_ = t.Kill()
	}
}

type acpTurn struct {
	threadID    string
	model       string
	emit        func(StreamEvent)
	builder     strings.Builder
	summaries   []string
	toolNames   map[string]string
	toolSummary map[string]string
	toolStarted map[string]bool
	contextUsed int64
	contextSize int64
	// nativeSubagents tracks invoke_subagent children so their prefixed tool
	// calls can be grouped and every one is finalized when the turn ends.
	nativeSubagents map[string]*nativeSubagent
	// invokes keeps the invoke_subagent arguments by parent tool-call id: the
	// completion update may omit the args that carried Role/TypeName/Prompt.
	invokes map[string]*nativeSubagentInvoke
}

// nativeSubagent is one ACP-native subagent observed on the parent session.
type nativeSubagent struct {
	title   string
	status  string
	summary string
}

// nativeSubagentInvoke is the start payload of one invoke_subagent tool call.
type nativeSubagentInvoke struct {
	role     string
	typeName string
	prompt   string
}

func newACPTurn(threadID, model string, emit func(StreamEvent)) *acpTurn {
	return &acpTurn{
		threadID:        threadID,
		model:           model,
		emit:            emit,
		toolNames:       make(map[string]string),
		toolSummary:     make(map[string]string),
		toolStarted:     make(map[string]bool),
		nativeSubagents: make(map[string]*nativeSubagent),
		invokes:         make(map[string]*nativeSubagentInvoke),
	}
}

func (t *acpTurn) text() string { return t.builder.String() }

type acpUpdatePayload struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content"`
	RawOutput     json.RawMessage `json:"rawOutput"`
	ToolCallID    string          `json:"toolCallId"`
	Name          string          `json:"name"`
	Title         string          `json:"title"`
	Status        string          `json:"status"`
	Args          map[string]any  `json:"args"`
	Used          int64           `json:"used"`
	Size          int64           `json:"size"`
}

func (t *acpTurn) apply(raw json.RawMessage) {
	var u acpUpdatePayload
	if err := json.Unmarshal(raw, &u); err != nil {
		return
	}
	switch u.SessionUpdate {
	case "agent_message_chunk":
		text := acpContentText(u.Content)
		if text == "" {
			return
		}
		t.builder.WriteString(text)
		t.emit(StreamEvent{Type: EventTextDelta, ThreadID: t.threadID, Text: text})
	case "agent_thought_chunk":
		text := acpContentText(u.Content)
		if text == "" {
			return
		}
		t.emit(StreamEvent{Type: EventThought, ThreadID: t.threadID, Text: text})
	case "usage_update":
		if u.Used > 0 || u.Size > 0 {
			t.contextUsed = u.Used
			t.contextSize = u.Size
			t.emit(StreamEvent{
				Type:     EventUsage,
				ThreadID: t.threadID,
				Usage: &UsageInfo{
					Provider:    "acp",
					Model:       t.model,
					ContextUsed: u.Used,
					ContextSize: u.Size,
				},
			})
		}
	case "tool_call":
		t.handleToolUpdate(u, true)
	case "tool_call_update":
		t.handleToolUpdate(u, false)
	}
}

// handleToolUpdate routes one tool_call/tool_call_update. ACP-native
// subagents report their child tools on the parent session with a
// `<subagent-uuid>:<call-id>` id: those never enter the parent's flat tool
// list. invoke_subagent itself is represented by the subagent card instead of
// a parent tool row.
func (t *acpTurn) handleToolUpdate(u acpUpdatePayload, initial bool) {
	id := strings.TrimSpace(u.ToolCallID)
	name := strings.TrimSpace(u.Name)
	if id != "" && name != "" {
		t.toolNames[id] = name
	}
	if name == "" {
		name = t.toolNames[id]
	}
	if name == "" {
		name = "tool"
	}

	if subID, callID, ok := t.splitNativeSubagentToolID(id); ok {
		t.handleNativeSubagentTool(u, subID, callID, name)
		return
	}
	if isInvokeSubagentTool(name) {
		t.handleInvokeSubagent(u)
		return
	}

	terminal := u.Status == "completed" || u.Status == "failed"
	if initial || (!terminal && !t.toolStarted[id]) {
		t.startTool(u)
	}
	if terminal {
		t.finishTool(u)
		if isManageSubagentsTool(name) {
			t.handleManageSubagents(u)
		}
	}
}

func (t *acpTurn) startTool(u acpUpdatePayload) {
	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = "tool"
	}
	summary := acpArgsSummary(u.Args)
	if summary == "" {
		summary = truncate(oneLine(u.Title), 160)
	}
	if id := strings.TrimSpace(u.ToolCallID); id != "" {
		t.toolNames[id] = name
		t.toolSummary[id] = summary
		t.toolStarted[id] = true
	}
	t.emit(StreamEvent{
		Type:     EventToolStart,
		ThreadID: t.threadID,
		ToolID:   u.ToolCallID,
		ToolName: name,
		Summary:  summary,
	})
}

func (t *acpTurn) finishTool(u acpUpdatePayload) {
	id := strings.TrimSpace(u.ToolCallID)
	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = t.toolNames[id]
	}
	if name == "" {
		name = "tool"
	}
	output := acpToolOutputText(u.Content)
	emitSummary := truncate(oneLine(output), 200)
	if emitSummary == "" {
		emitSummary = truncate(oneLine(u.Title), 200)
	}
	t.emit(StreamEvent{
		Type:     EventToolEnd,
		ThreadID: t.threadID,
		ToolID:   u.ToolCallID,
		ToolName: name,
		Status:   u.Status,
		Summary:  emitSummary,
	})

	line := t.toolSummary[id]
	if line == "" {
		line = oneLine(output)
	}
	if line == "" {
		line = "no output"
	}
	t.summaries = append(t.summaries, truncate(name+": "+line, 200))
}

// splitNativeSubagentToolID splits a `<subagent-uuid>:<call-id>` tool id. The
// left side must be a UUID or a subagent already registered on this turn, so a
// normal tool id that happens to contain a colon is never swallowed.
func (t *acpTurn) splitNativeSubagentToolID(toolCallID string) (subID, callID string, ok bool) {
	id := strings.TrimSpace(toolCallID)
	idx := strings.IndexByte(id, ':')
	if idx <= 0 || idx >= len(id)-1 {
		return "", "", false
	}
	left, right := id[:idx], id[idx+1:]
	if isUUID(left) {
		return left, right, true
	}
	if _, tracked := t.nativeSubagents[left]; tracked {
		return left, right, true
	}
	return "", "", false
}

// ensureNativeSubagent lazily registers a native subagent. Prefixed tool calls
// can arrive before invoke_subagent completes (and reports the UUID), so the
// fallback title is upgraded when the real Role/TypeName arrives.
func (t *acpTurn) ensureNativeSubagent(subID string) *nativeSubagent {
	if t.nativeSubagents == nil {
		t.nativeSubagents = make(map[string]*nativeSubagent)
	}
	sub := t.nativeSubagents[subID]
	if sub == nil {
		sub = &nativeSubagent{title: "Subagent", status: "running"}
		t.nativeSubagents[subID] = sub
	}
	return sub
}

func (t *acpTurn) handleInvokeSubagent(u acpUpdatePayload) {
	id := strings.TrimSpace(u.ToolCallID)
	invoke := t.invokes[id]
	if invoke == nil {
		invoke = &nativeSubagentInvoke{}
		t.invokes[id] = invoke
	}
	if role := argString(u.Args, "Role", "role"); role != "" {
		invoke.role = role
	}
	if typeName := argString(u.Args, "TypeName", "typeName", "type_name"); typeName != "" {
		invoke.typeName = typeName
	}
	if prompt := argString(u.Args, "Prompt", "prompt"); prompt != "" {
		invoke.prompt = prompt
	}

	terminal := u.Status == "completed" || u.Status == "failed"
	if !terminal {
		// The invocation itself is represented by the subagent card once it
		// completes; never emit a flat parent tool row for it.
		return
	}

	// A failed invocation has no subagent to group, and one without a
	// conversation id has nothing to group under; keep a normal parent tool row
	// so the turn still shows what happened.
	subID := ""
	if u.Status != "failed" {
		subID = extractSubagentUUID(acpToolOutput(u))
	}
	if subID == "" {
		if !t.toolStarted[id] {
			t.startTool(u)
		}
		t.finishTool(u)
		return
	}

	sub := t.ensureNativeSubagent(subID)
	if title := firstNonEmpty(invoke.role, invoke.typeName, "Subagent"); title != "Subagent" {
		sub.title = title
	}
	t.emit(StreamEvent{
		Type:     EventSubagent,
		ThreadID: t.threadID,
		ToolID:   subID,
		ToolName: sub.title,
		Status:   sub.status,
		Summary:  truncate(oneLine(invoke.prompt), 160),
		Native:   true,
	})
}

// handleNativeSubagentTool surfaces one prefixed child tool call as a
// subagent_update. It deliberately never emits EventToolStart/EventToolEnd:
// those belong only to the parent's own flat tool list.
func (t *acpTurn) handleNativeSubagentTool(u acpUpdatePayload, subID, callID, name string) {
	sub := t.ensureNativeSubagent(subID)
	fullID := strings.TrimSpace(u.ToolCallID)
	terminal := u.Status == "completed" || u.Status == "failed"

	summary := acpArgsSummary(u.Args)
	if summary == "" {
		summary = truncate(oneLine(u.Title), 160)
	}
	output := ""
	if terminal {
		// A finished call is described by its output, which is more useful than
		// the invocation arguments.
		output = acpToolOutput(u)
		if finishSummary := truncate(oneLine(output), 200); finishSummary != "" {
			summary = finishSummary
		}
	}

	if summary != "" {
		t.toolSummary[fullID] = summary
	}

	status := strings.TrimSpace(u.Status)
	if status == "" {
		status = "running"
	}
	eventSummary := name
	if summary != "" {
		eventSummary = truncate(name+": "+summary, 200)
	}
	sub.summary = eventSummary

	t.emit(StreamEvent{
		Type:     EventSubagent,
		ThreadID: t.threadID,
		ToolID:   subID,
		ToolName: sub.title,
		Status:   sub.status,
		Summary:  eventSummary,
		Native:   true,
		SubagentTool: &SubagentToolUpdate{
			ID:      callID,
			Name:    name,
			Status:  status,
			Summary: summary,
		},
	})

	if terminal {
		line := oneLine(output)
		if line == "" {
			line = t.toolSummary[fullID]
		}
		if line == "" {
			line = summary
		}
		if line == "" {
			line = "no output"
		}
		t.summaries = append(t.summaries, truncate(sub.title+" · "+name+": "+line, 200))
	}
}

// handleManageSubagents applies kill/kill_all once the management call
// completes, so a killed native subagent never stays running in the UI.
func (t *acpTurn) handleManageSubagents(u acpUpdatePayload) {
	action := strings.ToLower(strings.TrimSpace(argString(u.Args, "Action", "action")))
	if action != "kill" && action != "kill_all" {
		return
	}
	target := argString(u.Args,
		"SubagentId", "subagentId", "subagent_id",
		"ConversationId", "conversationId", "conversation_id",
		"Target", "target", "Id", "id",
	)
	for _, id := range t.nativeSubagentIDs() {
		sub := t.nativeSubagents[id]
		if sub.status != "running" {
			continue
		}
		if action == "kill" && target != "" &&
			!strings.EqualFold(target, id) && !strings.EqualFold(target, sub.title) {
			continue
		}
		sub.status = "cancelled"
		t.emit(StreamEvent{
			Type:     EventSubagent,
			ThreadID: t.threadID,
			ToolID:   id,
			ToolName: sub.title,
			Status:   "cancelled",
			Native:   true,
		})
	}
}

// finalizeSubagents closes out every still-running native subagent so a clean,
// cancelled, or failed turn never leaves a subagent card stuck on running.
func (t *acpTurn) finalizeSubagents(finalStatus string) {
	if len(t.nativeSubagents) == 0 {
		return
	}
	for _, id := range t.nativeSubagentIDs() {
		sub := t.nativeSubagents[id]
		if sub.status != "running" {
			continue
		}
		sub.status = finalStatus
		t.emit(StreamEvent{
			Type:     EventSubagent,
			ThreadID: t.threadID,
			ToolID:   id,
			ToolName: sub.title,
			Status:   finalStatus,
			Summary:  sub.summary,
			Native:   true,
		})
	}
}

// nativeSubagentIDs returns the registered UUIDs in deterministic order.
func (t *acpTurn) nativeSubagentIDs() []string {
	ids := make([]string, 0, len(t.nativeSubagents))
	for id := range t.nativeSubagents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func isInvokeSubagentTool(name string) bool {
	return strings.Contains(strings.ToLower(name), "invoke_subagent")
}

func isManageSubagentsTool(name string) bool {
	return strings.Contains(strings.ToLower(name), "manage_subagents")
}

// argString returns the first non-empty string argument among keys.
func argString(args map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := args[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// isUUID reports whether s is exactly a 36-character 8-4-4-4-12 hex UUID.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch i {
		case 8, 13, 18, 23:
			if s[i] != '-' {
				return false
			}
		default:
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

func isHexOrDash(c byte) bool {
	return c == '-' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// extractSubagentUUID finds the subagent conversation id in tool output. ACP
// agents return JSON with conversationId/conversation_id; some builds only
// mention the UUID in prose, so fall back to a boundary-checked scan.
func extractSubagentUUID(output string) string {
	text := strings.TrimSpace(output)
	if text == "" {
		return ""
	}
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") {
		var parsed any
		if err := json.Unmarshal([]byte(text), &parsed); err == nil {
			if id := findConversationID(parsed); id != "" {
				return id
			}
		}
	}
	for i := 0; i+36 <= len(text); i++ {
		if !isUUID(text[i : i+36]) {
			continue
		}
		beforeOK := i == 0 || !isHexOrDash(text[i-1])
		afterOK := i+36 == len(text) || !isHexOrDash(text[i+36])
		if beforeOK && afterOK {
			return text[i : i+36]
		}
	}
	return ""
}

// findConversationID walks decoded JSON looking for a conversationId value.
func findConversationID(value any) string {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch strings.ToLower(key) {
			case "conversationid", "conversation_id":
				if id, ok := child.(string); ok && isUUID(strings.TrimSpace(id)) {
					return strings.TrimSpace(id)
				}
			}
		}
		for _, child := range typed {
			if id := findConversationID(child); id != "" {
				return id
			}
		}
	case []any:
		for _, child := range typed {
			if id := findConversationID(child); id != "" {
				return id
			}
		}
	}
	return ""
}

func acpContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		return ""
	}
	return content.Text
}

func acpToolOutputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var parts []struct {
		Type    string `json:"type"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	for _, part := range parts {
		if part.Content.Text != "" {
			return part.Content.Text
		}
	}
	return ""
}

// acpToolOutput prefers the normalized content block and falls back to
// rawOutput, which some tools use for their structured result.
func acpToolOutput(u acpUpdatePayload) string {
	if text := acpToolOutputText(u.Content); text != "" {
		return text
	}
	if len(u.RawOutput) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(u.RawOutput, &text); err == nil {
		return text
	}
	return string(u.RawOutput)
}

func acpArgsSummary(args map[string]any) string {
	for _, key := range []string{
		"toolSummary", "CommandLine", "command", "cmd",
		"Path", "path", "filePath", "file_path",
		"Target", "target", "pattern", "Pattern",
		"query", "Query", "url", "Url", "URL",
		"Directory", "directory", "Prompt", "prompt",
		"Description", "description",
	} {
		if value, ok := args[key].(string); ok && strings.TrimSpace(value) != "" {
			return truncate(oneLine(value), 160)
		}
	}
	return ""
}

func defaultACPWorkDir() string {
	// Home keeps the relative --gemini-dir default (`.gemini`) and the agent's
	// app data stable no matter where the daemon was launched from. Falling
	// back to the user cache keeps a missing HOME from failing the spawn.
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return home
	}
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "acp-connector", "acp")
}

func defaultACPCommandFactory(cfg ACPConfig) func() (*ACPTransport, error) {
	return func() (*ACPTransport, error) {
		binary := cfg.Binary
		if binary == "" {
			binary = DetectACPBinary()
		}
		if binary == "" {
			return nil, errors.New("acp: no antigravity binary found (set ACPConfig.Binary)")
		}
		appData := cfg.AppDataDir
		if appData == "" {
			appData = defaultACPAppDataDir
		}
		if filepath.IsAbs(appData) {
			return nil, fmt.Errorf("acp: --app-data-dir must be relative, got %q", appData)
		}
		workDir := cfg.WorkDir
		if workDir == "" {
			workDir = defaultACPWorkDir()
		}
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return nil, fmt.Errorf("acp: create work dir: %w", err)
		}

		args := append([]string{}, cfg.Args...)
		args = append(args, "--app-data-dir", appData)

		cmd := exec.Command(binary, args...)
		// Run in a stable directory so --app-data-dir never lands in whatever
		// CWD the daemon was launched from (launchd, a test runner, /).
		cmd.Dir = workDir
		// Own process group: killing the child also reaches any workers it
		// spawned (--process-per-session).
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

		// Use explicit os.Pipe files rather than StdinPipe/StdoutPipe. cmd.Wait
		// closes the parent ends of the latter, and waiting concurrently with
		// the reader (which the process watcher must do) can truncate the final
		// NDJSON record. With explicit pipes the child's exit is the only thing
		// that closes the write end, so the reader drains every byte first.
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("acp: stdin pipe: %w", err)
		}
		stdoutR, stdoutW, err := os.Pipe()
		if err != nil {
			_ = stdinR.Close()
			_ = stdinW.Close()
			return nil, fmt.Errorf("acp: stdout pipe: %w", err)
		}
		cmd.Stdin = stdinR
		cmd.Stdout = stdoutW
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			_ = stdinR.Close()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			return nil, fmt.Errorf("acp: start %s: %w", binary, err)
		}
		// The child owns its duplicated ends now.
		_ = stdinR.Close()
		_ = stdoutW.Close()

		// Reap the process once, for its whole lifetime: a crash must never
		// leave a <defunct> child behind. Kill waits on this instead of calling
		// Wait a second time.
		waitDone := make(chan struct{})
		var waitErr error
		go func() {
			waitErr = cmd.Wait()
			close(waitDone)
		}()

		var killOne sync.Once
		kill := func() error {
			var killErr error
			killOne.Do(func() {
				_ = stdinW.Close()
				select {
				case <-waitDone:
					// Already exited and reaped; do not signal a pid that may
					// have been reused.
					killErr = waitErr
					return
				default:
				}
				if cmd.Process == nil {
					return
				}
				pid := cmd.Process.Pid
				_ = syscall.Kill(-pid, syscall.SIGTERM)
				select {
				case <-waitDone:
					killErr = waitErr
				case <-time.After(2 * time.Second):
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					<-waitDone
					killErr = waitErr
				}
			})
			return killErr
		}

		return &ACPTransport{
			Stdin:  stdinW,
			Stdout: stdoutR,
			Kill:   kill,
			Wait: func() error {
				<-waitDone
				return waitErr
			},
		}, nil
	}
}
