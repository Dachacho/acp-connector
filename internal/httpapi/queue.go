package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const maxQueuedPrompts = 20

// queueMu serializes queue changes through the SQLite commit and SSE snapshot.
// Only queues awaiting automatic dispatch need to stay resident. A fresh
// process has no dispatch permissions, so persisted prompts start paused.
type promptQueue struct {
	items   []provider.QueuedPrompt
	paused  bool
	sendNow string
}

func (s *Server) loadQueueLocked(id string) (*promptQueue, error) {
	if q := s.queues[id]; q != nil {
		return q, nil
	}
	rows, err := s.store.ListQueue(id)
	if err != nil {
		return nil, err
	}
	q := &promptQueue{paused: len(rows) > 0}
	for _, r := range rows {
		item := provider.QueuedPrompt{ID: r.ID, Content: r.Content, Provider: r.Provider, Model: r.Model, CreatedAt: r.CreatedAt}
		if r.ModelMentions != "" {
			if err := json.Unmarshal([]byte(r.ModelMentions), &item.ModelMentions); err != nil {
				return nil, err
			}
		}
		for _, a := range r.Attachments {
			item.Attachments = append(item.Attachments, provider.AttachmentMeta{
				ID: a.ID, Name: a.Name, MimeType: a.MimeType, RelPath: a.RelPath, URL: attachmentURL(id, a.ID),
			})
		}
		q.items = append(q.items, item)
	}
	return q, nil
}

func (q *promptQueue) snapshot() *provider.QueueState {
	return &provider.QueueState{Items: append([]provider.QueuedPrompt{}, q.items...), Paused: q.paused && len(q.items) > 0}
}

func (s *Server) queueState(id string) (*provider.QueueState, error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	q, err := s.loadQueueLocked(id)
	if err != nil {
		return nil, err
	}
	return q.snapshot(), nil
}

func (s *Server) publishLocked(id string, q *promptQueue) *provider.QueueState {
	if len(q.items) == 0 || (q.paused && q.sendNow == "") {
		delete(s.queues, id)
	} else {
		s.queues[id] = q
	}
	state := q.snapshot()
	s.hubFor(id).publish(provider.StreamEvent{Type: provider.EventQueueUpdated, ThreadID: id, Queue: state})
	return state
}

var (
	errQueueFull     = fmt.Errorf("queue is full (max %d prompts)", maxQueuedPrompts)
	errQueueConflict = errors.New("queue conflict")
)

// queueConflictError preserves the user-facing message while matching
// errors.Is(err, errQueueConflict).
type queueConflictError struct{ msg string }

func (e queueConflictError) Error() string { return e.msg }
func (e queueConflictError) Unwrap() error { return errQueueConflict }

func queueConflict(msg string) error { return queueConflictError{msg: msg} }

// Validate the target and arm the replacement under the same lock. A slow
// upload or stale tab must never interrupt the next turn.
func (s *Server) enqueueIfBusy(threadID string, item provider.QueuedPrompt, redirectID string) (*provider.QueueState, error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	q, err := s.loadQueueLocked(threadID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	turn := s.turns[threadID]
	closed := s.closed
	s.mu.Unlock()
	switch {
	case closed || turn == nil:
		return nil, nil
	case turn.snap.Mirrored:
		return nil, queueConflict("cannot queue or redirect a mirrored turn")
	case redirectID != "" && turn.turnID != redirectID:
		return nil, queueConflict("the active turn changed")
	case redirectID != "" && q.sendNow != "":
		return nil, queueConflict("another prompt is already scheduled to run next")
	case len(q.items) >= maxQueuedPrompts:
		return nil, errQueueFull
	}
	row := store.QueuedPrompt{ID: item.ID, Content: item.Content, Provider: item.Provider, Model: item.Model, CreatedAt: item.CreatedAt}
	if len(item.ModelMentions) > 0 {
		data, err := json.Marshal(item.ModelMentions)
		if err != nil {
			return nil, err
		}
		row.ModelMentions = string(data)
	}
	for _, a := range item.Attachments {
		row.Attachments = append(row.Attachments, store.QueueAttachment{ID: a.ID, Name: a.Name, MimeType: a.MimeType, RelPath: a.RelPath})
	}
	if err := s.store.Enqueue(threadID, row); err != nil {
		return nil, err
	}
	q.items = append(q.items, item)
	if redirectID != "" {
		q.sendNow = item.ID
		s.interruptQueuedTurn(threadID, turn)
	}
	return s.publishLocked(threadID, q), nil
}

func (s *Server) interruptQueuedTurn(id string, turn *turnState) {
	s.mu.Lock()
	var question *pendingQuestionState
	if s.turns[id] == turn {
		question = s.questions[id]
		delete(s.questions, id)
	}
	s.mu.Unlock()
	s.cancelQuestionState(question)
	turn.cancel()
}

// Keep the row until AppendMessage commits. A failed launch leaves it in
// place, unless the message was already committed during shutdown.
func (s *Server) dispatchLocked(id string, q *promptQueue, index int) {
	item := q.items[index]
	q.sendNow = ""
	thread, err := s.store.GetThread(id)
	var msg store.Message
	if err == nil {
		name, model := s.resolveThreadProviderModel(thread, item.Provider, item.Model)
		if s.providers[name] == nil {
			err = fmt.Errorf("provider %q unavailable", name)
		} else if err = s.prepareThreadWorktree(context.Background(), thread); err == nil {
			msg, _, err = s.launchPrompt(context.Background(), thread, name, model, item.Content, queueAttachments(item), item.ID, item.ModelMentions)
		}
	}
	if msg.ID != "" {
		q.items = slices.Delete(q.items, index, index+1)
	}
	if errors.Is(err, errTurnRunning) {
		q.sendNow = item.ID
	} else if err != nil {
		s.logger.Printf("dispatch queue %s: %v", id, err)
		q.paused = true
	}
}

func (s *Server) dispatchAfterTurn(id string, clean bool) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	q := s.queues[id]
	if q == nil || s.isClosed() {
		return
	}
	if q.sendNow != "" {
		idx := q.index(q.sendNow)
		if idx < 0 {
			return
		}
		s.dispatchLocked(id, q, idx)
	} else if clean && !q.paused {
		s.dispatchLocked(id, q, 0)
	} else {
		q.paused = true
	}
	s.publishLocked(id, q)
}

func (q *promptQueue) index(id string) int {
	return slices.IndexFunc(q.items, func(item provider.QueuedPrompt) bool { return item.ID == id })
}

// --- REST handlers ------------------------------------------------------

type patchQueueItemRequest struct {
	Content  string `json:"content"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func (s *Server) handleGetQueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	state, err := s.queueState(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, state)
}

var errStaleQueue = errors.New("queue changed, please try again")

// Apply a mutation to the latest queue, then publish the committed state.
// The HTTP response is written after releasing the lock.
func (s *Server) changeQueue(w http.ResponseWriter, r *http.Request, change func(string, *promptQueue, int) error) {
	id, qid := r.PathValue("id"), r.PathValue("qid")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	s.queueMu.Lock()
	q, err := s.loadQueueLocked(id)
	var state *provider.QueueState
	if err == nil {
		idx := q.index(qid)
		if qid != "" && idx < 0 {
			s.queueMu.Unlock()
			writeError(w, http.StatusNotFound, "queued prompt not found")
			return
		}
		err = change(id, q, idx)
		if err == nil {
			state = s.publishLocked(id, q)
		}
	}
	s.queueMu.Unlock()
	if errors.Is(err, errStaleQueue) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (s *Server) handlePatchQueueItem(w http.ResponseWriter, r *http.Request) {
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
	if providerName != "" && !s.knownProvider(providerName) {
		writeError(w, http.StatusBadRequest, "unknown provider: "+providerName)
		return
	}
	model := strings.TrimSpace(req.Model)

	s.changeQueue(w, r, func(id string, q *promptQueue, i int) error {
		item := q.items[i]
		item.Content = content
		if providerName != "" {
			item.Provider = providerName
		}
		if model != "" {
			item.Model = model
		}
		if err := s.store.EditQueued(id, item.ID, content, item.Provider, item.Model); err != nil {
			return err
		}
		q.items[i] = item
		return nil
	})
}

func (s *Server) handleDeleteQueueItem(w http.ResponseWriter, r *http.Request) {
	s.changeQueue(w, r, func(id string, q *promptQueue, i int) error {
		item := q.items[i]
		if err := s.store.RemoveQueued(id, item.ID); err != nil {
			return err
		}
		if q.sendNow == item.ID {
			q.sendNow = ""
		}
		q.items = slices.Delete(q.items, i, i+1)
		s.removeAttachmentFiles(queueAttachments(item))
		return nil
	})
}

func (s *Server) handleClearQueue(w http.ResponseWriter, r *http.Request) {
	s.changeQueue(w, r, func(id string, q *promptQueue, _ int) error {
		if err := s.store.ClearQueue(id); err != nil {
			return err
		}
		for _, item := range q.items {
			s.removeAttachmentFiles(queueAttachments(item))
		}
		*q = promptQueue{}
		return nil
	})
}

func (s *Server) handleReorderQueue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Before []string `json:"before"`
		IDs    []string `json:"ids"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.changeQueue(w, r, func(id string, q *promptQueue, _ int) error {
		if len(req.Before) != len(q.items) || len(req.IDs) != len(q.items) {
			return errStaleQueue
		}
		byID := make(map[string]provider.QueuedPrompt, len(q.items))
		for i, item := range q.items {
			if item.ID != req.Before[i] {
				return errStaleQueue
			}
			byID[item.ID] = item
		}
		items := make([]provider.QueuedPrompt, len(q.items))
		for i, key := range req.IDs {
			item, ok := byID[key]
			if !ok {
				return errStaleQueue
			}
			items[i] = item
			delete(byID, key)
		}
		if err := s.store.ReorderQueue(id, req.IDs); err != nil {
			return err
		}
		q.items = items
		return nil
	})
}

func (s *Server) activeQueueTurn(id string) *turnState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turns[id]
}

func (s *Server) handleResumeQueue(w http.ResponseWriter, r *http.Request) {
	s.changeQueue(w, r, func(id string, q *promptQueue, _ int) error {
		q.paused = false
		if len(q.items) > 0 && q.sendNow == "" && s.activeQueueTurn(id) == nil {
			s.dispatchLocked(id, q, 0)
		}
		return nil
	})
}

func (s *Server) handleSendNow(w http.ResponseWriter, r *http.Request) {
	id, qid := r.PathValue("id"), r.PathValue("qid")
	if _, err := s.store.GetThread(id); err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	s.queueMu.Lock()
	q, err := s.loadQueueLocked(id)
	if err != nil {
		s.queueMu.Unlock()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	i := q.index(qid)
	if i < 0 {
		s.queueMu.Unlock()
		writeError(w, http.StatusNotFound, "queued prompt not found")
		return
	}
	turn := s.activeQueueTurn(id)
	if turn != nil {
		q.sendNow = qid
		s.queues[id] = q
		s.interruptQueuedTurn(id, turn)
	} else {
		s.dispatchLocked(id, q, i)
		s.publishLocked(id, q)
	}
	dispatched := q.index(qid) < 0
	s.queueMu.Unlock()
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "dispatched": dispatched})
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
