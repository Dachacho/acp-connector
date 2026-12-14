package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Each request owns one app-server process. Codex persists the thread on disk,
// so idle conversations need neither a process nor a connection pool. A cold
// spawn plus initialize costs ~75ms on an M-series laptop, which is far below
// the model's own first-token latency.
type Codex struct {
	binary string
	// TurnIdleTimeout aborts a turn that receives no app-server events for
	// this long. Defaults to 4m; tests inject short values.
	TurnIdleTimeout time.Duration

	// quota caches the rate-limit snapshot reported during a turn, so the
	// usage drawer does not spawn a process for numbers we already saw.
	mu            sync.Mutex
	quota         *QuotaInfo
	quotaAt       time.Time
	quotaNegUntil time.Time
	quotaNegErr   error
	quotaFetchMu  sync.Mutex

	// modelsMu guards the short-lived model catalog cache and the in-flight
	// probe shared so /api/models bursts spawn one process.
	modelsMu       sync.Mutex
	modelsCache    []ModelInfo
	modelsCachedAt time.Time
	modelsFlight   *modelCall
}

const (
	// A cancelled turn is asked to stop and given this long to persist its
	// partial rollout before the process group is killed.
	codexInterruptGrace = 1200 * time.Millisecond
	// Bound how long a cancellation waits to write turn/interrupt before it
	// kills the process group. A wedged stdin writer must not deadlock Cancel.
	codexInterruptWriteTimeout = 250 * time.Millisecond
	codexQuotaTTL              = 30 * time.Second
	codexModelsTTL             = 60 * time.Second
	// Bound on how long an idle thread may wait for its terminal frame.
	codexIdleSettle     = 3 * time.Second
	codexToolSummaryMax = 500
	codexSubagentMax    = 280
	// Bound notifications buffered while an RPC response is pending. Deltas are
	// coalesced first; if critical frames still exceed either bound the turn
	// fails explicitly instead of losing content.
	codexPendingMax      = 256
	codexPendingMaxBytes = 8 << 20
)

func NewCodex(binary string) *Codex {
	return &Codex{binary: binary, TurnIdleTimeout: defaultTurnIdleTimeout}
}

func (*Codex) Name() string { return "codex" }

func (*Codex) Capabilities() Capabilities {
	return Capabilities{SupportsMCP: false, PersistentSessions: true, SupportsImages: true}
}

func (*Codex) Close() error { return nil }

// Cancel is intentionally empty: the orchestrator cancels the Send context
// first, and that cancellation is what interrupts the turn inside stream.
func (*Codex) Cancel(context.Context, string) error { return nil }

type codexRPC struct {
	cmd   *exec.Cmd
	in    io.WriteCloser
	enc   *json.Encoder
	lines *bufio.Scanner
	seq   int

	// writeMu guards enc/in and the closed flag: a cancellation writes while the
	// turn goroutine may already be closing stdin, and encoding on a closed pipe
	// both races and errors.
	writeMu sync.Mutex
	closed  bool
	// killMu guards reaped, so a late cancel cannot signal a reaped process
	// group whose pid may have been reused.
	killMu  sync.Mutex
	reaped  bool
	stateMu sync.Mutex
	// threadID/turnID identify the turn to interrupt when the context dies.
	threadID string
	turnID   string
	// pending holds notifications read while call waits for a response. Dropping
	// them would lose quota snapshots or turn progress that arrives before the
	// matching response.
	pending      []codexFrame
	pendingBytes int
	pumpStop     chan struct{}
	pumpDone     chan struct{}
	pumpOnce     sync.Once
}

type codexFrame struct {
	ID             json.RawMessage
	Method         string
	Params, Result json.RawMessage
	Error          *struct{ Message string }
}

type codexParams map[string]any

func (c *Codex) open(ctx context.Context) (*codexRPC, error) {
	cmd := exec.CommandContext(ctx, c.binary, "app-server", "-c", `model_provider="openai"`)
	// The npm launcher may spawn a native child.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Abandoned pipes must not wedge Wait once the child is signalled.
	cmd.WaitDelay = 3 * time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	rpc := &codexRPC{cmd: cmd, in: in, enc: json.NewEncoder(in), lines: bufio.NewScanner(out)}
	rpc.lines.Buffer(make([]byte, 65536), 8<<20)
	// Cancelling a turn kills the whole process group. Ask the server to
	// interrupt first so it can persist the partial rollout: without this a
	// cancelled thread loses everything after its last completed item. Only a
	// turn that was actually asked to stop earns the grace period, so cancelling
	// Models/Quota/pre-turn Send does not sleep for nothing.
	cmd.Cancel = func() error {
		// Writing turn/interrupt takes writeMu and can block forever if the
		// child's stdin pipe is full. Bound that write so killGroup always runs.
		delivered := make(chan bool, 1)
		go func() { delivered <- rpc.interrupt() }()
		writeTimer := time.NewTimer(codexInterruptWriteTimeout)
		defer writeTimer.Stop()
		select {
		case ok := <-delivered:
			if ok {
				time.Sleep(codexInterruptGrace)
			}
		case <-writeTimer.C:
		}
		return rpc.killGroup()
	}
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("start Codex: %w", err)
	}
	if err = rpc.initialize(); err != nil {
		rpc.close()
		return nil, err
	}
	return rpc, nil
}

// setTarget records the turn a cancellation should interrupt.
func (r *codexRPC) setTarget(thread, turn string) {
	r.stateMu.Lock()
	r.threadID, r.turnID = thread, turn
	r.stateMu.Unlock()
}

// interrupt asks the server to stop the current turn and reports whether the
// request was actually delivered. It runs on the cancellation goroutine, so a
// closed stdin must be a quiet no-op rather than a blocking write.
func (r *codexRPC) interrupt() bool {
	r.stateMu.Lock()
	thread, turn := r.threadID, r.turnID
	r.stateMu.Unlock()
	if thread == "" || turn == "" {
		return false
	}
	err := r.send(codexParams{
		"method": "turn/interrupt",
		"params": codexParams{"threadId": thread, "turnId": turn},
	})
	return err == nil
}

func (r *codexRPC) send(value any) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.closed {
		return io.ErrClosedPipe
	}
	return r.enc.Encode(value)
}

// closeStdin shuts the write side exactly once. Closing under writeMu makes it
// mutually exclusive with send, so no encoder write can race the close.
func (r *codexRPC) closeStdin() {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	if r.in != nil {
		_ = r.in.Close()
	}
}

// killGroup SIGKILLs the process group unless Wait already reaped it.
func (r *codexRPC) killGroup() error {
	r.killMu.Lock()
	defer r.killMu.Unlock()
	if r.reaped || r.cmd == nil || r.cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL)
}

func (r *codexRPC) stopPump() {
	if r.pumpStop == nil {
		return
	}
	r.pumpOnce.Do(func() { close(r.pumpStop) })
}

func (r *codexRPC) close() {
	// Close stdin first: the server sees EOF and can flush its session. Going
	// through cmd.Cancel here would write to the just-closed pipe and then sleep
	// through the interrupt grace period for no reason.
	r.closeStdin()
	r.stopPump()
	// Give the server a chance to flush its session on EOF before the group is
	// killed; the timer is stopped once Wait returns.
	timer := time.AfterFunc(2*time.Second, func() { _ = r.killGroup() })
	if r.pumpDone != nil {
		<-r.pumpDone
	}
	_ = r.cmd.Wait()
	r.killMu.Lock()
	r.reaped = true
	r.killMu.Unlock()
	timer.Stop()
}

func (r *codexRPC) initialize() error {
	if err := r.call("initialize", codexParams{"clientInfo": codexParams{"name": "acp_connector", "version": "1"}}, nil); err != nil {
		return err
	}
	if err := r.send(codexParams{"method": "initialized"}); err != nil {
		return err
	}
	var auth struct{ Account struct{ Type string } }
	if err := r.call("account/read", codexParams{}, &auth); err != nil {
		return err
	}
	switch auth.Account.Type {
	case "chatgpt":
		return nil
	case "":
		return errors.New("Codex is not signed in. Run `codex login` on the connector host")
	default:
		return fmt.Errorf("Codex requires ChatGPT sign-in (found %q). Run `codex login` and choose ChatGPT", auth.Account.Type)
	}
}

func (r *codexRPC) read() (codexFrame, error) {
	for r.lines.Scan() {
		var f codexFrame
		if err := json.Unmarshal(r.lines.Bytes(), &f); err != nil {
			return f, fmt.Errorf("Codex response: %w", err)
		}
		if f.Method == "" || len(f.ID) == 0 {
			return f, nil
		}
		// Never leave a server request pending or silently grant permissions.
		if err := r.send(codexParams{"id": f.ID, "error": codexParams{"code": -32601, "message": "unsupported client request"}}); err != nil {
			return f, err
		}
	}
	if err := r.lines.Err(); err != nil {
		return codexFrame{}, err
	}
	return codexFrame{}, errors.New("Codex app-server closed unexpectedly")
}

func (r *codexRPC) call(method string, params codexParams, dst any) error {
	r.seq++
	if err := r.send(codexParams{"id": r.seq, "method": method, "params": params}); err != nil {
		return err
	}
	want := fmt.Sprint(r.seq)
	for {
		f, err := r.read()
		if err != nil {
			return err
		}
		if string(f.ID) != want {
			if f.Method != "" {
				// A notification raced the response. Keep it for the stream
				// instead of discarding provider state it carries.
				if err := r.queuePending(f); err != nil {
					return err
				}
			}
			continue
		}
		if f.Error != nil {
			return fmt.Errorf("Codex %s: %s", method, f.Error.Message)
		}
		if dst == nil {
			return nil
		}
		return json.Unmarshal(f.Result, dst)
	}
}

func codexFrameSize(f codexFrame) int {
	return len(f.ID) + len(f.Method) + len(f.Params) + len(f.Result)
}

func codexDeltaMethod(method string) bool {
	switch method {
	case "item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		return true
	default:
		return false
	}
}

func codexCriticalNotification(method string) bool {
	switch method {
	case "item/agentMessage/delta",
		"item/reasoning/summaryTextDelta",
		"item/reasoning/textDelta",
		"item/started", "item/completed",
		"thread/tokenUsage/updated",
		"thread/status/changed",
		"error",
		"turn/completed":
		return true
	default:
		return false
	}
}

// codexDeltaPayload is the mergeable subset of one streaming delta notification.
type codexDeltaPayload struct {
	ThreadID     string `json:"threadId"`
	TurnID       string `json:"turnId"`
	ItemID       string `json:"itemId"`
	Delta        string `json:"delta"`
	ContentIndex *int   `json:"contentIndex,omitempty"`
	SummaryIndex *int   `json:"summaryIndex,omitempty"`
}

func codexParseDelta(f codexFrame) (codexDeltaPayload, bool) {
	var d codexDeltaPayload
	if err := json.Unmarshal(f.Params, &d); err != nil {
		return d, false
	}
	return d, true
}

func codexSameDeltaStream(a, b codexDeltaPayload) bool {
	return a.ThreadID == b.ThreadID && a.TurnID == b.TurnID && a.ItemID == b.ItemID
}

// queuePending retains a notification read while waiting for an RPC response.
// Streaming deltas are coalesced, disposable snapshots are replaced/dropped,
// and critical events fail loudly when even the coalesced queue cannot hold
// them. Silently dropping a delta would return a successful but truncated turn.
func (r *codexRPC) queuePending(f codexFrame) error {
	if codexDeltaMethod(f.Method) {
		if merged, err := r.mergePendingDelta(f); merged {
			return err
		}
	}
	if f.Method == "account/rateLimits/updated" {
		for i := range r.pending {
			if r.pending[i].Method != f.Method {
				continue
			}
			oldSize := codexFrameSize(r.pending[i])
			newSize := codexFrameSize(f)
			if r.pendingBytes-oldSize+newSize > codexPendingMaxBytes {
				return nil // disposable: keep the older snapshot
			}
			r.pending[i] = f
			r.pendingBytes += newSize - oldSize
			return nil
		}
	}

	size := codexFrameSize(f)
	projected := r.pendingBytes + size
	if !codexCriticalNotification(f.Method) && (len(r.pending) >= codexPendingMax || projected > codexPendingMaxBytes) {
		return nil
	}
	if len(r.pending) >= codexPendingMax || projected > codexPendingMaxBytes {
		return fmt.Errorf("Codex notification buffer exceeded: %s needs %d bytes with %d frames queued",
			f.Method, size, len(r.pending))
	}
	r.pending = append(r.pending, f)
	r.pendingBytes = projected
	return nil
}

// mergePendingDelta appends an early streaming delta to an existing matching
// frame. The first bool reports whether a merge was attempted.
func (r *codexRPC) mergePendingDelta(f codexFrame) (bool, error) {
	if len(r.pending) == 0 {
		return false, nil
	}
	next, ok := codexParseDelta(f)
	if !ok {
		return false, nil
	}
	// Only the newest frame may absorb the delta. Merging across an intervening
	// notification would reorder text and tool/progress events.
	prevFrame := r.pending[len(r.pending)-1]
	if prevFrame.Method != f.Method {
		return false, nil
	}
	prev, ok := codexParseDelta(prevFrame)
	if !ok || !codexSameDeltaStream(prev, next) {
		return false, nil
	}
	prev.Delta += next.Delta
	params, err := json.Marshal(prev)
	if err != nil {
		return true, fmt.Errorf("Codex coalesce %s: %w", f.Method, err)
	}
	oldSize := codexFrameSize(prevFrame)
	prevFrame.Params = params
	newSize := codexFrameSize(prevFrame)
	projected := r.pendingBytes - oldSize + newSize
	if projected > codexPendingMaxBytes {
		return true, fmt.Errorf("Codex notification buffer exceeded: coalesced %s needs %d bytes",
			f.Method, projected)
	}
	r.pending[len(r.pending)-1] = prevFrame
	r.pendingBytes = projected
	return true, nil
}

// codexPreTurnTerminal reports notifications that can only describe work
// before turn/start. A stale one from thread/resume or thread/start must not
// terminate the new turn.
func codexPreTurnTerminal(method string) bool {
	switch method {
	case "error", "thread/status/changed", "turn/completed":
		return true
	default:
		return false
	}
}

// discardPreTurnTerminals drops queued terminal state from the session setup
// calls. Rate-limit and other non-terminal notifications are preserved.
func (r *codexRPC) discardPreTurnTerminals() {
	if len(r.pending) == 0 {
		return
	}
	kept := make([]codexFrame, 0, len(r.pending))
	for _, f := range r.pending {
		if !codexPreTurnTerminal(f.Method) {
			kept = append(kept, f)
		}
	}
	r.pending = kept
	r.pendingBytes = 0
	for _, f := range kept {
		r.pendingBytes += codexFrameSize(f)
	}
}

// next returns a notification queued during an RPC call before reading further
// from the wire, preserving the order the server emitted it.
func (r *codexRPC) next() (codexFrame, error) {
	if len(r.pending) > 0 {
		f := r.pending[0]
		r.pending = r.pending[1:]
		r.pendingBytes -= codexFrameSize(f)
		if r.pendingBytes < 0 {
			r.pendingBytes = 0
		}
		return f, nil
	}
	return r.read()
}

func (c *Codex) Models(ctx context.Context, _ string) ([]ModelInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.modelsMu.Lock()
	if c.modelsCache != nil && time.Since(c.modelsCachedAt) < codexModelsTTL {
		cached := cloneModelInfos(c.modelsCache)
		c.modelsMu.Unlock()
		return cached, nil
	}
	call := c.modelsFlight
	if call == nil {
		call = &modelCall{done: make(chan struct{})}
		c.modelsFlight = call
		go func() {
			fetchCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			models, err := c.fetchModels(fetchCtx)
			c.modelsMu.Lock()
			if err == nil {
				c.modelsCache = cloneModelInfos(models)
				c.modelsCachedAt = time.Now()
			}
			call.models = models
			call.err = err
			c.modelsFlight = nil
			close(call.done)
			c.modelsMu.Unlock()
		}()
	}
	c.modelsMu.Unlock()

	select {
	case <-call.done:
		return cloneModelInfos(call.models), call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Codex) fetchModels(ctx context.Context) ([]ModelInfo, error) {
	r, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	defer r.close()
	var models []ModelInfo
	params := codexParams{}
	seenCursor := make(map[string]struct{}, 2)
	for {
		var page struct {
			Data []struct {
				Model, DisplayName, DefaultReasoningEffort string
				SupportedReasoningEfforts                  []struct{ ReasoningEffort string }
				Hidden                                     bool
			}
			NextCursor string
		}
		if err := r.call("model/list", params, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			if !m.Hidden && m.Model != "" {
				info := ModelInfo{Provider: c.Name(), ID: m.Model, Label: m.DisplayName, DefaultEffort: m.DefaultReasoningEffort}
				for _, option := range m.SupportedReasoningEfforts {
					if option.ReasoningEffort != "" {
						info.ReasoningEfforts = append(info.ReasoningEfforts, option.ReasoningEffort)
					}
				}
				models = append(models, info)
			}
		}
		if page.NextCursor == "" {
			return models, nil
		}
		if _, dup := seenCursor[page.NextCursor]; dup {
			// A repeated cursor would page forever.
			return models, nil
		}
		seenCursor[page.NextCursor] = struct{}{}
		params["cursor"] = page.NextCursor
	}
}

func (c *Codex) Send(ctx context.Context, p SendParams, emit func(StreamEvent)) (string, string, []string, error) {
	if emit == nil {
		emit = func(StreamEvent) {}
	}
	r, err := c.open(ctx)
	if err != nil {
		return "", "", nil, err
	}
	defer r.close()

	params := codexParams{"cwd": p.CWD, "sandbox": "danger-full-access", "approvalPolicy": "never", "modelProvider": "openai"}
	model, effort, _ := strings.Cut(p.Model, "#effort=")
	if model != "" && model != "default" {
		params["model"] = model
	}
	var session struct{ Thread struct{ ID string } }
	recovered := ""
	if p.SessionID != "" {
		params["threadId"] = p.SessionID
		params["excludeTurns"] = true
		// A thread can vanish (fresh ~/.codex, deleted or archived thread). Only
		// that specific error is safe to recover from by starting a new thread;
		// any other resume failure (transient server fault, thread busy in
		// another client) must surface, because silently starting a new thread
		// silently drops the conversation context.
		if err = r.call("thread/resume", params, &session); err != nil {
			if !codexThreadMissing(err) {
				return "", "", nil, err
			}
			// The vanished thread already saw everything up to the local synced
			// cursor. Re-inject that prefix from SQLite so starting over keeps
			// the conversation instead of silently dropping it.
			if p.RecoverContext != nil {
				recovered, err = p.RecoverContext()
				if err != nil {
					return "", "", nil, fmt.Errorf("rebuild Codex context: %w", err)
				}
			}
			delete(params, "threadId")
			delete(params, "excludeTurns")
			err = r.call("thread/start", params, &session)
		}
	} else {
		err = r.call("thread/start", params, &session)
	}
	if err != nil {
		return "", "", nil, err
	}
	id := session.Thread.ID
	if id == "" {
		return "", "", nil, errors.New("Codex returned an unexpected thread ID")
	}

	prompt := p.Prompt
	if recovered != "" {
		prompt = recovered + prompt
	}
	input := []codexParams{{"type": "text", "text": prompt}}
	for _, a := range p.Attachments {
		input = append(input, codexParams{"type": "localImage", "path": a.Path})
	}
	// A failed/idle status queued while resuming the thread describes the
	// previous turn; it must not be mistaken for this turn's terminal state.
	r.discardPreTurnTerminals()
	var started struct{ Turn struct{ ID string } }
	turn := codexParams{"threadId": id, "input": input}
	if effort != "" {
		turn["effort"] = effort
	}
	if err = r.call("turn/start", turn, &started); err != nil {
		return "", "", nil, err
	}
	if started.Turn.ID == "" {
		return "", "", nil, errors.New("Codex returned no turn ID")
	}
	// A stale idle/failure can also sit behind the resume response and ahead of
	// the turn/start response. It is still pre-turn state, not this turn's end.
	r.discardPreTurnTerminals()
	r.setTarget(id, started.Turn.ID)

	text, tools, err := c.stream(r, id, started.Turn.ID, func(e StreamEvent) { e.ThreadID = p.ThreadID; emit(e) })
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return id, text, tools, err
}

type codexTokens struct {
	InputTokens, OutputTokens, CachedInputTokens, CacheWriteInputTokens,
	ReasoningOutputTokens, TotalTokens int64
}

// codexUpdate is the union of every notification payload stream reads. Missing
// fields simply decode empty.
type codexUpdate struct {
	ThreadID, TurnID, Delta, ItemID string
	Item                            struct {
		ID, Type, Text, Status, Command, Tool string
		Prompt, AgentPath, AgentThreadID      string
		Kind                                  string
		// Content and Summary are polymorphic: reasoning items carry []string,
		// userMessage content carries objects. Decode them per item type.
		Content, Summary  json.RawMessage
		ReceiverThreadIDs []string
		AgentsStates      map[string]struct{ Status, Message string }
	}
	Turn struct {
		ID, Status string
		Error      struct{ Message string }
		Items      []struct{ Type, ID, Text string }
	}
	TokenUsage struct {
		Last, Total        codexTokens
		ModelContextWindow int64
	}
	// thread/status/changed reports the thread lifecycle. Codex does not always
	// send turn/completed — an auth or transport failure ends here instead.
	Status struct{ Type string }
	// error notifications are retry progress ("Reconnecting… 2/5") until
	// willRetry goes false.
	Error      struct{ Message string }
	WillRetry  bool
	RateLimits codexRateLimits
}

type codexRateLimits struct {
	PlanType  string
	Primary   *codexRateWindow
	Secondary *codexRateWindow
}

type codexRateWindow struct {
	UsedPercent        int   `json:"usedPercent"`
	WindowDurationMins int64 `json:"windowDurationMins"`
	ResetsAt           int64 `json:"resetsAt"`
}

// codexThought buffers the reasoning text already streamed for one item.
// strings.Builder keeps many small deltas linear instead of repeatedly copying
// the growing string.
type codexThought struct {
	streamed strings.Builder
	summary  bool
}

type codexThoughts map[string]*codexThought

// delta records one streamed reasoning fragment. Raw text is ignored once the
// item has emitted a human-readable summary.
func (t codexThoughts) delta(id, delta string, summary bool) bool {
	if delta == "" {
		return false
	}
	item := t[id]
	if item == nil {
		item = &codexThought{}
		t[id] = item
	}
	if summary {
		item.summary = true
	} else if item.summary {
		return false
	}
	item.streamed.WriteString(delta)
	return true
}

// complete emits only the part of body that did not already stream and releases
// the item's buffer. The same reasoning arrives again on item/completed.
func (t codexThoughts) complete(id, body string) string {
	body = strings.TrimSpace(body)
	prior := t[id]
	delete(t, id)
	if body == "" {
		return ""
	}
	if prior == nil || prior.streamed.Len() == 0 {
		return body
	}
	streamed := prior.streamed.String()
	if strings.HasPrefix(body, streamed) {
		return body[len(streamed):]
	}
	return ""
}

func (c *Codex) stream(r *codexRPC, thread, turn string, emit func(StreamEvent)) (string, []string, error) {
	if emit == nil {
		emit = func(StreamEvent) {}
	}
	turnIdle := c.TurnIdleTimeout
	if turnIdle <= 0 {
		turnIdle = defaultTurnIdleTimeout
	}
	var text strings.Builder
	var tools []string
	var lastItem string
	var first, total codexTokens
	var window, used int64
	var haveUsage, usageEmitted bool
	var lastErr string
	// Codex reports idle *before* turn/completed. Ending the turn on idle would
	// report a following failed or interrupted completion as success, so idle
	// only arms a watchdog that bounds a turn which never sends one.
	idleSeen := false
	var idleTimer *time.Timer
	defer func() {
		if idleTimer != nil {
			idleTimer.Stop()
		}
	}()

	// Every terminal path — success, failure, interruption and cancellation —
	// ends here, so usage is published exactly once whenever the turn reported
	// it. Codex reports idle before turn/completed, so neither signal may own it.
	defer func() {
		if !haveUsage || usageEmitted {
			return
		}
		usageEmitted = true
		emit(StreamEvent{Type: EventUsage, Usage: &UsageInfo{
			Provider: "codex", Final: true,
			InputTokens:       total.InputTokens - first.InputTokens,
			OutputTokens:      total.OutputTokens - first.OutputTokens,
			CachedReadTokens:  total.CachedInputTokens - first.CachedInputTokens,
			CachedWriteTokens: total.CacheWriteInputTokens - first.CacheWriteInputTokens,
			ThoughtTokens:     total.ReasoningOutputTokens - first.ReasoningOutputTokens,
			TotalTokens:       total.TotalTokens - first.TotalTokens,
			ContextUsed:       used, ContextSize: window,
		}})
	}()

	// thought tracks what already streamed for one reasoning item, so the
	// completed item can only add content that was never emitted. Codex sends
	// the same reasoning as deltas and again on item/completed.
	thoughts := make(codexThoughts, 4)
	// childThreads maps spawned sub-agent thread IDs to their display title so
	// their item notifications can stream as native subagent tool updates
	// instead of leaking into the parent turn.
	childThreads := make(map[string]string)
	recordChild := func(id, title string) {
		if id == "" {
			return
		}
		if prev, ok := childThreads[id]; ok && prev != "subagent" && title == "subagent" {
			return
		}
		childThreads[id] = title
	}

	finish := func() (string, []string, error) {
		return text.String(), tools, nil
	}

	write := func(id, delta string) {
		if delta == "" {
			return
		}
		if text.Len() > 0 && lastItem != id {
			delta = "\n\n" + delta
		}
		lastItem = id
		text.WriteString(delta)
		emit(StreamEvent{Type: EventTextDelta, Text: delta})
	}

	// Read in a dedicated pump so the select loop can enforce a turn idle
	// timeout even while the scanner blocks waiting for the next record.
	// Track pumpDone on codexRPC so r.close() always waits for the pipe reader
	// to exit before calling cmd.Wait() (exec.Cmd.StdoutPipe contract).
	frames := make(chan codexFrame)
	readErr := make(chan error, 1)
	stopPump := make(chan struct{})
	pumpDone := make(chan struct{})
	r.pumpStop = stopPump
	r.pumpDone = pumpDone
	defer r.stopPump()
	go func() {
		defer close(pumpDone)
		for {
			f, err := r.next()
			if err != nil {
				select {
				case readErr <- err:
				case <-stopPump:
				}
				return
			}
			select {
			case frames <- f:
			case <-stopPump:
				return
			}
		}
	}()

	idle := time.NewTimer(turnIdle)
	defer idle.Stop()

	for {
		select {
		case <-idle.C:
			r.closeStdin()
			_ = r.killGroup()
			return "", nil, fmt.Errorf("Codex turn idle for %s with no events", turnIdle)
		case err := <-readErr:
			// The watchdog (or the server) closed the stream after idle: the
			// streamed text is the answer unless a retryable error never cleared.
			if idleSeen && lastErr == "" {
				return finish()
			}
			if lastErr != "" {
				return "", nil, errors.New(lastErr)
			}
			return "", nil, err
		case f := <-frames:
			idle.Reset(turnIdle)
			switch f.Method {
			case "item/agentMessage/delta",
				"item/reasoning/summaryTextDelta",
				"item/reasoning/textDelta",
				"item/started", "item/completed",
				"thread/tokenUsage/updated",
				"thread/status/changed",
				"error",
				"turn/completed",
				"account/rateLimits/updated":
			default:
				continue
			}
			var u codexUpdate
			if err := json.Unmarshal(f.Params, &u); err != nil {
				return "", nil, err
			}
			if u.ThreadID != "" && u.ThreadID != thread {
				if childTitle, isChild := childThreads[u.ThreadID]; isChild {
					if f.Method == "item/started" || f.Method == "item/completed" {
						item := u.Item
						switch item.Type {
						case "commandExecution", "fileChange", "mcpToolCall", "webSearch":
							var summary string
							switch item.Type {
							case "commandExecution":
								summary = item.Command
							case "fileChange":
								summary = "Edit files"
							case "mcpToolCall":
								summary = item.Tool
							case "webSearch":
								summary = "Web search"
							}
							summary = truncate(oneLine(summary), codexToolSummaryMax)
							status := "running"
							if f.Method == "item/completed" {
								status = firstNonEmpty(item.Status, "completed")
							}
							emit(StreamEvent{
								Type:     EventSubagent,
								Native:   true,
								ToolID:   u.ThreadID,
								ToolName: childTitle,
								Status:   "running",
								Summary:  truncate(oneLine(item.Type+": "+summary), codexSubagentMax),
								SubagentTool: &SubagentToolUpdate{
									ID:      item.ID,
									Name:    item.Type,
									Status:  status,
									Summary: summary,
								},
							})
						}
					}
				}
				// Child notifications are surfaced only above; everything else
				// for a child thread (and all foreign threads) must not touch the
				// parent turn's text, tools, errors or completion state.
				continue
			}
			if u.TurnID != "" && u.TurnID != turn {
				continue
			}

			switch f.Method {
			case "item/agentMessage/delta":
				// Content means the retry succeeded; a stale "Reconnecting..." must
				// not fail the turn when the thread later reports idle.
				lastErr = ""
				write(u.ItemID, u.Delta)
			case "item/reasoning/summaryTextDelta":
				lastErr = ""
				if thoughts.delta(u.ItemID, u.Delta, true) {
					emit(StreamEvent{Type: EventThought, Text: u.Delta})
				}
			case "item/reasoning/textDelta":
				// Raw chain-of-thought is only a fallback: models that expose a
				// summary also emit it as summaryTextDelta, and showing both would
				// duplicate the thought.
				lastErr = ""
				if thoughts.delta(u.ItemID, u.Delta, false) {
					emit(StreamEvent{Type: EventThought, Text: u.Delta})
				}
			case "item/started", "item/completed":
				// An item frame is forward progress after a retryable error.
				lastErr = ""
				item := u.Item
				switch item.Type {
				case "agentMessage":
					if f.Method == "item/completed" && lastItem != item.ID {
						write(item.ID, item.Text)
					}
				case "reasoning":
					if f.Method == "item/completed" {
						body := strings.Join(codexStrings(item.Summary), "\n\n")
						if strings.TrimSpace(body) == "" {
							body = strings.Join(codexStrings(item.Content), "\n\n")
						}
						// Deltas normally carry the whole body already; emit only
						// the tail if the completed item turns out longer. The
						// buffer is released whether or not anything remains.
						if rest := thoughts.complete(item.ID, body); rest != "" {
							emit(StreamEvent{Type: EventThought, Text: rest})
						}
					}
				case "collabAgentToolCall":
					// One call can address several agents; an agent's thread id is
					// the stable identity across the calls that drive it, so each
					// agent gets its own card.
					agentIDs := make([]string, 0, len(item.ReceiverThreadIDs))
					for _, id := range item.ReceiverThreadIDs {
						if id != "" {
							agentIDs = append(agentIDs, id)
						}
					}
					if len(agentIDs) == 0 {
						agentIDs = []string{item.ID}
					}
					title := firstNonEmpty(item.AgentPath, "subagent")
					for _, id := range item.ReceiverThreadIDs {
						recordChild(id, title)
					}
					for _, agentID := range agentIDs {
						status := codexCollabStatus(item.Status)
						summary := item.Prompt
						if state, ok := item.AgentsStates[agentID]; ok {
							if state.Status != "" {
								status = codexCollabStatus(state.Status)
							}
							summary = firstNonEmpty(state.Message, item.Prompt)
						}
						emit(StreamEvent{
							Type:     EventSubagent,
							Native:   true,
							ToolID:   agentID,
							ToolName: title,
							Status:   status,
							Summary:  truncate(oneLine(summary), codexSubagentMax),
						})
					}
				case "subAgentActivity":
					// Summary ends up as the mirror thread's assistant message, so
					// it must carry the prompt (if any), never the raw thread UUID.
					title := firstNonEmpty(item.AgentPath, "subagent")
					recordChild(item.AgentThreadID, title)
					emit(StreamEvent{
						Type:     EventSubagent,
						Native:   true,
						ToolID:   firstNonEmpty(item.AgentThreadID, item.ID),
						ToolName: title,
						Status:   codexActivityStatus(item.Kind),
						Summary:  truncate(oneLine(item.Prompt), codexSubagentMax),
					})
				case "commandExecution", "fileChange", "mcpToolCall", "webSearch":
					var summary string
					switch item.Type {
					case "commandExecution":
						summary = item.Command
					case "fileChange":
						summary = "Edit files"
					case "mcpToolCall":
						summary = item.Tool
					case "webSearch":
						summary = "Web search"
					}
					summary = truncate(oneLine(summary), codexToolSummaryMax)
					e := StreamEvent{Type: EventToolStart, ToolID: item.ID, ToolName: item.Type, Summary: summary, Status: "running"}
					if f.Method == "item/completed" {
						e.Type = EventToolEnd
						e.Status = firstNonEmpty(item.Status, "completed")
						tools = append(tools, summary)
					}
					emit(e)
				}
			case "thread/tokenUsage/updated":
				usage := u.TokenUsage
				if !haveUsage {
					t, l := usage.Total, usage.Last
					first = codexTokens{
						InputTokens:           t.InputTokens - l.InputTokens,
						OutputTokens:          t.OutputTokens - l.OutputTokens,
						CachedInputTokens:     t.CachedInputTokens - l.CachedInputTokens,
						CacheWriteInputTokens: t.CacheWriteInputTokens - l.CacheWriteInputTokens,
						ReasoningOutputTokens: t.ReasoningOutputTokens - l.ReasoningOutputTokens,
						TotalTokens:           t.TotalTokens - l.TotalTokens,
					}
					haveUsage = true
				}
				total = usage.Total
				window = usage.ModelContextWindow
				used = usage.Last.TotalTokens
			case "account/rateLimits/updated":
				c.cacheQuota(codexQuotaFromSnapshot(u.RateLimits.PlanType, u.RateLimits.Primary, u.RateLimits.Secondary))
			case "error":
				if msg := strings.TrimSpace(u.Error.Message); msg != "" {
					lastErr = msg
				}
				if !u.WillRetry {
					if lastErr == "" {
						lastErr = "Codex reported an unrecoverable error"
					}
					return "", nil, errors.New(lastErr)
				}
			case "thread/status/changed":
				switch u.Status.Type {
				case "systemError":
					// The process stays alive after a fatal turn: waiting for a
					// turn/completed that will never arrive would hang the turn.
					return "", nil, fmt.Errorf("Codex turn failed: %s", firstNonEmpty(lastErr, "system error"))
				case "idle":
					if !idleSeen {
						idleSeen = true
						// turn/completed follows within milliseconds; this only fires
						// for a turn that will never send one, closing stdin so the
						// read loop cannot block forever.
						idleTimer = time.AfterFunc(codexIdleSettle, r.closeStdin)
					}
				}
			case "turn/completed":
				if u.Turn.ID != turn {
					continue
				}
				if u.Turn.Status == "interrupted" {
					return "", nil, context.Canceled
				}
				if u.Turn.Status != "completed" {
					return "", nil, fmt.Errorf("Codex turn %s: %s", u.Turn.Status, firstNonEmpty(u.Turn.Error.Message, lastErr))
				}
				if text.Len() == 0 {
					// No deltas (a resumed or replayed turn): the completed items are
					// authoritative.
					var parts []string
					for _, item := range u.Turn.Items {
						if item.Type == "agentMessage" && strings.TrimSpace(item.Text) != "" {
							parts = append(parts, item.Text)
						}
					}
					joined := strings.Join(parts, "\n\n")
					text.WriteString(joined)
					if joined != "" {
						emit(StreamEvent{Type: EventTextDelta, Text: joined})
					}
				}
				return finish()
			}
		}
	}
}

// codexThreadMissing reports the one resume failure that is safe to recover
// from: the saved thread no longer exists on disk. Verified message from CLI
// 0.164.0 is "no rollout found for thread id <id>". Broader phrases such as
// "does not exist" also describe a bad working directory or a malformed id and
// must surface instead of silently starting a fresh thread.
func codexThreadMissing(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "no rollout found for thread id")
}

// codexStrings decodes a JSON string array, tolerating the object arrays that
// userMessage content uses.
func codexStrings(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func codexCollabStatus(status string) string {
	switch status {
	case "completed":
		return "done"
	case "failed", "errored", "notFound":
		return "error"
	case "interrupted", "shutdown":
		return "cancelled"
	}
	return "running"
}

func codexActivityStatus(kind string) string {
	switch kind {
	case "completed":
		return "done"
	case "interrupted":
		return "cancelled"
	}
	return "running"
}

// cachedQuota returns a fresh successful snapshot or a negative-cache result
// without spawning a process.
func (c *Codex) cachedQuota(now time.Time) (*QuotaInfo, error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.quota != nil && now.Sub(c.quotaAt) < codexQuotaTTL {
		return cloneQuotaInfo(c.quota), nil, true
	}
	if !c.quotaNegUntil.IsZero() && now.Before(c.quotaNegUntil) {
		if c.quota != nil {
			// During an outage keep serving the last good snapshot.
			return cloneQuotaInfo(c.quota), nil, true
		}
		return nil, c.quotaNegErr, true
	}
	return nil, nil, false
}

func (c *Codex) markQuotaNegative(err error) {
	c.mu.Lock()
	c.quotaNegUntil = time.Now().Add(codexQuotaTTL)
	c.quotaNegErr = err
	c.mu.Unlock()
}

// Quota reports the ChatGPT rate-limit windows. A turn already streams this
// snapshot, so the drawer usually answers from cache instead of spawning a
// process. Concurrent callers share one probe, and failures are negative-cached
// for codexQuotaTTL so a broken CLI is not respawned on every poll.
func (c *Codex) Quota(ctx context.Context) (*QuotaInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if quota, err, ok := c.cachedQuota(time.Now()); ok {
		return quota, err
	}
	c.quotaFetchMu.Lock()
	defer c.quotaFetchMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if quota, err, ok := c.cachedQuota(time.Now()); ok {
		return quota, err
	}

	r, err := c.open(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		c.markQuotaNegative(err)
		return nil, err
	}
	defer r.close()
	var out struct {
		RateLimits          codexRateLimits            `json:"rateLimits"`
		RateLimitsByLimitID map[string]codexRateLimits `json:"rateLimitsByLimitId"`
	}
	if err := r.call("account/rateLimits/read", codexParams{}, &out); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		c.markQuotaNegative(err)
		return nil, err
	}
	plan, primary, secondary := out.RateLimits.PlanType, out.RateLimits.Primary, out.RateLimits.Secondary
	if primary == nil && secondary == nil {
		// Map iteration is random, so the reported window would flip between
		// requests. Prefer the default "codex" bucket, then sorted keys.
		if preferred, ok := out.RateLimitsByLimitID["codex"]; ok && (preferred.Primary != nil || preferred.Secondary != nil) {
			plan, primary, secondary = preferred.PlanType, preferred.Primary, preferred.Secondary
		} else {
			keys := make([]string, 0, len(out.RateLimitsByLimitID))
			for key := range out.RateLimitsByLimitID {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			for _, key := range keys {
				limits := out.RateLimitsByLimitID[key]
				if limits.Primary != nil || limits.Secondary != nil {
					plan, primary, secondary = limits.PlanType, limits.Primary, limits.Secondary
					break
				}
			}
		}
	}
	quota := codexQuotaFromSnapshot(plan, primary, secondary)
	if quota == nil {
		// Signed out or no rate-limit windows is not a missing model catalog;
		// cache the negative result so polls stay cheap and degrade cleanly.
		c.markQuotaNegative(nil)
		return nil, nil
	}
	c.cacheQuota(quota)
	return cloneQuotaInfo(quota), nil
}

func codexQuotaFromSnapshot(plan string, primary, secondary *codexRateWindow) *QuotaInfo {
	if primary == nil && secondary == nil {
		return nil
	}
	quota := &QuotaInfo{Provider: "codex", Plan: plan, Source: "live", FetchedAt: time.Now().UnixMilli()}
	add := func(window *codexRateWindow) {
		if window == nil {
			return
		}
		used := float64(window.UsedPercent)
		windowMs := int64(0)
		if window.ResetsAt > 0 {
			// Codex reports unix seconds; the UI compares against Date.now().
			windowMs = window.ResetsAt * 1000
		}
		quota.Windows = append(quota.Windows, quotaWindowFromPercent(codexWindowLabel(window.WindowDurationMins), used, used >= 100, windowMs))
	}
	add(primary)
	add(secondary)
	return quota
}

func codexWindowLabel(minutes int64) string {
	switch {
	case minutes <= 0:
		return "Rolling"
	case minutes%1440 == 0:
		return fmt.Sprintf("%dd", minutes/1440)
	case minutes%60 == 0:
		return fmt.Sprintf("%dh", minutes/60)
	default:
		return fmt.Sprintf("%dm", minutes)
	}
}

func (c *Codex) cacheQuota(quota *QuotaInfo) {
	if quota == nil {
		return
	}
	c.mu.Lock()
	c.quota = quota
	c.quotaAt = time.Now()
	c.quotaNegUntil = time.Time{}
	c.quotaNegErr = nil
	c.mu.Unlock()
}
