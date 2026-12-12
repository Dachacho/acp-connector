package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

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
	subagentThrottle   = 200 * time.Millisecond
	// A native subagent's live tool list is bounded so a long-lived ACP
	// subagent cannot grow the turn snapshot without limit.
	maxActiveSubagentTools = 50

	// Idle runtime state is pruned so a long-lived daemon cannot accumulate
	// replay rings, finished tasks, or usage readings without bound.
	hubIdleTTL       = 5 * time.Minute
	taskRetainTTL    = 10 * time.Minute
	usageIdleTTL     = 30 * time.Minute
	maxRetainedTasks = 256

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
	mu           sync.Mutex
	next         uint64
	seq          int64
	subs         map[uint64]chan provider.StreamEvent
	ring         []ringEntry
	ringBytes    int
	lastActivity time.Time
	closed       bool
}

func newHub() *hub {
	return &hub{subs: make(map[uint64]chan provider.StreamEvent), lastActivity: time.Now()}
}

// evictIdle atomically marks the hub closed when it has no subscribers and has
// been quiet for longer than ttl, so a concurrent subscriber can never attach
// to a hub that is about to be discarded.
func (h *hub) evictIdle(now time.Time, ttl time.Duration) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) != 0 || now.Sub(h.lastActivity) <= ttl {
		return false
	}
	h.closed = true
	return true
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
	h.lastActivity = time.Now()
	if after > 0 {
		switch {
		case after > h.seq:
			// A cursor from before a restart (or a bogus future value) can
			// never be replayed.
			sub.evicted = true
		case len(h.ring) == 0:
			// Nothing retained: only resumable when the client already saw
			// the newest seq.
			sub.evicted = after < h.seq
		case after < h.ring[0].seq-1:
			// The frame immediately after the cursor was already evicted.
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
// with Last-Event-ID and replays the gap from the ring, including terminal
// events.
func (h *hub) publish(event provider.StreamEvent) provider.StreamEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return event
	}
	h.lastActivity = time.Now()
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
	for id, ch := range h.subs {
		select {
		case ch <- event:
			continue
		default:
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
	// Native marks an ACP-native (invoke_subagent) subagent, which has no child
	// thread of its own.
	Native bool `json:"native,omitempty"`
	// Tools is the bounded read-only activity list for a native subagent.
	Tools []ActiveTool `json:"tools,omitempty"`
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
	finishOnce  sync.Once

	mu   sync.Mutex
	snap ActiveTurnSnapshot
	// textUnits is the UTF-16 length of snap.Text, maintained incrementally so
	// a long turn does not rescan the whole transcript for every delta.
	textUnits int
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
	out.Subagents = make([]ActiveSubagent, len(t.snap.Subagents))
	for i, sub := range t.snap.Subagents {
		out.Subagents[i] = sub
		if len(sub.Tools) > 0 {
			out.Subagents[i].Tools = append([]ActiveTool(nil), sub.Tools...)
		}
	}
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
// Concurrent publishers (a turn and its delegated subagent updates) may call
// this out of order, so it never moves the snapshot backwards.
func (t *turnState) setSeq(seq int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if seq > t.snap.Seq {
		t.snap.Seq = seq
	}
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
		event.Offset = t.textUnits
		t.textUnits += utf16Length(event.Text)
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
		next := ActiveSubagent{
			TaskID:        firstNonEmpty(event.ToolID, event.ChildThreadID),
			ChildThreadID: event.ChildThreadID,
			Title:         event.ToolName,
			Status:        firstNonEmpty(event.Status, "running"),
			Summary:       truncateText(firstNonEmpty(event.Summary, event.Text, event.Error), subagentLimit),
			Native:        event.Native,
		}
		if event.SubagentTool != nil {
			status := event.SubagentTool.Status
			if status == "" {
				status = "running"
			}
			next.Tools = []ActiveTool{{
				ID:      event.SubagentTool.ID,
				Name:    event.SubagentTool.Name,
				Status:  status,
				Summary: event.SubagentTool.Summary,
			}}
		}
		updateActiveSubagent(&t.snap.Subagents, next)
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
		if next.ID != "" {
			if current.ID != next.ID {
				continue
			}
		} else {
			// Without an id, only a still-running call with the same name can
			// be the one this event belongs to. Never overwrite a finished
			// call just because it shares a name.
			if current.Name != next.Name || current.Status != "running" {
				continue
			}
		}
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
	if next.ID == "" && next.Status != "running" {
		// A completion without an id cannot be attributed to any visible call.
		return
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
			if next.Native {
				current.Native = true
			}
			mergeActiveSubagentTools(&current.Tools, next.Tools)
			return
		}
	}
	// observe already truncates a subagent summary to subagentLimit.
	incoming := next.Tools
	next.Tools = nil
	mergeActiveSubagentTools(&next.Tools, incoming)
	*subs = append(*subs, next)
}

// mergeActiveSubagentTools upserts a native subagent's tool rows and keeps the
// list bounded to the newest maxActiveSubagentTools entries.
func mergeActiveSubagentTools(tools *[]ActiveTool, incoming []ActiveTool) {
	for _, tool := range incoming {
		updateActiveTool(tools, tool)
	}
	if len(*tools) > maxActiveSubagentTools {
		*tools = append([]ActiveTool(nil), (*tools)[len(*tools)-maxActiveSubagentTools:]...)
	}
}

// activeTurn returns the snapshot of a running turn, or nil when idle.
func (s *Server) activeTurn(threadID string) *ActiveTurnSnapshot {
	s.mu.Lock()
	turn := s.turns[threadID]
	s.mu.Unlock()
	return turn.snapshot()
}

type sendMessageRequest struct {
	Content             string            `json:"content"`
	Provider            string            `json:"provider"`
	ActiveProvider      string            `json:"active_provider"`
	ActiveProviderCamel string            `json:"activeProvider"`
	Model               string            `json:"model"`
	ActiveModel         string            `json:"active_model"`
	ActiveModelCamel    string            `json:"activeModel"`
	Attachments         []attachmentInput `json:"attachments"`
}

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	var req sendMessageRequest
	if err := decodeJSONLimit(w, r, &req, maxSendMessageBody); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" && len(req.Attachments) == 0 {
		writeError(w, http.StatusBadRequest, "content is required")
		return
	}

	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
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
	if s.providers[providerName] == nil {
		writeError(w, http.StatusServiceUnavailable, "provider unavailable: "+providerName)
		return
	}

	// Image bytes are written to disk before the turn is launched so a queued
	// prompt can be dispatched later without holding base64 in memory.
	attachments, err := s.persistAttachments(id, req.Attachments)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Keep the files unless the send is queued or the message is persisted. The
	// deferred cleanup only fires on rejection/shutdown paths...
	keepAttachments := false
	defer func() {
		if !keepAttachments {
			s.removeAttachmentFiles(attachments)
		}
	}()

	// A running turn turns this POST into an enqueue. If the slot frees in the
	// race window, retry the start instead of stranding the prompt in a queue.
	for attempt := 0; attempt < 3; attempt++ {
		userMsg, newTitle, err := s.launchTurn(r.Context(), thread, providerName, model, content, attachments)
		if err == nil {
			keepAttachments = true
			response := map[string]any{
				"message": userMsg,
				"status":  "running",
			}
			if newTitle != "" {
				response["title"] = newTitle
			}
			writeJSON(w, http.StatusAccepted, response)
			return
		}
		if errors.Is(err, errRequestCancelled) {
			return
		}
		if !errors.Is(err, errTurnRunning) || s.isClosed() {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, errServerClosed):
				// The message (and its attachment rows) may already be
				// persisted; never delete bytes it references.
				keepAttachments = true
				status = http.StatusServiceUnavailable
			case s.isClosed():
				status = http.StatusServiceUnavailable
			}
			writeError(w, status, err.Error())
			return
		}

		item := queuedPrompt(content, providerName, model, attachmentMetas(attachments))
		queued, full := s.enqueueIfBusy(id, item)
		if full {
			writeError(w, http.StatusBadRequest,
				fmt.Sprintf("queue is full (max %d prompts)", maxQueuedPrompts))
			return
		}
		if !queued {
			// The turn slot freed before we could enqueue: reload and retry.
			latest, getErr := s.store.GetThread(id)
			if getErr != nil {
				writeStoreError(w, getErr, "thread not found")
				return
			}
			thread = latest
			continue
		}
		keepAttachments = true
		state := s.queueState(id)
		s.publishQueueState(id, state)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"queued":      true,
			"item":        item,
			"queue":       state.Items,
			"queuePaused": state.Paused,
		})
		return
	}
	writeError(w, http.StatusConflict, errTurnRunning.Error())
}

// launchTurn reserves a turn slot and starts the shared send path: auto-title,
// reopen, provider/model persistence, handoff, user-message append, slash
// expansion, and the runTurn goroutine. Immediate sends, queued dispatches, and
// send-now all flow through here so they behave identically.
func (s *Server) launchTurn(reqCtx context.Context, thread *store.Thread, providerName, model, content string, attachments []store.Attachment) (store.Message, string, error) {
	threadID := thread.ID
	ctx, turn, err := s.beginTurn(threadID, providerName, model)
	if err != nil {
		return store.Message{}, "", err
	}
	if reqCtx != nil {
		select {
		case <-reqCtx.Done():
			s.endTurn(threadID, turn)
			return store.Message{}, "", errRequestCancelled
		default:
		}
	}

	// The first user message names a placeholder thread (and the sidebar hears
	// about it over SSE). Later messages never overwrite a real title. An
	// image-only message still needs a useful label.
	newTitle := ""
	if isPlaceholderTitle(thread.Title) {
		derived := deriveTitle(content)
		if derived == "" && len(attachments) > 0 {
			derived = attachmentTitleFallback
		}
		if derived != "" {
			updated, updateErr := s.store.UpdateThread(threadID, store.UpdateThreadParams{Title: &derived})
			if updateErr != nil {
				s.logger.Printf("auto title: %v", updateErr)
			} else {
				thread = updated
				newTitle = derived
				s.hubFor(threadID).publish(provider.StreamEvent{
					Type:     provider.EventThreadUpdated,
					ThreadID: threadID,
					Summary:  derived,
				})
			}
		}
	}

	// Sending a message to a resolved thread automatically reopens it.
	if thread.Resolved {
		reopen := false
		if updated, updateErr := s.store.UpdateThread(threadID, store.UpdateThreadParams{Resolved: &reopen}); updateErr != nil {
			s.logger.Printf("reopen thread: %v", updateErr)
		} else {
			thread = updated
		}
	}

	// Mid-thread provider/model switches persist before the handoff is built.
	if providerName != thread.ActiveProvider || model != thread.ActiveModel {
		updated, updateErr := s.store.UpdateThread(threadID, store.UpdateThreadParams{
			ActiveProvider: &providerName,
			ActiveModel:    &model,
		})
		if updateErr != nil {
			s.endTurn(threadID, turn)
			return store.Message{}, "", updateErr
		}
		thread = updated
	}

	// The handoff must be built before appending the new prompt so the prompt
	// itself is not repeated inside <context_handoff>.
	handoff, err := s.store.BuildDeltaHandoff(threadID, providerName, 0)
	if err != nil {
		s.endTurn(threadID, turn)
		return store.Message{}, "", err
	}

	userMsg, err := s.store.AppendMessage(store.AppendMessageParams{
		ThreadID:    threadID,
		Role:        store.RoleUser,
		Provider:    providerName,
		Model:       model,
		Content:     content,
		Attachments: attachments,
	})
	if err != nil {
		s.endTurn(threadID, turn)
		return store.Message{}, "", err
	}
	for i := range userMsg.Attachments {
		userMsg.Attachments[i].URL = attachmentURL(userMsg.ThreadID, userMsg.Attachments[i].ID)
	}

	// Tell every open tab about the prompt that just entered the transcript.
	// The initiating tab dedupes its optimistic bubble by text/message id.
	s.hubFor(threadID).publish(provider.StreamEvent{
		Type:        provider.EventUserMessage,
		ThreadID:    threadID,
		Text:        content,
		ToolID:      userMsg.ID,
		Attachments: attachmentMetas(userMsg.Attachments),
	})

	// The transcript keeps exactly what the user typed; slash commands and
	// skills are expanded only for the provider prompt. An image-only message
	// still needs prompt text for the model.
	promptText := content
	if strings.TrimSpace(promptText) == "" && len(attachments) > 0 {
		promptText = attachmentPromptFallback
	}
	prompt := expandSlashPrompt(thread.CWD, promptText)
	if handoff != "" {
		prompt = handoff + prompt
	}

	images := s.imageAttachments(attachments)
	if !s.spawn(func() {
		s.runTurn(ctx, turn, thread, providerName, model, prompt, userMsg.Seq, images)
	}) {
		s.endTurn(threadID, turn)
		return store.Message{}, "", errServerClosed
	}
	return *userMsg, newTitle, nil
}

// beginTurn reserves a turn slot for exactly one thread. The shared mutex only
// guards the map: it is never held across provider I/O, so turns in different
// threads run and stream fully in parallel. A server that is shutting down
// rejects new turns.
func (s *Server) beginTurn(threadID, providerName, model string) (context.Context, *turnState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, errServerClosed
	}
	if _, running := s.turns[threadID]; running {
		return nil, nil, errTurnRunning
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
	return ctx, turn, nil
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

// finishTurn publishes a turn's terminal event at most once. Callers publish it
// before endTurn releases the slot, so a cancelled turn can never leak a late
// `done` into the next turn of the same thread.
func (s *Server) finishTurn(h *hub, turn *turnState, threadID string, event provider.StreamEvent) {
	if turn == nil {
		return
	}
	turn.finishOnce.Do(func() {
		s.publishTurnEvent(h, turn, event, threadID)
	})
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

// trackProviderQuestion keeps s.questions in sync with interactive prompts that
// originate inside a provider (OpenCode Form API). Registration happens before
// the event is published so the thread snapshot and answer route never lag SSE.
func (s *Server) trackProviderQuestion(threadID string, p provider.Provider, event provider.StreamEvent) {
	switch event.Type {
	case provider.EventQuestion:
		if event.Question == nil {
			return
		}
		responder, ok := p.(provider.QuestionResponder)
		if !ok {
			return
		}
		pq := *event.Question
		s.registerProviderQuestion(threadID, pq, func(ctx context.Context, res mcp.AskQuestionResult) error {
			return responder.AnswerQuestion(ctx, "", pq.ID, providerQuestionReply(res))
		})
	case provider.EventQuestionResolved:
		s.resolveProviderQuestion(threadID, event.ToolID)
	}
}

func (s *Server) runTurn(
	ctx context.Context,
	turn *turnState,
	thread *store.Thread,
	providerName, model, prompt string,
	userSeq int,
	attachments []provider.ImageAttachment,
) {
	// clean drives auto-dispatch: only a completed turn (err == nil) may start
	// the next queued prompt. Cancel and error park the queue instead.
	clean := false
	// Registered first so it runs last (defers are LIFO): endTurn releases the
	// slot before the next queued turn tries to reserve it.
	defer func() { s.dispatchAfterTurn(thread.ID, clean) }()
	defer s.endTurn(thread.ID, turn)
	defer func() {
		if r := recover(); r != nil {
			clean = false
			s.logger.Printf("turn %s panic: %v\n%s", thread.ID, r, debug.Stack())
			_ = s.store.SetThreadStatus(thread.ID, store.StatusError)
			s.finishTurn(s.hubFor(thread.ID), turn, thread.ID, provider.StreamEvent{
				Type:     provider.EventError,
				ThreadID: thread.ID,
				Error:    fmt.Sprintf("internal error: %v", r),
			})
		}
	}()

	// Native subagent mirrors are turn-scoped; close any the provider did not
	// finalize before the parent turn releases its slot.
	defer s.finishNativeMirrors(thread.ID)

	h := s.hubFor(thread.ID)
	_ = s.store.SetThreadStatus(thread.ID, store.StatusRunning)

	emit := func(event provider.StreamEvent) {
		if event.Type == provider.EventChildSession {
			// An OpenCode subagent started: mirror its session as a thread.
			s.startMirroredChild(thread, event)
			return
		}
		if event.Type == provider.EventSubagent && event.Native {
			if childID := s.mirrorNativeSubagent(thread, event); childID != "" {
				// The mirror is a real thread now, so the card opens like a
				// delegated child instead of staying a read-only chip.
				event.ChildThreadID = childID
				event.Native = false
			}
		}
		if event.Type == provider.EventUsage && event.Usage != nil {
			s.trackUsage(thread.ID, providerName, model, event.Usage)
		}
		s.trackProviderQuestion(thread.ID, s.providers[providerName], event)
		s.publishTurnEvent(h, turn, event, thread.ID)
	}

	params := provider.SendParams{
		ThreadID:    thread.ID,
		SessionID:   sessionIDFor(thread, providerName),
		CWD:         thread.CWD,
		Model:       model,
		Prompt:      prompt,
		Attachments: attachments,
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
			s.finishTurn(h, turn, thread.ID, provider.StreamEvent{Type: provider.EventDone, ThreadID: thread.ID, Status: "cancelled"})
			return
		}
		_ = s.store.SetThreadStatus(thread.ID, store.StatusError)
		s.finishTurn(h, turn, thread.ID, provider.StreamEvent{Type: provider.EventError, ThreadID: thread.ID, Error: err.Error()})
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
	clean = true
	s.finishTurn(h, turn, thread.ID, provider.StreamEvent{Type: provider.EventDone, ThreadID: thread.ID, Status: "done"})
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
		// instead of racing into a 409. runTurn normally publishes the terminal
		// event itself; finishTurn makes this a one-time safety net.
		if turn.waitReleased(cancelReleaseWait) {
			s.finishTurn(s.hubFor(id), turn, id, provider.StreamEvent{
				Type:     provider.EventDone,
				ThreadID: id,
				Status:   "cancelled",
			})
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

// --- SSE ----------------------------------------------------------------

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.isClosed() {
		writeError(w, http.StatusServiceUnavailable, errServerClosed.Error())
		return
	}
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
	id        string
	parentID  string
	title     string
	createdAt time.Time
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
	finishedAt    time.Time
}

// newDelegateTask reserves a task slot in the running state. The caller must
// publish it under s.mu before doing any slow work.
func newDelegateTask(parentID, title string) *delegateTask {
	task := &delegateTask{
		id:        "task_" + shortID(),
		parentID:  parentID,
		title:     title,
		createdAt: time.Now(),
		done:      make(chan struct{}),
		status:    "running",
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

// finish applies a terminal status. The first terminal transition wins, so a
// completion racing a cancellation cannot overwrite the winner.
func (t *delegateTask) finish(status, summary, errText string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status != "running" {
		return false
	}
	t.status = status
	t.finishedAt = time.Now()
	if summary != "" {
		t.summary = summary
	}
	if errText != "" {
		t.errText = errText
	}
	return true
}

// terminalBefore reports whether the task finished before cutoff.
func (t *delegateTask) terminalBefore(cutoff time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status != "running" && !t.finishedAt.IsZero() && t.finishedAt.Before(cutoff)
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
	if s.closed {
		return nil, errServerClosed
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

	taskCtx, turn, err := s.beginTurn(child.ID, store.ProviderOpenCode, model)
	if err != nil {
		s.releaseDelegation(task)
		_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
		if errors.Is(err, errServerClosed) {
			return mcp.DelegateStatus{}, err
		}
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
	if !s.spawn(func() {
		s.runDelegated(taskCtx, turn, task, child, taskText, model)
	}) {
		s.endTurn(child.ID, turn)
		_, _ = s.store.DeleteThreadTree(child.ID)
		s.releaseDelegation(task)
		return mcp.DelegateStatus{}, errServerClosed
	}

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
	defer s.endTurn(child.ID, turn)
	defer func() {
		if r := recover(); r != nil {
			s.logger.Printf("delegated task %s panic: %v\n%s", task.id, r, debug.Stack())
			message := fmt.Sprintf("internal error: %v", r)
			if task.finish("error", "", message) {
				s.updateSubagentCard(task, "error", message)
				s.publishSubagent(task, "error", message)
			}
			_ = s.store.SetThreadStatus(child.ID, store.StatusError)
			s.finishTurn(s.hubFor(child.ID), turn, child.ID, provider.StreamEvent{
				Type:     provider.EventError,
				ThreadID: child.ID,
				Error:    message,
			})
		}
	}()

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
		if task.finish(status, "", message) {
			s.updateSubagentCard(task, status, message)
			s.publishSubagent(task, status, message)
		}
		_ = s.store.SetThreadStatus(child.ID, threadStatus)
		if cancelled {
			s.finishTurn(h, turn, child.ID, provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: "cancelled"})
			return
		}
		s.finishTurn(h, turn, child.ID, provider.StreamEvent{Type: provider.EventError, ThreadID: child.ID, Error: err.Error()})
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
	lastProgress := time.Now()

	// Keep only the newest output for the parent card: the head is never shown
	// and a growing builder would make every update O(transcript).
	progress := ""
	emit := func(event provider.StreamEvent) {
		if event.Type == provider.EventChildSession {
			// The delegated worker spawned its own subagent: mirror it under
			// the child thread so every level stays openable.
			s.startMirroredChild(child, event)
			return
		}
		if event.Type == provider.EventUsage && event.Usage != nil {
			s.trackUsage(child.ID, store.ProviderOpenCode, model, event.Usage)
		}
		s.trackProviderQuestion(child.ID, p, event)
		// Child turns stream through the same hub + snapshot path as normal
		// turns, so opening the child thread shows live thoughts and tools.
		s.publishTurnEvent(h, turn, event, child.ID)

		text := event.Text
		switch event.Type {
		case provider.EventTextDelta:
			progress = truncateTail(progress+event.Text, subagentLimit)
			text = progress
		case provider.EventToolStart, provider.EventToolEnd:
			// Tool transitions are rare and meaningful: always forward them.
			s.publishSubagent(task, "running", event.Summary)
			return
		case provider.EventError:
			text = event.Error
		}
		if text == "" {
			text = progress
		}
		if time.Since(lastProgress) < subagentThrottle {
			return
		}
		lastProgress = time.Now()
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
	terminalStatus := "done"
	if task.finish("done", truncateText(finalText, summaryLimit), "") {
		s.updateSubagentCard(task, "done", finalText)
		s.publishSubagent(task, "done", finalText)
	} else if task.snapshot().Status == "cancelled" {
		// A cancellation won the race while the provider was finishing.
		terminalStatus = "cancelled"
	}
	s.finishTurn(h, turn, child.ID, provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: terminalStatus})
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

// --- mirrored provider child sessions -----------------------------------

// startMirroredChild turns a provider child-session announcement into a
// delegated thread with a passive turn. OpenCode drives the child itself, so
// the orchestrator only watches its stream and mirrors it into the thread.
func (s *Server) startMirroredChild(parent *store.Thread, event provider.StreamEvent) {
	if parent == nil {
		return
	}
	sessionID := strings.TrimSpace(event.ChildSessionID)
	if sessionID == "" {
		return
	}
	if _, err := s.store.GetThreadByProviderSession(store.ProviderOpenCode, sessionID); err == nil {
		return // already mirrored (a replayed announcement)
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.logger.Printf("mirror child session %s: %v", sessionID, err)
		return
	}

	title := strings.TrimSpace(event.ToolName)
	if title == "" {
		title = "Subagent"
	}
	child, err := s.store.CreateThread(store.CreateThreadParams{
		Title:          title,
		CWD:            parent.CWD,
		ParentThreadID: parent.ID,
		ActiveProvider: store.ProviderOpenCode,
		ActiveModel:    parent.ActiveModel,
		Status:         store.StatusRunning,
	})
	if err != nil {
		s.logger.Printf("mirror child session %s: create thread: %v", sessionID, err)
		return
	}
	if err := s.store.SetProviderSession(child.ID, store.ProviderOpenCode, sessionID); err != nil {
		s.logger.Printf("mirror child session %s: set session id: %v", sessionID, err)
	}

	ctx, turn, err := s.beginTurn(child.ID, store.ProviderOpenCode, child.ActiveModel)
	if err != nil {
		s.logger.Printf("mirror child session %s: begin turn: %v", sessionID, err)
		_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
		return
	}

	cardID := s.persistChildCard(parent.ID, sessionID, child.ID, title)
	s.publishChildCard(parent.ID, sessionID, child.ID, title, "running", "")
	if !s.spawn(func() {
		s.watchChildSession(ctx, turn, child, sessionID, cardID, parent.ID, title)
	}) {
		s.endTurn(child.ID, turn)
		_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
	}
}

// watchChildSession mirrors one child session into its thread until the child
// finishes, then persists the transcript and closes the passive turn.
func (s *Server) watchChildSession(ctx context.Context, turn *turnState, child *store.Thread, sessionID, cardID, parentID, title string) {
	h := s.hubFor(child.ID)
	defer s.endTurn(child.ID, turn)

	var finalText string
	var summaries []string
	var err error
	if watcher, ok := s.providers[store.ProviderOpenCode].(provider.SessionWatcher); ok {
		emit := func(event provider.StreamEvent) {
			if event.Type == provider.EventChildSession {
				// A subagent can spawn its own subagents: mirror them under it.
				s.startMirroredChild(child, event)
				return
			}
			if event.Type == provider.EventUsage && event.Usage != nil {
				s.trackUsage(child.ID, store.ProviderOpenCode, child.ActiveModel, event.Usage)
			}
			s.trackProviderQuestion(child.ID, s.providers[store.ProviderOpenCode], event)
			s.publishTurnEvent(h, turn, event, child.ID)
		}
		finalText, summaries, err = watcher.WatchSession(ctx, sessionID, child.ID, child.ActiveModel, emit)
	} else {
		err = errors.New("opencode provider cannot watch sessions")
	}

	lastSeq := 0
	if strings.TrimSpace(finalText) != "" {
		if row, appendErr := s.store.AppendMessage(store.AppendMessageParams{
			ThreadID: child.ID,
			Role:     store.RoleAssistant,
			Provider: store.ProviderOpenCode,
			Model:    child.ActiveModel,
			Content:  finalText,
		}); appendErr == nil {
			lastSeq = row.Seq
		} else {
			s.logger.Printf("persist mirrored child message: %v", appendErr)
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
			Model:    child.ActiveModel,
			Content:  summary,
		}); appendErr == nil {
			lastSeq = row.Seq
		}
	}
	if lastSeq > 0 {
		_ = s.store.SetSyncedSeq(child.ID, store.ProviderOpenCode, lastSeq)
	}

	status := "done"
	threadStatus := store.StatusIdle
	summary := truncateText(finalText, subagentLimit)
	if err != nil {
		summary = err.Error()
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			status = "cancelled"
		} else {
			status = "error"
			threadStatus = store.StatusError
		}
	}
	_ = s.store.SetThreadStatus(child.ID, threadStatus)
	s.updateChildCard(cardID, parentID, sessionID, child.ID, title, status, summary)

	terminal := provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: status}
	if status == "error" {
		terminal = provider.StreamEvent{Type: provider.EventError, ThreadID: child.ID, Error: err.Error()}
	}
	s.finishTurn(h, turn, child.ID, terminal)
}

// persistChildCard appends the parent-thread card for a mirrored child and
// returns its message id so the terminal status can rewrite it.
func (s *Server) persistChildCard(parentID, sessionID, childThreadID, title string) string {
	data, err := json.Marshal(subagentCard{
		Kind:          "subagent",
		TaskID:        sessionID,
		ChildThreadID: childThreadID,
		Title:         title,
		Status:        "running",
	})
	if err != nil {
		return ""
	}
	msg, err := s.store.AppendMessage(store.AppendMessageParams{
		ThreadID: parentID,
		Role:     store.RoleSystem,
		Content:  string(data),
	})
	if err != nil {
		s.logger.Printf("persist child card: %v", err)
		return ""
	}
	return msg.ID
}

// updateChildCard rewrites the persisted card and publishes the terminal
// subagent_update so the live card flips too.
func (s *Server) updateChildCard(cardID, parentID, sessionID, childThreadID, title, status, summary string) {
	if cardID != "" {
		data, err := json.Marshal(subagentCard{
			Kind:          "subagent",
			TaskID:        sessionID,
			ChildThreadID: childThreadID,
			Title:         title,
			Status:        status,
			Summary:       truncateTail(strings.TrimSpace(summary), subagentLimit),
		})
		if err == nil {
			if err := s.store.UpdateMessageContent(cardID, string(data)); err != nil && !errors.Is(err, sql.ErrNoRows) {
				s.logger.Printf("update child card: %v", err)
			}
		}
	}
	s.publishChildCard(parentID, sessionID, childThreadID, title, status, summary)
}

// publishChildCard emits a subagent_update for a mirrored child. When the
// parent turn is active the event also updates its snapshot; after the turn
// ends it goes straight to the hub so the card still flips.
func (s *Server) publishChildCard(parentID, sessionID, childThreadID, title, status, summary string) {
	event := provider.StreamEvent{
		Type:          provider.EventSubagent,
		ThreadID:      parentID,
		ToolID:        sessionID,
		ToolName:      title,
		Status:        status,
		Summary:       truncateTail(strings.TrimSpace(summary), subagentLimit),
		ChildThreadID: childThreadID,
	}
	s.mu.Lock()
	turn := s.turns[parentID]
	s.mu.Unlock()
	if turn != nil {
		s.publishTurnEvent(s.hubFor(parentID), turn, event, parentID)
		return
	}
	s.hubFor(parentID).publish(event)
}

// --- mirrored ACP-native subagents ---------------------------------------

// nativeMirror is the synthetic read-only thread recording one ACP-native
// subagent. ACP exposes no separate conversation for invoke_subagent children
// (their tools arrive on the parent session), so the mirror is fed from those
// prefixed tool updates and gives the card somewhere to open.
type nativeMirror struct {
	threadID string
	cardID   string
	parentID string
	title    string
	turn     *turnState
	tools    map[string]struct{}
}

// nativeMirrorTerminal reports whether a native subagent status is final.
func nativeMirrorTerminal(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "done", "completed", "cancelled", "canceled", "error", "failed":
		return true
	}
	return false
}

// mirrorNativeSubagent folds one native subagent update into its synthetic
// thread and returns that thread's id (empty when the mirror could not be set
// up). The caller still publishes the update to the parent card.
func (s *Server) mirrorNativeSubagent(parent *store.Thread, event provider.StreamEvent) string {
	if parent == nil {
		return ""
	}
	subID := strings.TrimSpace(event.ToolID)
	if subID == "" {
		return ""
	}

	s.mu.Lock()
	m := s.nativeMirrors[subID]
	s.mu.Unlock()

	if m == nil {
		title := strings.TrimSpace(event.ToolName)
		if title == "" {
			title = "Subagent"
		}
		child, err := s.store.CreateThread(store.CreateThreadParams{
			Title:          title,
			CWD:            parent.CWD,
			ParentThreadID: parent.ID,
			ActiveProvider: store.ProviderACP,
			ActiveModel:    parent.ActiveModel,
			Status:         store.StatusRunning,
		})
		if err != nil {
			s.logger.Printf("mirror native subagent %s: create thread: %v", subID, err)
			return ""
		}
		if err := s.store.SetProviderSession(child.ID, store.ProviderACP, subID); err != nil {
			s.logger.Printf("mirror native subagent %s: set session id: %v", subID, err)
		}
		_, turn, err := s.beginTurn(child.ID, store.ProviderACP, child.ActiveModel)
		if err != nil {
			s.logger.Printf("mirror native subagent %s: begin turn: %v", subID, err)
			_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
			return ""
		}
		m = &nativeMirror{
			threadID: child.ID,
			cardID:   s.persistChildCard(parent.ID, subID, child.ID, title),
			parentID: parent.ID,
			title:    title,
			turn:     turn,
			tools:    make(map[string]struct{}),
		}
		s.mu.Lock()
		s.nativeMirrors[subID] = m
		s.mu.Unlock()
	}

	if title := strings.TrimSpace(event.ToolName); title != "" && title != m.title {
		// The invoke completion carries the real Role/TypeName after the first
		// prefixed tool call may have registered a placeholder title.
		m.title = title
		if _, err := s.store.UpdateThread(m.threadID, store.UpdateThreadParams{Title: &title}); err != nil {
			s.logger.Printf("mirror native subagent %s: rename: %v", subID, err)
		}
	}

	if tool := event.SubagentTool; tool != nil {
		h := s.hubFor(m.threadID)
		s.publishTurnEvent(h, m.turn, provider.StreamEvent{
			Type:     provider.EventToolStart,
			ThreadID: m.threadID,
			ToolID:   tool.ID,
			ToolName: tool.Name,
			Summary:  tool.Summary,
		}, m.threadID)
		if tool.Status == "completed" || tool.Status == "failed" {
			if _, seen := m.tools[tool.ID]; !seen {
				m.tools[tool.ID] = struct{}{}
				line := strings.TrimSpace(tool.Name + ": " + tool.Summary)
				if line == "" {
					line = tool.Name
				}
				if _, err := s.store.AppendMessage(store.AppendMessageParams{
					ThreadID: m.threadID,
					Role:     store.RoleToolSummary,
					Provider: store.ProviderACP,
					Model:    parent.ActiveModel,
					Content:  line,
				}); err != nil {
					s.logger.Printf("mirror native subagent %s: append tool: %v", subID, err)
				}
			}
			s.publishTurnEvent(h, m.turn, provider.StreamEvent{
				Type:     provider.EventToolEnd,
				ThreadID: m.threadID,
				ToolID:   tool.ID,
				ToolName: tool.Name,
				Status:   tool.Status,
				Summary:  tool.Summary,
			}, m.threadID)
		}
	}

	if nativeMirrorTerminal(event.Status) {
		s.finishNativeMirror(subID, m, event.Status, event.Summary)
	}
	return m.threadID
}

// finishNativeMirror closes one synthetic subagent thread and its passive turn.
func (s *Server) finishNativeMirror(subID string, m *nativeMirror, status, summary string) {
	if m == nil {
		return
	}
	s.mu.Lock()
	if s.nativeMirrors[subID] != m {
		s.mu.Unlock()
		return
	}
	delete(s.nativeMirrors, subID)
	s.mu.Unlock()

	h := s.hubFor(m.threadID)
	threadStatus := store.StatusIdle
	cardStatus := "done"
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "error", "failed":
		threadStatus = store.StatusError
		cardStatus = "error"
	case "cancelled", "canceled":
		cardStatus = "cancelled"
	}
	text := strings.TrimSpace(summary)
	if text != "" {
		if _, err := s.store.AppendMessage(store.AppendMessageParams{
			ThreadID: m.threadID,
			Role:     store.RoleAssistant,
			Provider: store.ProviderACP,
			Content:  text,
		}); err != nil {
			s.logger.Printf("mirror native subagent %s: append summary: %v", subID, err)
		}
	}
	_ = s.store.SetThreadStatus(m.threadID, threadStatus)
	s.updateChildCard(m.cardID, m.parentID, subID, m.threadID, m.title, cardStatus, text)
	s.finishTurn(h, m.turn, m.threadID, provider.StreamEvent{
		Type:     provider.EventDone,
		ThreadID: m.threadID,
		Status:   cardStatus,
	})
	s.endTurn(m.threadID, m.turn)
}

// finishNativeMirrors is the turn-end safety net: any native subagent the
// provider never finalized must not leave a thread stuck on running.
func (s *Server) finishNativeMirrors(parentID string) {
	s.mu.Lock()
	ids := make([]string, 0, len(s.nativeMirrors))
	mirrors := make([]*nativeMirror, 0, len(s.nativeMirrors))
	for subID, m := range s.nativeMirrors {
		if m.parentID != parentID {
			continue
		}
		ids = append(ids, subID)
		mirrors = append(mirrors, m)
	}
	s.mu.Unlock()
	for i, m := range mirrors {
		s.finishNativeMirror(ids[i], m, "done", "")
	}
}

func (s *Server) publishSubagent(task *delegateTask, status, text string) {
	if task.parentID == "" {
		return
	}
	if status == "running" && !task.active() {
		// The task already reached a terminal state (for example a cancellation
		// won) and must not flip back to running in the UI.
		return
	}
	summary := truncateTail(strings.TrimSpace(text), subagentLimit)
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

// CancelTask implements mcp.Delegator. The first terminal transition wins: a
// cancellation that loses the race returns the status that already won.
func (s *Server) CancelTask(_ context.Context, taskID string) (mcp.DelegateStatus, error) {
	s.mu.Lock()
	task := s.tasks[strings.TrimSpace(taskID)]
	s.mu.Unlock()
	if task == nil {
		return mcp.DelegateStatus{}, fmt.Errorf("unknown task: %s", taskID)
	}
	if !task.finish("cancelled", "", "") {
		return task.snapshot(), nil
	}

	// cancelTurn records a pending cancellation when the turn is not armed yet,
	// so a cancellation during the reservation window is never dropped.
	task.cancel()
	s.updateSubagentCard(task, "cancelled", "cancelled")
	s.publishSubagent(task, "cancelled", "cancelled")

	childID := task.childID()
	if childID == "" {
		// Still reserving the child thread: runDelegated reports the terminal
		// status as soon as the turn starts.
		return task.snapshot(), nil
	}
	if p := s.providers[store.ProviderOpenCode]; p != nil {
		if child, err := s.store.GetThread(childID); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), cancelProviderWait)
			_ = p.Cancel(ctx, sessionIDFor(child, store.ProviderOpenCode))
			cancel()
		}
	}
	return task.snapshot(), nil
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

// truncateText keeps at most limit runes from the front. It scans only until
// the cut point instead of converting the whole string to runes.
func truncateText(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit {
		// A string can never hold fewer bytes than runes.
		return text
	}
	if limit <= 3 {
		return text[:byteIndexAfterRunes(text, limit)]
	}
	return text[:byteIndexAfterRunes(text, limit-3)] + "..."
}

// truncateTail keeps the newest runes. A subagent card shows where the child
// ended up, so the tail is the useful part of a long summary.
func truncateTail(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit {
		return text
	}
	count := 0
	for i := len(text); i > 0; {
		_, size := utf8.DecodeLastRuneInString(text[:i])
		i -= size
		count++
		if count == limit {
			return text[i:]
		}
	}
	return text
}

// byteIndexAfterRunes returns the byte offset just past the first n runes.
func byteIndexAfterRunes(text string, n int) int {
	if n <= 0 {
		return 0
	}
	count := 0
	for i := range text {
		if count == n {
			return i
		}
		count++
	}
	return len(text)
}

func firstLine(text string) string {
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		return text[:idx]
	}
	return text
}
