package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// partKey identifies one assistant text part. OpenCode may stream several
// parts per message and their deltas interleave, so text is accumulated per
// part and joined in first-seen order.
type partKey struct {
	message string
	ordinal int
}

// openCodeStreamState accumulates the display state of one OpenCode session
// stream. Send (a driven turn) and WatchSession (a mirrored child session) both
// use it, so the wire is translated identically in both paths.
type openCodeStreamState struct {
	parts          map[partKey]*strings.Builder
	order          []partKey
	summaries      []string
	startSummaries map[string]string
	toolNames      map[string]string
}

func newOpenCodeStreamState() *openCodeStreamState {
	return &openCodeStreamState{
		parts:          make(map[partKey]*strings.Builder),
		startSummaries: make(map[string]string),
		toolNames:      make(map[string]string),
	}
}

func (st *openCodeStreamState) builder(key partKey) *strings.Builder {
	if st.parts == nil {
		st.parts = make(map[partKey]*strings.Builder)
	}
	if b, ok := st.parts[key]; ok {
		return b
	}
	st.order = append(st.order, key)
	b := &strings.Builder{}
	st.parts[key] = b
	return b
}

func (st *openCodeStreamState) appendPart(key partKey, delta string) {
	st.builder(key).WriteString(delta)
}

func (st *openCodeStreamState) setPart(key partKey, text string) {
	b := st.builder(key)
	b.Reset()
	b.WriteString(text)
}

func (st *openCodeStreamState) part(key partKey) (string, bool) {
	b, ok := st.parts[key]
	if !ok {
		return "", false
	}
	return b.String(), true
}

func (st *openCodeStreamState) joinParts() string {
	var b strings.Builder
	for _, key := range st.order {
		b.WriteString(st.parts[key].String())
	}
	return b.String()
}

// createSession creates a fresh OpenCode session scoped to cwd.
func (o *OpenCodeProvider) createSession(ctx context.Context, cwd string) (string, error) {
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	body := map[string]any{
		"title":    "acp-connector",
		"location": map[string]string{"directory": cwd},
	}
	if err := o.request(ctx, http.MethodPost, "/api/session", body, &created); err != nil {
		return "", err
	}
	if created.Data.ID == "" {
		return "", errors.New("opencode: session create returned no id")
	}
	return created.Data.ID, nil
}

// selectModel switches the session's model. A blank model leaves the default.
func (o *OpenCodeProvider) selectModel(ctx context.Context, sessionID, model string) error {
	if model == "" {
		return nil
	}
	providerID, modelID, err := splitModelRef(model)
	if err != nil {
		return err
	}
	body := map[string]any{
		"model": map[string]string{"providerID": providerID, "id": modelID},
	}
	return o.request(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/model", body, nil)
}

// Send creates/selects a session, streams the turn's SSE events, and returns
// when the turn reaches a terminal execution event.
func (o *OpenCodeProvider) Send(ctx context.Context, p SendParams, emit func(StreamEvent)) (string, string, []string, error) {
	o.mu.Lock()
	closed := o.closed
	o.mu.Unlock()
	if closed {
		return p.SessionID, "", nil, errProviderClosed
	}
	if err := o.start(ctx); err != nil {
		return "", "", nil, err
	}

	reusedSession := p.SessionID != ""
	sessionID := p.SessionID
	createdNew := sessionID == ""
	if createdNew {
		id, err := o.createSession(ctx, p.CWD)
		if err != nil {
			return "", "", nil, err
		}
		sessionID = id
	}

	// A saved session can vanish between turns (server restart, deleted
	// session). Recover lazily: the local transcript prefix is re-injected
	// only after a verified 404 so healthy turns never pay for the query.
	promptText := p.Prompt
	recoveryAttempted := false
	recoverLostSession := func() (string, error) {
		recoveryAttempted = true
		if p.RecoverContext != nil {
			recovered, err := p.RecoverContext()
			if err != nil {
				return "", fmt.Errorf("opencode: rebuild context: %w", err)
			}
			if recovered != "" {
				promptText = recovered + promptText
			}
		}
		newID, err := o.createSession(ctx, p.CWD)
		if err != nil {
			return "", err
		}
		if err := o.selectModel(ctx, newID, p.Model); err != nil {
			return newID, err
		}
		return newID, nil
	}

	if err := o.selectModel(ctx, sessionID, p.Model); err != nil {
		if !reusedSession || !isOpenCodeNotFound(err) {
			return sessionID, "", nil, err
		}
		newID, recoverErr := recoverLostSession()
		if newID != "" {
			sessionID = newID
		}
		if recoverErr != nil {
			return sessionID, "", nil, recoverErr
		}
		createdNew = true
	}

	// Remember the newest idle record before prompting. If the stream drops and
	// a terminal event is lost, a *different* idle record proves this turn
	// finished, while the previous turn's idle record would be a false positive.
	// A brand-new session has no previous turn, so skip the extra HTTP request.
	baselineIdle := ""
	if !createdNew {
		baselineIdle = o.latestIdleMessageID(ctx, sessionID)
	}

	// Subscribe before prompting so no delta can be missed, and wait (bounded)
	// for the shared SSE stream to be live so early events are not lost to a
	// connection that has not been established yet.
	events, unsubscribe := o.subscribe(sessionID)
	defer func() {
		if unsubscribe != nil {
			unsubscribe()
		}
	}()
	// activeForms are the Form API prompts this turn is still waiting on. They
	// are forgotten (and dismissed in the UI) when the turn ends for any reason.
	activeForms := make(map[string]struct{})
	defer o.cleanupActiveForms(p.ThreadID, activeForms, emit)
	if !o.waitForConnect(ctx, o.connectBound()) {
		// Prompting blind would lose every delta and the terminal event, and
		// the turn would sit until the idle reconcile minutes later.
		if err := ctx.Err(); err != nil {
			return sessionID, "", nil, err
		}
		return sessionID, "", nil, errOpenCodeStreamDown
	}

	prompt := map[string]any{"text": promptText}
	if len(p.Attachments) > 0 {
		// OpenCode v2 PromptInput.FileAttachment: each file is a data URI plus a
		// display name. `files` must be omitted entirely when empty
		// (additionalProperties: false rejects an unknown key).
		files := make([]map[string]string, 0, len(p.Attachments))
		for _, att := range p.Attachments {
			uri, err := attachmentDataURL(att)
			if err != nil {
				return sessionID, "", nil, err
			}
			files = append(files, map[string]string{"uri": uri, "name": att.Name})
		}
		prompt["files"] = files
	}
	promptedAt := time.Now().UnixMilli()
	err := o.request(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/prompt", prompt, nil)
	if err != nil && reusedSession && !recoveryAttempted && isOpenCodeNotFound(err) {
		newID, recoverErr := recoverLostSession()
		if newID != "" {
			sessionID = newID
		}
		if recoverErr != nil {
			return sessionID, "", nil, recoverErr
		}
		// The old session is gone; mirror the fresh session's events instead.
		// A brand-new session has no prior idle record, so drop the baseline.
		if unsubscribe != nil {
			unsubscribe()
			unsubscribe = nil
		}
		events, unsubscribe = o.subscribe(sessionID)
		baselineIdle = ""
		prompt["text"] = promptText
		promptedAt = time.Now().UnixMilli()
		err = o.request(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/prompt", prompt, nil)
	}
	if err != nil {
		if ctx.Err() != nil {
			// The prompt may have been queued before the context was
			// cancelled; stop the run instead of leaking it.
			o.cancelBounded(sessionID)
		}
		return sessionID, "", nil, err
	}

	st := newOpenCodeStreamState()

	turnStarted := time.Now()
	idle := time.NewTimer(o.turnIdle)
	defer idle.Stop()

	finishReconciled := func(outcome string) (string, string, []string, error) {
		// The orchestrator publishes the one terminal error for a failed
		// Send; emitting a second error here would violate the one-terminal
		// invariant.
		return sessionID, st.joinParts(), st.summaries, openCodeOutcomeError(outcome)
	}

	for {
		select {
		case <-ctx.Done():
			o.cancelBounded(sessionID)
			// Wait for the run's terminal event before releasing the session:
			// the next turn subscribes to the same session and would otherwise
			// inherit this run's tail (terminal frame included).
			o.drainUntilTerminal(events, o.cancelDrain)
			return sessionID, st.joinParts(), st.summaries, ctx.Err()
		case <-o.closedCh:
			// Shutdown: do not leave the run executing on the OpenCode server.
			o.cancelBounded(sessionID)
			return sessionID, st.joinParts(), st.summaries, errProviderClosed
		case <-idle.C:
			// The terminal execution event was lost (or the server died
			// silently). Reconcile against the persisted turn before giving up:
			// a completed turn must not be reported as an idle failure, and a
			// still-running one must be stopped instead of wedging the thread.
			outcome, toolActive, ok := o.reconcileOutcome(ctx, sessionID, baselineIdle, promptedAt)
			if ok {
				return finishReconciled(outcome)
			}
			if len(activeForms) > 0 {
				// The turn is legitimately waiting on the user. Keep waiting
				// instead of falsely aborting it and dismissing the prompt.
				idle.Reset(o.turnIdle)
				continue
			}
			if (toolActive || o.sessionRunning(ctx, sessionID)) && time.Since(turnStarted) < openCodeTurnSilentCap {
				// Silent but demonstrably alive: a long tool or a model still
				// reasoning. Keep waiting; only a turn past the cap is a wedge.
				idle.Reset(o.turnIdle)
				continue
			}
			o.cancelBounded(sessionID)
			// As on ctx.Done: the next turn must not inherit this run's
			// terminal frame.
			o.drainUntilTerminal(events, o.cancelDrain)
			return sessionID, st.joinParts(), st.summaries,
				fmt.Errorf("opencode: turn idle for %s with no events", o.turnIdle)
		case ev := <-events:
			if ev.Type == eventReconnected {
				outcome, toolActive, ok := o.reconcileOutcome(ctx, sessionID, baselineIdle, promptedAt)
				if ok {
					return finishReconciled(outcome)
				}
				// Events emitted while the stream was down are lost. A pending
				// form is exactly such an event, so recover it from the API.
				o.recoverPendingForms(ctx, sessionID, p.ThreadID, activeForms, emit)
				// Child session announcements are lost the same way; re-read
				// them from the session list.
				o.announceChildren(ctx, sessionID, p.ThreadID, emit)
				if toolActive {
					// Do not charge the disconnected window to the idle timer.
					idle.Reset(o.turnIdle)
				}
				continue
			}
			idle.Reset(o.turnIdle)
			done, err := o.translate(ev, st, sessionID, p.ThreadID, p.Model, activeForms, emit)
			if done {
				return sessionID, st.joinParts(), st.summaries, err
			}
		}
	}
}

// translate folds one OpenCode SSE event into st and emits the normalized
// provider events. done reports a terminal execution event; err is set for a
// failed or interrupted one. sessionID is the session this stream belongs to,
// threadID the acp-connector thread it feeds.
func (o *OpenCodeProvider) translate(ev openCodeEvent, st *openCodeStreamState, sessionID, threadID, model string, activeForms map[string]struct{}, emit func(StreamEvent)) (done bool, err error) {
	var data openCodeEventData
	if ev.decoded != nil {
		// Shallow copy of the shared decode: nested pointers and raw
		// messages are only read below.
		data = *ev.decoded
	} else if len(ev.Data) > 0 {
		if decodeErr := json.Unmarshal(ev.Data, &data); decodeErr != nil && !isOpenCodeTerminal(ev.Type) && !strings.HasPrefix(ev.Type, "form.") {
			// Optional-field decode errors may not drop a terminal or form
			// event; only skip non-terminal noise.
			return false, nil
		}
	}
	switch ev.Type {
	case "session.created":
		// A subagent runs as its own child session. Announce it to the turn
		// that spawned it so the orchestrator can mirror it as a thread.
		if data.ParentID == sessionID && data.SessionID != "" {
			emit(StreamEvent{
				Type:           EventChildSession,
				ThreadID:       threadID,
				ChildSessionID: data.SessionID,
				ToolName:       data.Title,
			})
		}
	case "form.created":
		form := data.Form
		if form == nil || form.ID == "" {
			return false, nil
		}
		if form.SessionID == "" {
			form.SessionID = sessionID
		}
		o.registerPendingForm(threadID, form, activeForms, emit)
	case "form.replied", "form.cancelled":
		id := data.ID
		if id == "" {
			return false, nil
		}
		o.forgetPendingForm(id)
		delete(activeForms, id)
		emit(StreamEvent{Type: EventQuestionResolved, ThreadID: threadID, ToolID: id})
	case "session.text.delta":
		key := partKey{data.AssistantMessageID, data.Ordinal}
		st.appendPart(key, data.Delta)
		emit(StreamEvent{Type: EventTextDelta, ThreadID: threadID, Text: data.Delta})
	case "session.text.ended":
		key := partKey{data.AssistantMessageID, data.Ordinal}
		prev, ok := st.part(key)
		if !ok {
			st.setPart(key, data.Text)
			if data.Text != "" {
				emit(StreamEvent{Type: EventTextDelta, ThreadID: threadID, Text: data.Text})
			}
		} else if strings.HasPrefix(data.Text, prev) {
			if rest := data.Text[len(prev):]; rest != "" {
				st.setPart(key, data.Text)
				emit(StreamEvent{Type: EventTextDelta, ThreadID: threadID, Text: rest})
			}
		} else if data.Text != "" {
			st.setPart(key, data.Text)
		}
	case "session.reasoning.delta":
		emit(StreamEvent{Type: EventThought, ThreadID: threadID, Text: data.Delta})
	case "session.tool.called":
		toolName := openCodeToolName(data.Name, data.Input)
		summary := summarizeToolInput(data.Input)
		st.toolNames[data.ID] = toolName
		st.startSummaries[data.ID] = summary
		emit(StreamEvent{
			Type:     EventToolStart,
			ThreadID: threadID,
			ToolID:   data.ID,
			ToolName: toolName,
			Summary:  summary,
		})
	case "session.tool.success", "session.tool.failed":
		toolName := st.toolNames[data.ID]
		if toolName == "" {
			toolName = openCodeToolName(data.Name, data.Input)
		}
		status := "completed"
		if ev.Type == "session.tool.failed" {
			status = "failed"
		}
		output := firstContentText(data.Content)
		emit(StreamEvent{
			Type:     EventToolEnd,
			ThreadID: threadID,
			ToolID:   data.ID,
			ToolName: toolName,
			Status:   status,
			Summary:  truncateLine(output, 200),
		})
		line := toolCompletionLine(st.startSummaries[data.ID], output)
		st.summaries = append(st.summaries, truncate(toolName+": "+line, 200))
	case "session.step.ended":
		if data.Tokens != nil || data.Cost > 0 {
			var inTok, outTok, reasonTok, cacheRead, cacheWrite int64
			if data.Tokens != nil {
				inTok = data.Tokens.Input
				outTok = data.Tokens.Output
				reasonTok = data.Tokens.Reasoning
				cacheRead = data.Tokens.Cache.Read
				cacheWrite = data.Tokens.Cache.Write
			}
			total := inTok + outTok + reasonTok
			emit(StreamEvent{
				Type:     EventUsage,
				ThreadID: threadID,
				Usage: &UsageInfo{
					Provider:          "opencode",
					Model:             model,
					InputTokens:       inTok,
					OutputTokens:      outTok,
					CachedReadTokens:  cacheRead,
					CachedWriteTokens: cacheWrite,
					ThoughtTokens:     reasonTok,
					TotalTokens:       total,
					ContextUsed:       inTok + cacheRead,
					CostUSD:           data.Cost,
					Final:             true,
				},
			})
		}
	case "session.execution.succeeded":
		return true, nil
	case "session.execution.interrupted":
		// A cancelled run must not be saved as a complete turn.
		return true, fmt.Errorf("opencode: %w", context.Canceled)
	case "session.execution.failed":
		msg := firstNonEmpty(openCodeErrorText(data.Error), data.Reason)
		if msg == "" {
			msg = "execution failed"
		}
		return true, fmt.Errorf("opencode: execution failed: %s", msg)
	}
	return false, nil
}

// announceChildren reports every existing child session of sessionID. A
// reconnect can drop the session.created events of children spawned while the
// stream was down, so the parent re-discovers them from the session list. The
// orchestrator ignores announcements it already mirrored.
func (o *OpenCodeProvider) announceChildren(ctx context.Context, sessionID, threadID string, emit func(StreamEvent)) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var payload struct {
		Data []struct {
			ID       string `json:"id"`
			ParentID string `json:"parentID"`
			Title    string `json:"title"`
		} `json:"data"`
	}
	if err := o.request(reqCtx, http.MethodGet, "/api/session", nil, &payload); err != nil {
		return
	}
	for _, session := range payload.Data {
		if session.ID == "" || session.ParentID != sessionID {
			continue
		}
		emit(StreamEvent{
			Type:           EventChildSession,
			ThreadID:       threadID,
			ChildSessionID: session.ID,
			ToolName:       session.Title,
		})
	}
}

// WatchSession mirrors an existing OpenCode session without prompting it. The
// orchestrator uses it to present a subagent's child session as a normal
// delegated thread: live deltas and tools stream into the child hub while the
// parent turn keeps running. It returns when the session reaches a terminal
// execution event.
func (o *OpenCodeProvider) WatchSession(ctx context.Context, sessionID, threadID, model string, emit func(StreamEvent)) (string, []string, error) {
	o.mu.Lock()
	closed := o.closed
	o.mu.Unlock()
	if closed {
		return "", nil, errProviderClosed
	}
	if strings.TrimSpace(sessionID) == "" {
		return "", nil, errors.New("opencode: watch requires a session id")
	}
	if err := o.start(ctx); err != nil {
		return "", nil, err
	}
	events, unsubscribe := o.subscribe(sessionID)
	defer unsubscribe()
	o.waitForConnect(ctx, openCodeConnectWait)

	st := newOpenCodeStreamState()
	activeForms := make(map[string]struct{})
	defer o.cleanupActiveForms(threadID, activeForms, emit)

	// A child session runs exactly one prompt, so an idle record that already
	// exists means it finished before this watch subscribed.
	baselineIdle := o.latestIdleMessageID(ctx, sessionID)
	if baselineIdle != "" {
		return o.reconcileFinishedTranscript(ctx, sessionID)
	}

	idle := time.NewTimer(o.turnIdle)
	defer idle.Stop()
	watchStarted := time.Now()
	startedAt := watchStarted.UnixMilli()
	for {
		select {
		case <-ctx.Done():
			return st.joinParts(), st.summaries, ctx.Err()
		case <-o.closedCh:
			return st.joinParts(), st.summaries, errProviderClosed
		case <-idle.C:
			// The terminal event can be lost with the SSE connection. Reconcile
			// against the persisted session before declaring the watch wedged.
			outcome, toolActive, ok := o.reconcileOutcome(ctx, sessionID, baselineIdle, startedAt)
			if ok {
				return st.joinParts(), st.summaries, openCodeOutcomeError(outcome)
			}
			if len(activeForms) > 0 {
				// Waiting on the user is legitimate; never time it out.
				idle.Reset(o.turnIdle)
				continue
			}
			if (toolActive || o.sessionRunning(ctx, sessionID)) && time.Since(watchStarted) < openCodeTurnSilentCap {
				idle.Reset(o.turnIdle)
				continue
			}
			return st.joinParts(), st.summaries,
				fmt.Errorf("opencode: child session idle for %s with no events", o.turnIdle)
		case ev := <-events:
			if ev.Type == eventReconnected {
				outcome, toolActive, ok := o.reconcileOutcome(ctx, sessionID, baselineIdle, startedAt)
				if ok {
					return st.joinParts(), st.summaries, openCodeOutcomeError(outcome)
				}
				o.recoverPendingForms(ctx, sessionID, threadID, activeForms, emit)
				o.announceChildren(ctx, sessionID, threadID, emit)
				if toolActive {
					idle.Reset(o.turnIdle)
				}
				continue
			}
			idle.Reset(o.turnIdle)
			done, err := o.translate(ev, st, sessionID, threadID, model, activeForms, emit)
			if done {
				return st.joinParts(), st.summaries, err
			}
		}
	}
}

// Cancel aborts the active run in the server process that owns it.
func (o *OpenCodeProvider) Cancel(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	return o.request(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, nil)
}

// openCodeConnectWait bounds how long a turn waits for the shared SSE stream
// before failing with errOpenCodeStreamDown.
const openCodeConnectWait = 5 * time.Second

func (o *OpenCodeProvider) connectBound() time.Duration {
	if o.connectTimeout > 0 {
		return o.connectTimeout
	}
	return openCodeConnectWait
}

// maxSSEEventBytes caps one multi-line SSE payload so a broken server cannot
// grow the frame builder without bound.
const maxSSEEventBytes = 8 * 1024 * 1024

// cancelBounded stops a run without letting a wedged server hold the turn
// forever: Cancel is always called with a deadline, never context.Background().
func (o *OpenCodeProvider) cancelBounded(sessionID string) {
	if sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = o.Cancel(ctx, sessionID)
}

// drainUntilTerminal consumes this session's events until the run reports a
// terminal execution event. A cancelled Send must not return before then: the
// next turn subscribes to the same session and would otherwise mistake this
// run's terminal frame for its own. Bounded so a silent server cannot wedge the
// turn.
func (o *OpenCodeProvider) drainUntilTerminal(events <-chan openCodeEvent, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-events:
			if isOpenCodeTerminal(ev.Type) {
				return
			}
		case <-timer.C:
			return
		case <-o.closedCh:
			return
		}
	}
}

// isOpenCodeTerminal reports whether an event type ends a turn.
func isOpenCodeTerminal(typ string) bool {
	switch typ {
	case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
		return true
	default:
		return false
	}
}

// openCodeOutcomeError maps a reconciled session outcome to Send's error.
func openCodeOutcomeError(outcome string) error {
	switch outcome {
	case "succeeded":
		return nil
	case "interrupted", "cancelled":
		return fmt.Errorf("opencode: %w", context.Canceled)
	default:
		return fmt.Errorf("opencode: execution %s", outcome)
	}
}
