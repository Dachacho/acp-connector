package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// maxQueuedPrompts bounds the in-memory per-thread FIFO so a client (or a
// misbehaving automation) cannot pin unbounded prompt text in RAM.
const maxQueuedPrompts = 20

// promptQueue is one thread's in-memory follow-up queue. Every field is guarded
// by Server.mu; it is never persisted (a daemon restart drops it by design).
type promptQueue struct {
	items  []provider.QueuedPrompt
	paused bool
	// sendNow names an item that must run next even if the queue is paused.
	sendNow string
}

// empty reports whether the queue holds nothing worth keeping in the map.
func (q *promptQueue) empty() bool {
	return q == nil || (len(q.items) == 0 && !q.paused && q.sendNow == "")
}

// queueStateLocked returns a copy of the queue for publishing or REST output.
// The Items slice is always non-nil so JSON serializes `items: []`.
func queueStateLocked(q *promptQueue) *provider.QueueState {
	items := make([]provider.QueuedPrompt, 0)
	paused := false
	if q != nil {
		items = append(items, q.items...)
		paused = q.paused
	}
	return &provider.QueueState{Items: items, Paused: paused}
}

// queueState returns the current queue snapshot for a thread.
func (s *Server) queueState(threadID string) *provider.QueueState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return queueStateLocked(s.queues[threadID])
}

// queueSnapshot returns nil when the queue is empty and unpaused, so GET thread
// can omit the field entirely in the common case.
func (s *Server) queueSnapshot(threadID string) *provider.QueueState {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[threadID]
	if q.empty() {
		return nil
	}
	return queueStateLocked(q)
}

// publishQueueState fans a queue snapshot out to every open tab of the thread.
func (s *Server) publishQueueState(threadID string, state *provider.QueueState) {
	if state == nil {
		state = &provider.QueueState{Items: []provider.QueuedPrompt{}}
	}
	s.hubFor(threadID).publish(provider.StreamEvent{
		Type:     provider.EventQueueUpdated,
		ThreadID: threadID,
		Queue:    state,
	})
}

func (s *Server) publishQueue(threadID string) {
	s.publishQueueState(threadID, s.queueState(threadID))
}

// pruneQueueLocked drops an empty queue so the map cannot accumulate dead
// entries for idle threads.
func (s *Server) pruneQueueLocked(threadID string) {
	if s.queues[threadID].empty() {
		delete(s.queues, threadID)
	}
}

var errQueueFull = fmt.Errorf("queue is full (max %d prompts)", maxQueuedPrompts)

// Validate the target and arm the replacement under the same lock. A slow
// upload or stale tab must never interrupt the next turn.
func (s *Server) enqueueIfBusy(threadID string, item provider.QueuedPrompt, redirectID string) (bool, error) {
	s.mu.Lock()
	turn := s.turns[threadID]
	q := s.queues[threadID]
	switch {
	case s.closed || turn == nil:
		s.mu.Unlock()
		return false, nil
	case turn.snap.Mirrored:
		s.mu.Unlock()
		return false, errors.New("cannot queue or redirect a mirrored turn")
	case redirectID != "" && turn.turnID != redirectID:
		s.mu.Unlock()
		return false, errors.New("the active turn changed")
	case redirectID != "" && q != nil && q.sendNow != "":
		s.mu.Unlock()
		return false, errors.New("another prompt is already scheduled to run next")
	case q != nil && len(q.items) >= maxQueuedPrompts:
		s.mu.Unlock()
		return false, errQueueFull
	}
	if q == nil {
		q = &promptQueue{}
		s.queues[threadID] = q
	}
	q.items = append(q.items, item)
	var question *pendingQuestionState
	if redirectID != "" {
		q.sendNow = item.ID
		question = s.questions[threadID]
		delete(s.questions, threadID)
	}
	s.mu.Unlock()

	s.publishQueue(threadID)
	if redirectID != "" {
		s.cancelQuestionState(question)
		turn.cancel()
	}
	return true, nil
}

// nextQueuedLocked removes and returns the item to dispatch. An armed send-now
// item always wins (even after a failure); otherwise the head is popped only on
// a clean completion when the queue is not paused.
func nextQueuedLocked(q *promptQueue, clean bool) (provider.QueuedPrompt, bool) {
	if q == nil {
		return provider.QueuedPrompt{}, false
	}
	if q.sendNow != "" {
		for i, item := range q.items {
			if item.ID == q.sendNow {
				q.items = append(q.items[:i], q.items[i+1:]...)
				q.sendNow = ""
				return item, true
			}
		}
		q.sendNow = ""
	}
	if !clean || q.paused || len(q.items) == 0 {
		return provider.QueuedPrompt{}, false
	}
	item := q.items[0]
	q.items = q.items[1:]
	return item, true
}

// requeueFront restores an item whose dispatch could not start. sendNow parks
// it for the next completion; otherwise the queue is paused at its head.
func (s *Server) requeueFront(threadID string, item provider.QueuedPrompt, sendNow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[threadID]
	if q == nil {
		q = &promptQueue{}
		s.queues[threadID] = q
	}
	q.items = append([]provider.QueuedPrompt{item}, q.items...)
	if sendNow {
		q.sendNow = item.ID
	} else {
		q.paused = true
	}
}

// dispatchQueued starts a queued item as a normal turn. The item was already
// removed from the queue by the caller. If the slot is no longer free (another
// turn raced in) or startup fails, the prompt is restored, never dropped.
func (s *Server) dispatchQueued(threadID string, item provider.QueuedPrompt) {
	if s.isClosed() {
		s.requeueFront(threadID, item, false)
		s.publishQueue(threadID)
		return
	}
	thread, err := s.store.GetThread(threadID)
	if err != nil {
		// The thread (and its queue) went away while we held the item.
		s.removeAttachmentFiles(queueAttachments(item))
		return
	}
	providerName, model := resolveThreadProviderModel(thread, item.Provider, item.Model)
	if s.providers[providerName] == nil {
		// The provider disappeared while the prompt sat in the queue. Restore
		// the item instead of starting a turn that would panic in runTurn.
		s.requeueFront(threadID, item, false)
		s.publishQueue(threadID)
		return
	}
	if _, _, err := s.launchTurn(context.Background(), thread, providerName, model, item.Content, queueAttachments(item)); err != nil {
		s.requeueFront(threadID, item, errors.Is(err, errTurnRunning))
		s.publishQueue(threadID)
	}
}

// dispatchAfterTurn runs exactly once after a turn releases its slot. On a
// clean completion it dispatches the head of an unpaused queue; after a cancel
// or error it parks the queue so prompts are never auto-sent over a failure.
func (s *Server) dispatchAfterTurn(threadID string, clean bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if _, gone := s.deleted[threadID]; gone {
		s.mu.Unlock()
		return
	}
	q := s.queues[threadID]
	if q == nil {
		s.mu.Unlock()
		return
	}
	item, ok := nextQueuedLocked(q, clean)
	if ok {
		state := queueStateLocked(q)
		s.pruneQueueLocked(threadID)
		s.mu.Unlock()
		s.publishQueueState(threadID, state)
		s.dispatchQueued(threadID, item)
		return
	}
	if !clean && q.sendNow == "" && len(q.items) > 0 && !q.paused {
		q.paused = true
		state := queueStateLocked(q)
		s.mu.Unlock()
		s.publishQueueState(threadID, state)
		return
	}
	s.mu.Unlock()
}

// --- REST handlers ------------------------------------------------------

type patchQueueItemRequest struct {
	Content  string `json:"content"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// handleGetQueue implements GET /api/threads/{id}/queue.
func (s *Server) handleGetQueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	writeJSON(w, http.StatusOK, s.queueState(id))
}

// handlePatchQueueItem implements PATCH /api/threads/{id}/queue/{qid}.
func (s *Server) handlePatchQueueItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	qid := r.PathValue("qid")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	var req patchQueueItemRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeError(w, http.StatusBadRequest, "content is required")
		return
	}
	providerName := strings.TrimSpace(req.Provider)
	if providerName != "" && !knownProvider(providerName) {
		writeError(w, http.StatusBadRequest, "unknown provider: "+providerName)
		return
	}
	model := strings.TrimSpace(req.Model)

	s.mu.Lock()
	q := s.queues[id]
	found := false
	if q != nil {
		for i := range q.items {
			if q.items[i].ID != qid {
				continue
			}
			q.items[i].Content = content
			if providerName != "" {
				q.items[i].Provider = providerName
			}
			if model != "" {
				q.items[i].Model = model
			}
			found = true
			break
		}
	}
	state := queueStateLocked(q)
	s.mu.Unlock()

	if !found {
		writeError(w, http.StatusNotFound, "queued prompt not found")
		return
	}
	s.publishQueueState(id, state)
	writeJSON(w, http.StatusOK, state)
}

// handleDeleteQueueItem implements DELETE /api/threads/{id}/queue/{qid}.
func (s *Server) handleDeleteQueueItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	qid := r.PathValue("qid")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	s.mu.Lock()
	q := s.queues[id]
	found := false
	var removed provider.QueuedPrompt
	if q != nil {
		for i := range q.items {
			if q.items[i].ID != qid {
				continue
			}
			removed = q.items[i]
			q.items = append(q.items[:i], q.items[i+1:]...)
			found = true
			break
		}
		if q.sendNow == qid {
			q.sendNow = ""
		}
		if len(q.items) == 0 {
			q.paused = false
		}
	}
	state := queueStateLocked(q)
	s.pruneQueueLocked(id)
	s.mu.Unlock()

	if !found {
		writeError(w, http.StatusNotFound, "queued prompt not found")
		return
	}
	s.removeAttachmentFiles(queueAttachments(removed))
	s.publishQueueState(id, state)
	writeJSON(w, http.StatusOK, state)
}

// handleClearQueue implements DELETE /api/threads/{id}/queue.
func (s *Server) handleClearQueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	s.mu.Lock()
	q := s.queues[id]
	var removed []provider.QueuedPrompt
	if q != nil {
		removed = append(removed, q.items...)
	}
	delete(s.queues, id)
	s.mu.Unlock()
	for _, item := range removed {
		s.removeAttachmentFiles(queueAttachments(item))
	}
	state := &provider.QueueState{Items: []provider.QueuedPrompt{}}
	s.publishQueueState(id, state)
	writeJSON(w, http.StatusOK, state)
}

// handleResumeQueue implements POST /api/threads/{id}/queue/resume.
func (s *Server) handleResumeQueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	s.mu.Lock()
	q := s.queues[id]
	if q != nil {
		q.paused = false
	}
	var item provider.QueuedPrompt
	dispatch := false
	if q != nil && s.turns[id] == nil && len(q.items) > 0 {
		item = q.items[0]
		q.items = q.items[1:]
		dispatch = true
	}
	state := queueStateLocked(q)
	s.pruneQueueLocked(id)
	s.mu.Unlock()

	s.publishQueueState(id, state)
	if dispatch {
		s.dispatchQueued(id, item)
	}
	writeJSON(w, http.StatusOK, state)
}

// handleSendNow implements POST /api/threads/{id}/queue/{qid}/send-now. It pops
// the chosen item ahead of the FIFO, cancels any active turn so it can run next,
// and dispatches immediately when the thread is already idle.
func (s *Server) handleSendNow(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	qid := r.PathValue("qid")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	s.mu.Lock()
	q := s.queues[id]
	found := false
	if q != nil {
		for i := range q.items {
			if q.items[i].ID == qid {
				q.sendNow = qid
				found = true
				break
			}
		}
	}
	turn := s.turns[id]
	s.mu.Unlock()

	if !found {
		writeError(w, http.StatusNotFound, "queued prompt not found")
		return
	}

	if turn != nil {
		// Cancelling ends the active turn with a failure; dispatchAfterTurn
		// consumes the armed send-now item next, even though the queue is
		// paused on cancel. The provider interrupts itself in Send's cancel
		// path and drains the run's tail before releasing the slot, so no
		// second interrupt is needed here.
		s.cancelPendingQuestion(id)
		turn.cancel()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "dispatched": false})
		return
	}

	s.mu.Lock()
	q = s.queues[id]
	if q == nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "dispatched": false})
		return
	}
	item, ok := nextQueuedLocked(q, false)
	state := queueStateLocked(q)
	s.pruneQueueLocked(id)
	s.mu.Unlock()
	if !ok {
		// A concurrent turn started and already consumed the armed item.
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "dispatched": false})
		return
	}
	s.publishQueueState(id, state)
	s.dispatchQueued(id, item)
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "dispatched": true})
}

// queueAttachments converts a queued item's metadata back into store rows so a
// later dispatch can persist the same attachment files on the message.
func queueAttachments(item provider.QueuedPrompt) []store.Attachment {
	if len(item.Attachments) == 0 {
		return nil
	}
	atts := make([]store.Attachment, 0, len(item.Attachments))
	for _, meta := range item.Attachments {
		atts = append(atts, store.Attachment{
			ID:       meta.ID,
			Name:     meta.Name,
			MimeType: meta.MimeType,
			RelPath:  meta.RelPath,
		})
	}
	return atts
}

// queuedPrompt returns a fresh queue item with a stable id.
func queuedPrompt(content, providerName, model string, attachments []provider.AttachmentMeta) provider.QueuedPrompt {
	return provider.QueuedPrompt{
		ID:          "q_" + shortID(),
		Content:     content,
		Provider:    providerName,
		Model:       model,
		CreatedAt:   time.Now().UnixMilli(),
		Attachments: attachments,
	}
}
