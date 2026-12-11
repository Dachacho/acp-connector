package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	sseHeartbeat  = 15 * time.Second
	subagentLimit = 280
	summaryLimit  = 2000
)

// --- hub ----------------------------------------------------------------

// hub fans normalized StreamEvents out to SSE subscribers of one thread.
type hub struct {
	mu     sync.Mutex
	next   uint64
	subs   map[uint64]chan provider.StreamEvent
	closed bool
}

func newHub() *hub {
	return &hub{subs: make(map[uint64]chan provider.StreamEvent)}
}

func (h *hub) subscribe() (<-chan provider.StreamEvent, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	id := h.next
	ch := make(chan provider.StreamEvent, 128)
	if h.closed {
		close(ch)
		return ch, func() {}
	}
	h.subs[id] = ch
	return ch, func() {
		h.mu.Lock()
		if existing, ok := h.subs[id]; ok {
			delete(h.subs, id)
			close(existing)
		}
		h.mu.Unlock()
	}
}

func (h *hub) publish(event provider.StreamEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	for _, ch := range h.subs {
		select {
		case ch <- event:
		default: // slow SSE client: drop instead of stalling the turn
		}
	}
}

func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for id, ch := range h.subs {
		delete(h.subs, id)
		close(ch)
	}
}

// --- message turns ------------------------------------------------------

// ActiveTool is one tool call visible in an in-flight turn.
type ActiveTool struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Summary string `json:"summary,omitempty"`
}

// ActiveSubagent is one delegated child task visible in an in-flight turn.
type ActiveSubagent struct {
	TaskID        string `json:"taskId"`
	ChildThreadID string `json:"childThreadId,omitempty"`
	Title         string `json:"title,omitempty"`
	Status        string `json:"status"`
	Summary       string `json:"summary,omitempty"`
}

// ActiveTurnSnapshot is the in-memory state of a running turn. GET
// /api/threads/{id} serves it so a client that reconnects (or switches back
// from another thread, or reloads the page) can hydrate the exact in-flight
// stream without replaying SSE.
type ActiveTurnSnapshot struct {
	Text      string           `json:"text"`
	Thought   string           `json:"thought"`
	Tools     []ActiveTool     `json:"tools"`
	Subagents []ActiveSubagent `json:"subagents"`
	Provider  string           `json:"provider,omitempty"`
	Model     string           `json:"model,omitempty"`
	StartedAt int64            `json:"startedAt"`
}

type turnState struct {
	cancel context.CancelFunc

	mu   sync.Mutex
	snap ActiveTurnSnapshot
}

// snapshot returns a copy of the in-flight state, or nil when nothing started.
func (t *turnState) snapshot() *ActiveTurnSnapshot {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.snap.StartedAt == 0 {
		return nil
	}
	out := t.snap
	out.Tools = append([]ActiveTool(nil), t.snap.Tools...)
	out.Subagents = append([]ActiveSubagent(nil), t.snap.Subagents...)
	return &out
}

// observe folds one streamed event into the snapshot. It runs on the provider
// goroutine, so it stays cheap and never blocks on I/O.
func (t *turnState) observe(event provider.StreamEvent) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch event.Type {
	case provider.EventTextDelta:
		t.snap.Text += event.Text
	case provider.EventThought:
		t.snap.Thought += event.Text
	case provider.EventToolStart, provider.EventToolEnd:
		status := event.Status
		if status == "" {
			if event.Type == provider.EventToolStart {
				status = "running"
			} else {
				status = "done"
			}
		}
		updateActiveTool(&t.snap.Tools, ActiveTool{
			ID:      event.ToolID,
			Name:    event.ToolName,
			Status:  status,
			Summary: firstNonEmpty(event.Summary, event.Error, event.Text),
		})
	case provider.EventSubagent:
		updateActiveSubagent(&t.snap.Subagents, ActiveSubagent{
			TaskID:        firstNonEmpty(event.ToolID, event.ChildThreadID),
			ChildThreadID: event.ChildThreadID,
			Title:         event.ToolName,
			Status:        firstNonEmpty(event.Status, "running"),
			Summary:       truncateText(firstNonEmpty(event.Summary, event.Text, event.Error), subagentLimit),
		})
	}
}

func updateActiveTool(tools *[]ActiveTool, next ActiveTool) {
	if next.ID == "" && next.Name == "" {
		return
	}
	for i := range *tools {
		current := &(*tools)[i]
		if (next.ID != "" && current.ID == next.ID) ||
			(next.ID == "" && next.Name != "" && current.Name == next.Name) {
			if next.ID != "" {
				current.ID = next.ID
			}
			if next.Name != "" {
				current.Name = next.Name
			}
			if next.Status != "" {
				current.Status = next.Status
			}
			if next.Summary != "" {
				current.Summary = truncateText(next.Summary, summaryLimit)
			}
			return
		}
	}
	if next.Summary != "" {
		next.Summary = truncateText(next.Summary, summaryLimit)
	}
	*tools = append(*tools, next)
}

func updateActiveSubagent(subs *[]ActiveSubagent, next ActiveSubagent) {
	if next.TaskID == "" && next.ChildThreadID == "" {
		return
	}
	for i := range *subs {
		current := &(*subs)[i]
		if (next.TaskID != "" && current.TaskID == next.TaskID) ||
			(next.ChildThreadID != "" && current.ChildThreadID == next.ChildThreadID) {
			if next.ChildThreadID != "" {
				current.ChildThreadID = next.ChildThreadID
			}
			if next.Title != "" {
				current.Title = next.Title
			}
			if next.Status != "" {
				current.Status = next.Status
			}
			if next.Summary != "" {
				current.Summary = next.Summary
			}
			return
		}
	}
	*subs = append(*subs, next)
}

// activeTurn returns the snapshot of a running turn, or nil when idle.
func (s *Server) activeTurn(threadID string) *ActiveTurnSnapshot {
	s.mu.Lock()
	turn := s.turns[threadID]
	s.mu.Unlock()
	return turn.snapshot()
}

type sendMessageRequest struct {
	Content        string `json:"content"`
	Provider       string `json:"provider"`
	ActiveProvider string `json:"active_provider"`
	Model          string `json:"model"`
	ActiveModel    string `json:"active_model"`
}

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	var req sendMessageRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeError(w, http.StatusBadRequest, "content is required")
		return
	}

	providerName := firstNonEmpty(req.Provider, req.ActiveProvider, thread.ActiveProvider)
	if !knownProvider(providerName) {
		writeError(w, http.StatusBadRequest, "unknown provider: "+providerName)
		return
	}
	model := firstNonEmpty(req.Model, req.ActiveModel)
	if model == "" {
		if providerName == thread.ActiveProvider {
			model = thread.ActiveModel
		}
		if model == "" {
			model = defaultModel(providerName)
		}
	}
	p := s.providers[providerName]
	if p == nil {
		writeError(w, http.StatusServiceUnavailable, "provider unavailable: "+providerName)
		return
	}

	ctx, turn, ok := s.beginTurn(id, providerName, model)
	if !ok {
		writeError(w, http.StatusConflict, "a turn is already running in this thread")
		return
	}

	// The first user message names a placeholder thread (and the sidebar hears
	// about it over SSE). Later messages never overwrite a real title.
	newTitle := ""
	if isPlaceholderTitle(thread.Title) {
		if derived := deriveTitle(content); derived != "" {
			updated, updateErr := s.store.UpdateThread(id, store.UpdateThreadParams{Title: &derived})
			if updateErr != nil {
				s.logger.Printf("auto title: %v", updateErr)
			} else {
				thread = updated
				newTitle = derived
				s.hubFor(id).publish(provider.StreamEvent{
					Type:     provider.EventType("thread_updated"),
					ThreadID: id,
					Summary:  derived,
				})
			}
		}
	}

	// Mid-thread provider/model switches persist before the handoff is built.
	if providerName != thread.ActiveProvider || model != thread.ActiveModel {
		updated, updateErr := s.store.UpdateThread(id, store.UpdateThreadParams{
			ActiveProvider: &providerName,
			ActiveModel:    &model,
		})
		if updateErr != nil {
			s.endTurn(id, turn)
			writeStoreError(w, updateErr, "thread not found")
			return
		}
		thread = updated
	}

	// The handoff must be built before appending the new prompt so the prompt
	// itself is not repeated inside <context_handoff>.
	handoff, err := s.store.BuildDeltaHandoff(id, providerName, 0)
	if err != nil {
		s.endTurn(id, turn)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	userMsg, err := s.store.AppendMessage(store.AppendMessageParams{
		ThreadID: id,
		Role:     store.RoleUser,
		Provider: providerName,
		Model:    model,
		Content:  content,
	})
	if err != nil {
		s.endTurn(id, turn)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	prompt := content
	if handoff != "" {
		prompt = handoff + content
	}

	go s.runTurn(ctx, turn, thread, providerName, model, prompt, userMsg.Seq)

	response := map[string]any{
		"message": userMsg,
		"status":  "running",
	}
	if newTitle != "" {
		response["title"] = newTitle
	}
	writeJSON(w, http.StatusAccepted, response)
}

// beginTurn reserves a turn slot for exactly one thread. The shared mutex only
// guards the map: it is never held across provider I/O, so turns in different
// threads run and stream fully in parallel.
func (s *Server) beginTurn(threadID, providerName, model string) (context.Context, *turnState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, running := s.turns[threadID]; running {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	turn := &turnState{
		cancel: cancel,
		snap: ActiveTurnSnapshot{
			Tools:     make([]ActiveTool, 0, 4),
			Subagents: make([]ActiveSubagent, 0, 2),
			Provider:  providerName,
			Model:     model,
			StartedAt: time.Now().UnixMilli(),
		},
	}
	s.turns[threadID] = turn
	return ctx, turn, true
}

func (s *Server) endTurn(threadID string, turn *turnState) {
	turn.cancel()
	s.mu.Lock()
	if s.turns[threadID] == turn {
		delete(s.turns, threadID)
	}
	s.mu.Unlock()
}

func (s *Server) runTurn(
	ctx context.Context,
	turn *turnState,
	thread *store.Thread,
	providerName, model, prompt string,
	userSeq int,
) {
	defer s.endTurn(thread.ID, turn)

	h := s.hubFor(thread.ID)
	_ = s.store.SetThreadStatus(thread.ID, store.StatusRunning)

	emit := func(event provider.StreamEvent) {
		if event.ThreadID == "" {
			event.ThreadID = thread.ID
		}
		turn.observe(event)
		h.publish(event)
	}

	params := provider.SendParams{
		ThreadID:  thread.ID,
		SessionID: sessionIDFor(thread, providerName),
		CWD:       thread.CWD,
		Model:     model,
		Prompt:    prompt,
	}
	if providerName == store.ProviderACP {
		params.MCPURL = s.mcpURL(thread.ID)
	}

	sessionID, finalText, summaries, err := s.providers[providerName].Send(ctx, params, emit)
	if sessionID != "" {
		_ = s.store.SetProviderSession(thread.ID, providerName, sessionID)
	}

	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			_ = s.store.SetThreadStatus(thread.ID, store.StatusIdle)
			// Release the turn before announcing completion so a follow-up
			// message is accepted the moment the client sees "done".
			s.endTurn(thread.ID, turn)
			h.publish(provider.StreamEvent{Type: provider.EventDone, ThreadID: thread.ID, Status: "cancelled"})
			return
		}
		_ = s.store.SetThreadStatus(thread.ID, store.StatusError)
		s.endTurn(thread.ID, turn)
		h.publish(provider.StreamEvent{Type: provider.EventError, ThreadID: thread.ID, Error: err.Error()})
		return
	}

	lastSeq := userSeq
	if strings.TrimSpace(finalText) != "" {
		assistant, appendErr := s.store.AppendMessage(store.AppendMessageParams{
			ThreadID: thread.ID,
			Role:     store.RoleAssistant,
			Provider: providerName,
			Model:    model,
			Content:  finalText,
		})
		if appendErr != nil {
			s.logger.Printf("persist assistant message: %v", appendErr)
		} else {
			lastSeq = assistant.Seq
		}
	}
	for _, summary := range summaries {
		if strings.TrimSpace(summary) == "" {
			continue
		}
		row, appendErr := s.store.AppendMessage(store.AppendMessageParams{
			ThreadID: thread.ID,
			Role:     store.RoleToolSummary,
			Provider: providerName,
			Model:    model,
			Content:  summary,
		})
		if appendErr != nil {
			s.logger.Printf("persist tool summary: %v", appendErr)
			continue
		}
		lastSeq = row.Seq
	}

	if lastSeq > 0 {
		_ = s.store.SetSyncedSeq(thread.ID, providerName, lastSeq)
	}
	_ = s.store.SetThreadStatus(thread.ID, store.StatusIdle)
	s.endTurn(thread.ID, turn)
	h.publish(provider.StreamEvent{Type: provider.EventDone, ThreadID: thread.ID, Status: "done"})
}

func (s *Server) handleCancelTurn(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	s.mu.Lock()
	turn := s.turns[id]
	s.mu.Unlock()

	if turn != nil {
		turn.cancel()
	}
	if p := s.providers[thread.ActiveProvider]; p != nil {
		_ = p.Cancel(context.Background(), sessionIDFor(thread, thread.ActiveProvider))
	}
	if turn != nil {
		s.hubFor(id).publish(provider.StreamEvent{
			Type:     provider.EventDone,
			ThreadID: id,
			Status:   "cancelled",
		})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

// --- SSE ----------------------------------------------------------------

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	events, unsubscribe := s.hubFor(id).subscribe()
	defer unsubscribe()

	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	ticker := time.NewTicker(sseHeartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case event, open := <-events:
			if !open {
				return
			}
			if event.ThreadID == "" {
				event.ThreadID = id
			}
			data, err := json.Marshal(event)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// --- diff ---------------------------------------------------------------

func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), defaultGitTimeout)
	defer cancel()
	status, diff, err := gitChanges(ctx, thread.CWD)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cwd":    thread.CWD,
		"status": status,
		"diff":   diff,
	})
}

// --- delegation (mcp.Delegator) ----------------------------------------

type delegateTask struct {
	id            string
	childThreadID string
	parentID      string
	title         string
	cancel        context.CancelFunc
	done          chan struct{}

	mu      sync.Mutex
	status  string
	summary string
	errText string
}

func (t *delegateTask) update(status, summary, errText string) {
	t.mu.Lock()
	t.status = status
	if summary != "" {
		t.summary = summary
	}
	if errText != "" {
		t.errText = errText
	}
	t.mu.Unlock()
}

func (t *delegateTask) snapshot() mcp.DelegateStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return mcp.DelegateStatus{
		TaskID:        t.id,
		ChildThreadID: t.childThreadID,
		Status:        t.status,
		Summary:       t.summary,
		Error:         t.errText,
	}
}

// DelegateTask implements mcp.Delegator.
func (s *Server) DelegateTask(ctx context.Context, req mcp.DelegateRequest) (mcp.DelegateStatus, error) {
	taskText := strings.TrimSpace(req.Task)
	if taskText == "" {
		return mcp.DelegateStatus{}, errors.New("task is required")
	}

	cwd := strings.TrimSpace(req.CWD)
	parentID := strings.TrimSpace(req.ParentThreadID)
	if cwd == "" && parentID != "" {
		if parent, err := s.store.GetThread(parentID); err == nil {
			cwd = parent.CWD
		}
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if cwd == "" {
		return mcp.DelegateStatus{}, errors.New("cwd is required")
	}

	model := firstNonEmpty(req.Model, store.DefaultOpenCodeModel)
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = truncateText(firstLine(taskText), 60)
	}

	child, err := s.store.CreateThread(store.CreateThreadParams{
		Title:          title,
		CWD:            cwd,
		ParentThreadID: parentID,
		ActiveProvider: store.ProviderOpenCode,
		ActiveModel:    model,
		Status:         store.StatusRunning,
	})
	if err != nil {
		return mcp.DelegateStatus{}, err
	}

	taskCtx, turn, ok := s.beginTurn(child.ID, store.ProviderOpenCode, model)
	if !ok {
		_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
		return mcp.DelegateStatus{}, errors.New("a turn is already running in the child thread")
	}

	task := &delegateTask{
		id:            "task_" + shortID(),
		childThreadID: child.ID,
		parentID:      parentID,
		title:         title,
		cancel:        turn.cancel,
		done:          make(chan struct{}),
		status:        "running",
	}

	s.mu.Lock()
	s.tasks[task.id] = task
	s.mu.Unlock()

	go s.runDelegated(taskCtx, turn, task, child, taskText, model)

	if req.Wait {
		select {
		case <-task.done:
		case <-ctx.Done():
			// The client disconnected; the child keeps running so CancelTask or
			// TaskResult can still reach it.
		}
	}
	return task.snapshot(), nil
}

func (s *Server) runDelegated(ctx context.Context, turn *turnState, task *delegateTask, child *store.Thread, taskText, model string) {
	defer close(task.done)

	h := s.hubFor(child.ID)

	fail := func(err error) {
		cancelled := ctx.Err() != nil || errors.Is(err, context.Canceled)
		status := "error"
		threadStatus := store.StatusError
		message := err.Error()
		if cancelled {
			status = "cancelled"
			threadStatus = store.StatusIdle
			message = "cancelled"
		}
		task.update(status, "", message)
		_ = s.store.SetThreadStatus(child.ID, threadStatus)
		s.publishSubagent(task, status, message)
		// Release the turn before announcing completion so a follow-up run is
		// accepted the moment the viewer sees the terminal event.
		s.endTurn(child.ID, turn)
		if cancelled {
			h.publish(provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: "cancelled"})
			return
		}
		h.publish(provider.StreamEvent{Type: provider.EventError, ThreadID: child.ID, Error: err.Error()})
	}

	p := s.providers[store.ProviderOpenCode]
	if p == nil {
		fail(errors.New("opencode provider unavailable"))
		return
	}

	userMsg, err := s.store.AppendMessage(store.AppendMessageParams{
		ThreadID: child.ID,
		Role:     store.RoleUser,
		Provider: store.ProviderOpenCode,
		Model:    model,
		Content:  taskText,
	})
	if err != nil {
		fail(err)
		return
	}

	// Announce the child immediately so the parent card appears before the
	// provider emits its first delta.
	s.publishSubagent(task, "running", taskText)

	progress := &strings.Builder{}
	emit := func(event provider.StreamEvent) {
		if event.ThreadID == "" {
			event.ThreadID = child.ID
		}
		// Child turns stream through the same hub + snapshot path as normal
		// turns, so opening the child thread shows live thoughts and tools.
		turn.observe(event)
		h.publish(event)

		text := event.Text
		switch event.Type {
		case provider.EventTextDelta:
			progress.WriteString(event.Text)
			text = progress.String()
		case provider.EventToolStart, provider.EventToolEnd:
			text = event.Summary
		case provider.EventError:
			text = event.Error
		}
		if text == "" {
			text = progress.String()
		}
		s.publishSubagent(task, "running", text)
	}

	params := provider.SendParams{
		ThreadID:  child.ID,
		SessionID: sessionIDFor(child, store.ProviderOpenCode),
		CWD:       child.CWD,
		Model:     model,
		Prompt:    taskText,
	}
	sessionID, finalText, summaries, err := p.Send(ctx, params, emit)
	if sessionID != "" {
		_ = s.store.SetProviderSession(child.ID, store.ProviderOpenCode, sessionID)
	}
	if err != nil {
		fail(err)
		return
	}

	lastSeq := userMsg.Seq
	if strings.TrimSpace(finalText) != "" {
		if assistant, appendErr := s.store.AppendMessage(store.AppendMessageParams{
			ThreadID: child.ID,
			Role:     store.RoleAssistant,
			Provider: store.ProviderOpenCode,
			Model:    model,
			Content:  finalText,
		}); appendErr == nil {
			lastSeq = assistant.Seq
		}
	}
	for _, summary := range summaries {
		if strings.TrimSpace(summary) == "" {
			continue
		}
		if row, appendErr := s.store.AppendMessage(store.AppendMessageParams{
			ThreadID: child.ID,
			Role:     store.RoleToolSummary,
			Provider: store.ProviderOpenCode,
			Model:    model,
			Content:  summary,
		}); appendErr == nil {
			lastSeq = row.Seq
		}
	}
	if lastSeq > 0 {
		_ = s.store.SetSyncedSeq(child.ID, store.ProviderOpenCode, lastSeq)
	}
	_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
	s.endTurn(child.ID, turn)
	h.publish(provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: "done"})

	task.update("done", truncateText(finalText, summaryLimit), "")
	s.publishSubagent(task, "done", finalText)
}

func (s *Server) publishSubagent(task *delegateTask, status, text string) {
	if task.parentID == "" {
		return
	}
	summary := truncateText(strings.TrimSpace(text), subagentLimit)
	event := provider.StreamEvent{
		Type:          provider.EventSubagent,
		ThreadID:      task.parentID,
		ToolID:        task.id,
		ToolName:      task.title,
		Status:        status,
		Summary:       summary,
		ChildThreadID: task.childThreadID,
	}
	// Keep the parent's in-flight snapshot current so switching back to the
	// parent mid-turn still shows the delegated card.
	s.mu.Lock()
	parentTurn := s.turns[task.parentID]
	s.mu.Unlock()
	parentTurn.observe(event)
	s.hubFor(task.parentID).publish(event)
}

// CancelTask implements mcp.Delegator.
func (s *Server) CancelTask(_ context.Context, taskID string) error {
	s.mu.Lock()
	task := s.tasks[strings.TrimSpace(taskID)]
	s.mu.Unlock()
	if task == nil {
		return fmt.Errorf("unknown task: %s", taskID)
	}

	task.mu.Lock()
	running := task.status == "running"
	task.mu.Unlock()
	if !running {
		return nil
	}

	task.cancel()
	if p := s.providers[store.ProviderOpenCode]; p != nil {
		if child, err := s.store.GetThread(task.childThreadID); err == nil {
			_ = p.Cancel(context.Background(), sessionIDFor(child, store.ProviderOpenCode))
		}
	}
	task.update("cancelled", "", "")
	s.publishSubagent(task, "cancelled", "cancelled")
	return nil
}

// TaskResult implements mcp.Delegator.
func (s *Server) TaskResult(_ context.Context, taskID string) (mcp.DelegateStatus, error) {
	s.mu.Lock()
	task := s.tasks[strings.TrimSpace(taskID)]
	s.mu.Unlock()
	if task == nil {
		return mcp.DelegateStatus{}, fmt.Errorf("unknown task: %s", taskID)
	}
	return task.snapshot(), nil
}

// --- text helpers -------------------------------------------------------

func truncateText(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	if limit <= 3 {
		return string(runes[:limit])
	}
	return string(runes[:limit-3]) + "..."
}

func firstLine(text string) string {
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		return text[:idx]
	}
	return text
}
