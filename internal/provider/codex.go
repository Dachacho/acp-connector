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

	// quota caches the rate-limit snapshot reported during a turn, so the
	// usage drawer does not spawn a process for numbers we already saw.
	mu      sync.Mutex
	quota   *QuotaInfo
	quotaAt time.Time
}

const (
	// A cancelled turn is asked to stop and given this long to persist its
	// partial rollout before the process group is killed.
	codexInterruptGrace = 1200 * time.Millisecond
	codexQuotaTTL       = 30 * time.Second
	// Bound on how long an idle thread may wait for its terminal frame.
	codexIdleSettle     = 3 * time.Second
	codexToolSummaryMax = 500
	codexSubagentMax    = 280
)

func NewCodex(binary string) *Codex { return &Codex{binary: binary} }

func (*Codex) Name() string { return "codex" }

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
		if rpc.interrupt() {
			time.Sleep(codexInterruptGrace)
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

func (r *codexRPC) close() {
	// Close stdin first: the server sees EOF and can flush its session. Going
	// through cmd.Cancel here would write to the just-closed pipe and then sleep
	// through the interrupt grace period for no reason.
	r.closeStdin()
	// Give the server a chance to flush its session on EOF before the group is
	// killed; the timer is stopped once Wait returns.
	timer := time.AfterFunc(2*time.Second, func() { _ = r.killGroup() })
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

func (c *Codex) Models(ctx context.Context, _ string) ([]ModelInfo, error) {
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

	params := codexParams{"cwd": p.CWD, "sandbox": "workspace-write", "approvalPolicy": "never", "modelProvider": "openai"}
	model, effort, _ := strings.Cut(p.Model, "#effort=")
	if model != "" && model != "default" {
		params["model"] = model
	}
	var session struct{ Thread struct{ ID string } }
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

	input := []codexParams{{"type": "text", "text": p.Prompt}}
	for _, a := range p.Attachments {
		input = append(input, codexParams{"type": "localImage", "path": a.Path})
	}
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
	r.setTarget(id, started.Turn.ID)

	text, tools, err := c.stream(r, id, started.Turn.ID, func(e StreamEvent) { e.ThreadID = p.ThreadID; emit(e) })
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return id, text, tools, err
}

type codexTokens struct {
	InputTokens, OutputTokens, CachedInputTokens, ReasoningOutputTokens, TotalTokens int64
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
	RateLimits struct {
		PlanType  string
		Primary   *codexRateWindow
		Secondary *codexRateWindow
	}
}

type codexRateWindow struct {
	UsedPercent        int   `json:"usedPercent"`
	WindowDurationMins int64 `json:"windowDurationMins"`
	ResetsAt           int64 `json:"resetsAt"`
}

func (c *Codex) stream(r *codexRPC, thread, turn string, emit func(StreamEvent)) (string, []string, error) {
	if emit == nil {
		emit = func(StreamEvent) {}
	}
	var text strings.Builder
	var tools []string
	var lastItem string
	var first, total codexTokens
	var window, used int64
	var haveUsage bool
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
	// summarySeen tracks reasoning items that already streamed a human-readable
	// summary, so the completed item's raw content is not duplicated.
	summarySeen := make(map[string]bool, 4)

	// finish emits the turn's usage exactly once. Codex reports idle before
	// turn/completed, so either terminal signal can be the one that ends the
	// turn and must produce identical events.
	finish := func() (string, []string, error) {
		if haveUsage {
			emit(StreamEvent{Type: EventUsage, Usage: &UsageInfo{
				Provider: "codex", Final: true,
				InputTokens:      total.InputTokens - first.InputTokens,
				OutputTokens:     total.OutputTokens - first.OutputTokens,
				CachedReadTokens: total.CachedInputTokens - first.CachedInputTokens,
				ThoughtTokens:    total.ReasoningOutputTokens - first.ReasoningOutputTokens,
				TotalTokens:      total.TotalTokens - first.TotalTokens,
				ContextUsed:      used, ContextSize: window,
			}})
		}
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

	for {
		f, err := r.read()
		if err != nil {
			// The watchdog (or the server) closed the stream after idle: the
			// streamed text is the answer unless a retryable error never cleared.
			if idleSeen && lastErr == "" {
				return finish()
			}
			if lastErr != "" {
				return "", nil, errors.New(lastErr)
			}
			return "", nil, err
		}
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
		if err = json.Unmarshal(f.Params, &u); err != nil {
			return "", nil, err
		}
		if u.ThreadID != "" && u.ThreadID != thread {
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
			if u.Delta != "" {
				summarySeen[u.ItemID] = true
				emit(StreamEvent{Type: EventThought, Text: u.Delta})
			}
		case "item/reasoning/textDelta":
			// Raw chain-of-thought is only a fallback: models that expose a
			// summary also emit it as summaryTextDelta, and showing both would
			// duplicate the thought.
			lastErr = ""
			if u.Delta != "" && !summarySeen[u.ItemID] {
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
				if f.Method == "item/completed" && !summarySeen[item.ID] {
					body := strings.TrimSpace(strings.Join(codexStrings(item.Summary), "\n\n"))
					if body == "" {
						body = strings.TrimSpace(strings.Join(codexStrings(item.Content), "\n\n"))
					}
					if body != "" {
						emit(StreamEvent{Type: EventThought, Text: body})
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
						ToolName: firstNonEmpty(item.AgentPath, "subagent"),
						Status:   status,
						Summary:  truncate(oneLine(summary), codexSubagentMax),
					})
				}
			case "subAgentActivity":
				// Summary ends up as the mirror thread's assistant message, so
				// it must carry the prompt (if any), never the raw thread UUID.
				emit(StreamEvent{
					Type:     EventSubagent,
					Native:   true,
					ToolID:   firstNonEmpty(item.AgentThreadID, item.ID),
					ToolName: firstNonEmpty(item.AgentPath, "subagent"),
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

// codexThreadMissing reports the one resume failure that is safe to recover
// from: the saved thread no longer exists on disk. Verified message from CLI
// 0.164.0 is "no rollout found for thread id <id>"; a malformed id reports
// "invalid session id", which must surface instead of being papered over.
func codexThreadMissing(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"no rollout found", "thread not found", "does not exist"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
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

// Quota reports the ChatGPT rate-limit windows. A turn already streams this
// snapshot, so the drawer usually answers from cache instead of spawning a
// process.
func (c *Codex) Quota(ctx context.Context) (*QuotaInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	cached, at := c.quota, c.quotaAt
	c.mu.Unlock()
	if cached != nil && time.Since(at) < codexQuotaTTL {
		cp := cloneQuotaInfo(cached)
		return cp, nil
	}

	r, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	defer r.close()
	var out struct {
		RateLimits struct {
			PlanType  string
			Primary   *codexRateWindow
			Secondary *codexRateWindow
		}
		RateLimitsByLimitID map[string]struct {
			PlanType  string
			Primary   *codexRateWindow
			Secondary *codexRateWindow
		} `json:"rateLimitsByLimitId"`
	}
	if err := r.call("account/rateLimits/read", codexParams{}, &out); err != nil {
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
		return nil, ErrNoModels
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
	c.mu.Unlock()
}
