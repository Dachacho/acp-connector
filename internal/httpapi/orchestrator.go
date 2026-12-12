package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	sseHeartbeat       = 15 * time.Second
	sseReplayBytes     = 1 << 20 // replay ring budget per thread
	sseSubscriberQueue = 256
	subagentLimit      = 280
	summaryLimit       = 2000
	cancelReleaseWait  = 5 * time.Second
	cancelProviderWait = 3 * time.Second

	// A delegated fan-out is bounded so one agent cannot fork an unbounded
	// number of provider turns on a low-RAM machine.
	maxActiveDelegationsGlobal    = 8
	maxActiveDelegationsPerParent = 4
)

// --- hub ----------------------------------------------------------------

// ringEntry is one serialized, already-seq-stamped SSE payload kept for replay.
type ringEntry struct {
	seq  int64
	data []byte
}

// hub fans normalized StreamEvents out to SSE subscribers of one thread. It
// also keeps a bounded replay ring so a reconnecting client can resume from its
// Last-Event-ID instead of losing the events sent while it was away.
type hub struct {
	mu        sync.Mutex
	next      uint64
	seq       int64
	subs      map[uint64]chan provider.StreamEvent
	ring      []ringEntry
	ringBytes int
	closed    bool
}

func newHub() *hub {
	return &hub{subs: make(map[uint64]chan provider.StreamEvent)}
}

// sseSubscription is one SSE client's channel plus the replay it missed.
type sseSubscription struct {
	events  <-chan provider.StreamEvent
	replay  []ringEntry
	evicted bool
	seq     int64
	cancel  func()
}

// subscribeFrom registers a subscriber and atomically captures the replay
// entries it needs, so no event can slip between replay and live streaming.
func (h *hub) subscribeFrom(after int64) *sseSubscription {
	h.mu.Lock()
	defer h.mu.Unlock()

	sub := &sseSubscription{seq: h.seq, cancel: func() {}}
	if after > 0 {
		switch {
		case len(h.ring) == 0:
			// No retained frames at all: only resumable if the client has
			// already seen the newest seq.
			sub.evicted = after < h.seq
		case after+1 < h.ring[0].seq:
			// The first frame the client still needs was evicted.
			sub.evicted = true
		default:
			for _, entry := range h.ring {
				if entry.seq > after {
					sub.replay = append(sub.replay, entry)
				}
			}
		}
	}

	h.next++
	id := h.next
	ch := make(chan provider.StreamEvent, sseSubscriberQueue)
	if h.closed {
		close(ch)
		sub.events = ch
		return sub
	}
	h.subs[id] = ch
	sub.events = ch
	sub.cancel = func() {
		h.mu.Lock()
		if existing, ok := h.subs[id]; ok {
			delete(h.subs, id)
			close(existing)
		}
		h.mu.Unlock()
	}
	return sub
}

// publish stamps the event with the thread's next sequence number, records it
// in the replay ring, and fans it out. A subscriber whose queue is full is
// removed and closed instead of silently losing events: the client reconnects
// with Last-Event-ID and replays the gap from the ring. Terminal events
// (done/error) are never dropped - they evict the oldest queued frame instead -
// and are recorded in the ring, so they survive that reconnect too.
func (h *hub) publish(event provider.StreamEvent) provider.StreamEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return event
	}
	h.seq++
	event.Seq = h.seq
	if data, err := json.Marshal(event); err == nil {
		h.ring = append(h.ring, ringEntry{seq: event.Seq, data: data})
		h.ringBytes += len(data)
		for h.ringBytes > sseReplayBytes && len(h.ring) > 1 {
			h.ringBytes -= len(h.ring[0].data)
			h.ring = h.ring[1:]
		}
	}
	terminal := event.Type == provider.EventDone || event.Type == provider.EventError
	for id, ch := range h.subs {
		select {
		case ch <- event:
			continue
		default:
		}
		if terminal {
			// The end of a turn must reach the client even when its queue is
			// full: evict the oldest queued frame to make room.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- event:
				continue
			default:
			}
		}
		delete(h.subs, id)
		close(ch)
	}
	return event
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
	// TurnID identifies this turn and matches StreamEvent.TurnID.
	TurnID string `json:"turnId,omitempty"`
	// Seq is the newest stream sequence folded into this snapshot.
	Seq       int64 `json:"seq,omitempty"`
	StartedAt int64 `json:"startedAt"`
}

type turnState struct {
	turnID      string
	cancel      context.CancelFunc
	release     chan struct{}
	releaseOnce sync.Once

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

// releaseTurn closes the release channel, waking a Stop request that is waiting
// for the provider goroutine to give the turn slot back.
func (t *turnState) releaseTurn() {
	if t == nil {
		return
	}
	t.releaseOnce.Do(func() {
		if t.release != nil {
			close(t.release)
		}
	})
}

// waitReleased blocks until the turn has been released or the deadline passes.
func (t *turnState) waitReleased(timeout time.Duration) bool {
	if t == nil {
		return true
	}
	if t.release == nil {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-t.release:
		return true
	case <-timer.C:
		return false
	}
}

// setSeq records the newest published sequence number shown in the snapshot.
func (t *turnState) setSeq(seq int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.snap.Seq = seq
	t.mu.Unlock()
}

// observe folds one streamed event into the snapshot, stamping the turn id and
// (for text deltas) the UTF-16 offset of the text before the delta. It runs on
// the provider goroutine, so it stays cheap and never blocks on I/O.
func (t *turnState) observe(event *provider.StreamEvent) {
	if t == nil || event == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	event.TurnID = t.turnID
	switch event.Type {
	case provider.EventTextDelta:
		event.Offset = utf16Length(t.snap.Text)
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

// utf16Length counts JavaScript string.length code units, not runes: astral
// characters (emoji, rare CJK) are 2 units each. Clients splice deltas at these
// offsets.
func utf16Length(text string) int {
	units := 0
	for _, r := range text {
		units += utf16.RuneLen(r)
	}
	return units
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
	Content             string `json:"content"`
	Provider            string `json:"provider"`
	ActiveProvider      string `json:"active_provider"`
	ActiveProviderCamel string `json:"activeProvider"`
	Model               string `json:"model"`
	ActiveModel         string `json:"active_model"`
	ActiveModelCamel    string `json:"activeModel"`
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

	providerName := firstNonEmpty(req.Provider, req.ActiveProvider, req.ActiveProviderCamel, thread.ActiveProvider)
	if !knownProvider(providerName) {
		writeError(w, http.StatusBadRequest, "unknown provider: "+providerName)
		return
	}
	model := firstNonEmpty(req.Model, req.ActiveModel, req.ActiveModelCamel)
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
					Type:     provider.EventThreadUpdated,
					ThreadID: id,
					Summary:  derived,
				})
			}
		}
	}

	// Sending a message to a resolved thread automatically reopens it.
	if thread.Resolved {
		reopen := false
		if updated, updateErr := s.store.UpdateThread(id, store.UpdateThreadParams{Resolved: &reopen}); updateErr != nil {
			s.logger.Printf("reopen thread: %v", updateErr)
		} else {
			thread = updated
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

	// The transcript keeps exactly what the user typed; slash commands and
	// skills are expanded only for the provider prompt.
	prompt := expandSlashPrompt(thread.CWD, content)
	if handoff != "" {
		prompt = handoff + prompt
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
	turnID := "turn_" + shortID()
	turn := &turnState{
		turnID:  turnID,
		cancel:  cancel,
		release: make(chan struct{}),
		snap: ActiveTurnSnapshot{
			Tools:     make([]ActiveTool, 0, 4),
			Subagents: make([]ActiveSubagent, 0, 2),
			Provider:  providerName,
			Model:     model,
			TurnID:    turnID,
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
	turn.releaseTurn()
}

// publishTurnEvent stamps a turn's event with its turn id and text offset,
// then publishes it through the thread hub (which assigns the stream seq and
// records it for replay).
func (s *Server) publishTurnEvent(h *hub, turn *turnState, event provider.StreamEvent, threadID string) provider.StreamEvent {
	if event.ThreadID == "" {
		event.ThreadID = threadID
	}
	turn.observe(&event)
	published := h.publish(event)
	turn.setSeq(published.Seq)
	return published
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
		if event.Type == provider.EventUsage && event.Usage != nil {
			s.trackUsage(thread.ID, providerName, model, event.Usage)
		}
		s.publishTurnEvent(h, turn, event, thread.ID)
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
			s.publishTurnEvent(h, turn, provider.StreamEvent{Type: provider.EventDone, ThreadID: thread.ID, Status: "cancelled"}, thread.ID)
			return
		}
		_ = s.store.SetThreadStatus(thread.ID, store.StatusError)
		s.endTurn(thread.ID, turn)
		s.publishTurnEvent(h, turn, provider.StreamEvent{Type: provider.EventError, ThreadID: thread.ID, Error: err.Error()}, thread.ID)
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
	s.publishTurnEvent(h, turn, provider.StreamEvent{Type: provider.EventDone, ThreadID: thread.ID, Status: "done"}, thread.ID)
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

	// A pending ask_question tool blocks the provider turn; unblock it before
	// cancelling so the agent sees the cancellation instead of hanging.
	s.cancelPendingQuestion(id)

	if turn != nil {
		turn.cancel()
	}
	if p := s.providers[thread.ActiveProvider]; p != nil {
		cancelCtx, cancel := context.WithTimeout(context.Background(), cancelProviderWait)
		_ = p.Cancel(cancelCtx, sessionIDFor(thread, thread.ActiveProvider))
		cancel()
	}
	if turn != nil {
		// Wait (bounded) for the provider goroutine to give the turn slot back
		// and persist the terminal status, so an immediate resend is accepted
		// instead of racing into a 409.
		turn.waitReleased(cancelReleaseWait)
		s.publishTurnEvent(s.hubFor(id), turn, provider.StreamEvent{
			Type:     provider.EventDone,
			ThreadID: id,
			Status:   "cancelled",
		}, id)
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

	after := lastEventID(r)
	sub := s.hubFor(id).subscribeFrom(after)
	defer sub.cancel()

	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	// Resume first: replay everything the client missed while the hub kept
	// its queue full, or ask it to re-read the snapshot when the ring evicted.
	for _, entry := range sub.replay {
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", entry.seq, entry.data); err != nil {
			return
		}
	}
	if len(sub.replay) > 0 {
		flusher.Flush()
	}
	if sub.evicted {
		payload, err := json.Marshal(provider.StreamEvent{
			Type:     provider.EventSnapshotRequired,
			ThreadID: id,
			Seq:      sub.seq,
		})
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", sub.seq, payload); err != nil {
			return
		}
		flusher.Flush()
	}

	ticker := time.NewTicker(sseHeartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case event, open := <-sub.events:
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
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", event.Seq, data); err != nil {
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

// lastEventID reads the resume cursor. Browsers send it automatically in the
// Last-Event-ID header after a dropped EventSource; clients that reconnect
// manually use ?after=<seq>.
func lastEventID(r *http.Request) int64 {
	raw := strings.TrimSpace(r.URL.Query().Get("after"))
	if raw == "" {
		raw = strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	}
	if raw == "" {
		return 0
	}
	seq, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seq < 0 {
		return 0
	}
	return seq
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
	status, diff, truncated, err := gitChanges(ctx, thread.CWD)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cwd":       thread.CWD,
		"status":    status,
		"diff":      diff,
		"truncated": truncated,
	})
}

// --- delegation (mcp.Delegator) ----------------------------------------

type delegateTask struct {
	id       string
	parentID string
	title    string
	// cancel is installed once at reservation and never replaced, so Close and
	// CancelTask can call it safely even while the reservation is still being
	// filled in (the wrapper is a no-op until the turn context is armed).
	cancel context.CancelFunc
	done   chan struct{}

	// mu guards every field that is filled in after the task is published, so
	// CancelTask, DELETE, and the child goroutine can all read them safely.
	mu            sync.Mutex
	childThreadID string
	cardMessageID string
	innerCancel   context.CancelFunc
	// cancelPending remembers a cancellation that arrived before the turn
	// context was armed, so it is applied as soon as the task starts.
	cancelPending bool
	status        string
	summary       string
	errText       string
}

// newDelegateTask reserves a task slot in the running state. The caller must
// publish it under s.mu before doing any slow work.
func newDelegateTask(parentID, title string) *delegateTask {
	task := &delegateTask{
		id:       "task_" + shortID(),
		parentID: parentID,
		title:    title,
		done:     make(chan struct{}),
		status:   "running",
	}
	task.cancel = task.cancelTurn
	return task
}

// cancelTurn cancels the delegated turn once beginTurn has armed it. Before
// that it is a no-op, so a cancellation racing the reservation never panics.
func (t *delegateTask) cancelTurn() {
	t.mu.Lock()
	cancel := t.innerCancel
	if cancel == nil {
		t.cancelPending = true
	}
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// active reports whether the task still occupies a delegation slot.
func (t *delegateTask) active() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status == "running"
}

// childID returns the delegated child thread id, or "" while the task is still
// being reserved.
func (t *delegateTask) childID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.childThreadID
}

// armTurn publishes the child thread and its turn cancellation, reporting
// whether a cancellation arrived before the turn existed so the caller can
// apply it to the freshly armed context.
func (t *delegateTask) armTurn(childID string, cancel context.CancelFunc) (cancelPending bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.childThreadID = childID
	t.innerCancel = cancel
	return t.cancelPending
}

// setCardID records the persisted parent-thread card message once it exists.
func (t *delegateTask) setCardID(id string) {
	t.mu.Lock()
	t.cardMessageID = id
	t.mu.Unlock()
}

func (t *delegateTask) cardID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cardMessageID
}

// subagentCard is the JSON content of the RoleSystem message that persists a
// delegated child card in the parent transcript, so it survives reloads.
type subagentCard struct {
	Kind          string `json:"kind"`
	TaskID        string `json:"taskId"`
	ChildThreadID string `json:"childThreadId"`
	Title         string `json:"title"`
	Status        string `json:"status"`
	Summary       string `json:"summary"`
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

// reserveDelegation atomically enforces the global and per-parent caps and
// publishes a running placeholder for the new task. The placeholder is what
// makes the reservation visible to concurrent delegates; it is removed again by
// releaseDelegation if the child thread or its turn cannot be created.
func (s *Server) reserveDelegation(parentID, title string) (*delegateTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// A DELETE that already committed must reject the delegation outright: its
	// cascade has run, so any child thread created now would be orphaned.
	if _, gone := s.deleted[parentID]; gone {
		return nil, errThreadDeleted
	}

	global, perParent := 0, 0
	for _, task := range s.tasks {
		if !task.active() {
			continue
		}
		global++
		if task.parentID == parentID {
			perParent++
		}
	}
	if global >= maxActiveDelegationsGlobal {
		return nil, fmt.Errorf("delegation limit reached: %d tasks already running", maxActiveDelegationsGlobal)
	}
	if perParent >= maxActiveDelegationsPerParent {
		return nil, fmt.Errorf("delegation limit reached: %d tasks already running for this thread", maxActiveDelegationsPerParent)
	}

	task := newDelegateTask(parentID, title)
	s.tasks[task.id] = task
	return task, nil
}

// releaseDelegation discards a reservation that never became a real task and
// wakes anyone waiting on its done channel.
func (s *Server) releaseDelegation(task *delegateTask) {
	if task == nil {
		return
	}
	s.mu.Lock()
	if s.tasks[task.id] == task {
		delete(s.tasks, task.id)
	}
	s.mu.Unlock()
	close(task.done)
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

	// Check the caps and reserve the slot in one critical section so racing
	// delegates cannot both observe a free slot and overshoot the limit.
	task, err := s.reserveDelegation(parentID, title)
	if err != nil {
		return mcp.DelegateStatus{}, err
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
		s.releaseDelegation(task)
		return mcp.DelegateStatus{}, err
	}

	taskCtx, turn, ok := s.beginTurn(child.ID, store.ProviderOpenCode, model)
	if !ok {
		s.releaseDelegation(task)
		_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
		return mcp.DelegateStatus{}, errors.New("a turn is already running in the child thread")
	}

	// Arm the task and check for a concurrent parent DELETE in one critical
	// section: DELETE either observes the armed child id and removes its row,
	// or this check observes the deletion and unwinds the child here. Either
	// way no orphaned child thread is left behind in SQLite.
	s.mu.Lock()
	_, parentGone := s.deleted[parentID]
	cancelPending := false
	if !parentGone {
		cancelPending = task.armTurn(child.ID, turn.cancel)
	}
	s.mu.Unlock()

	if parentGone {
		s.endTurn(child.ID, turn)
		_, _ = s.store.DeleteThreadTree(child.ID)
		s.releaseDelegation(task)
		return mcp.DelegateStatus{}, errThreadDeleted
	}
	if cancelPending {
		turn.cancel()
	}

	s.persistSubagentCard(task)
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
		s.updateSubagentCard(task, status, message)
		s.publishSubagent(task, status, message)
		// Release the turn before announcing completion so a follow-up run is
		// accepted the moment the viewer sees the terminal event.
		s.endTurn(child.ID, turn)
		if cancelled {
			s.publishTurnEvent(h, turn, provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: "cancelled"}, child.ID)
			return
		}
		s.publishTurnEvent(h, turn, provider.StreamEvent{Type: provider.EventError, ThreadID: child.ID, Error: err.Error()}, child.ID)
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
		if event.Type == provider.EventUsage && event.Usage != nil {
			s.trackUsage(child.ID, store.ProviderOpenCode, model, event.Usage)
		}
		// Child turns stream through the same hub + snapshot path as normal
		// turns, so opening the child thread shows live thoughts and tools.
		s.publishTurnEvent(h, turn, event, child.ID)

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
	s.publishTurnEvent(h, turn, provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: "done"}, child.ID)

	task.update("done", truncateText(finalText, summaryLimit), "")
	s.updateSubagentCard(task, "done", finalText)
	s.publishSubagent(task, "done", finalText)
}

// persistSubagentCard appends the parent-thread card message that mirrors a
// delegated task and remembers its id for later status updates.
func (s *Server) persistSubagentCard(task *delegateTask) {
	if task.parentID == "" {
		return
	}
	data, err := json.Marshal(subagentCard{
		Kind:          "subagent",
		TaskID:        task.id,
		ChildThreadID: task.childID(),
		Title:         task.title,
		Status:        "running",
	})
	if err != nil {
		return
	}
	msg, err := s.store.AppendMessage(store.AppendMessageParams{
		ThreadID: task.parentID,
		Role:     store.RoleSystem,
		Content:  string(data),
	})
	if err != nil {
		s.logger.Printf("persist subagent card: %v", err)
		return
	}
	task.setCardID(msg.ID)
}

// updateSubagentCard rewrites the persisted card with the terminal status and a
// tail-truncated summary (the newest output matters, not the oldest).
func (s *Server) updateSubagentCard(task *delegateTask, status, summary string) {
	if task == nil {
		return
	}
	cardID := task.cardID()
	if cardID == "" {
		return
	}
	data, err := json.Marshal(subagentCard{
		Kind:          "subagent",
		TaskID:        task.id,
		ChildThreadID: task.childID(),
		Title:         task.title,
		Status:        status,
		Summary:       truncateTail(strings.TrimSpace(summary), subagentLimit),
	})
	if err != nil {
		return
	}
	if err := s.store.UpdateMessageContent(cardID, string(data)); err != nil && !errors.Is(err, sql.ErrNoRows) {
		// ErrNoRows is expected when the parent thread was deleted while the
		// child was finishing; the cascade removed its card message.
		s.logger.Printf("update subagent card: %v", err)
	}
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
		ChildThreadID: task.childID(),
	}
	// Keep the parent's in-flight snapshot current so switching back to the
	// parent mid-turn still shows the delegated card.
	s.mu.Lock()
	parentTurn := s.turns[task.parentID]
	s.mu.Unlock()
	if parentTurn != nil {
		s.publishTurnEvent(s.hubFor(task.parentID), parentTurn, event, task.parentID)
		return
	}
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
	if !task.active() {
		return nil
	}

	// cancelTurn records a pending cancellation when the turn is not armed yet,
	// so a cancellation during the reservation window is never dropped.
	task.cancel()

	childID := task.childID()
	if childID == "" {
		// Still reserving the child thread: runDelegated reports the terminal
		// "cancelled" status as soon as the turn starts.
		return nil
	}
	if p := s.providers[store.ProviderOpenCode]; p != nil {
		if child, err := s.store.GetThread(childID); err == nil {
			_ = p.Cancel(context.Background(), sessionIDFor(child, store.ProviderOpenCode))
		}
	}
	task.update("cancelled", "", "")
	s.updateSubagentCard(task, "cancelled", "cancelled")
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

// truncateTail keeps the newest runes. A subagent card shows where the child
// ended up, so the tail is the useful part of a long summary.
func truncateTail(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[len(runes)-limit:])
}

func firstLine(text string) string {
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		return text[:idx]
	}
	return text
}
