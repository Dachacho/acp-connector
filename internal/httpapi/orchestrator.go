package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	subagentLimit = 280
	summaryLimit  = 2000
	// cancelReleaseWait must outlast every provider's own cancel bound (ACP
	// waits 10s for the agent, OpenCode 3s cancel + 3s drain) so Stop
	// normally returns with the slot already free.
	cancelReleaseWait  = 15 * time.Second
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
)

type sendMessageRequest struct {
	ModelMentions       []provider.ModelMention `json:"modelMentions"`
	RedirectTurnID      string                  `json:"redirectTurnId"`
	Content             string                  `json:"content"`
	Provider            string                  `json:"provider"`
	ActiveProvider      string                  `json:"active_provider"`
	ActiveProviderCamel string                  `json:"activeProvider"`
	Model               string                  `json:"model"`
	ActiveModel         string                  `json:"active_model"`
	ActiveModelCamel    string                  `json:"activeModel"`
	Attachments         []attachmentInput       `json:"attachments"`
}

// resolveThreadProviderModel falls back to the thread's active provider and
// model when a request or queued item leaves them unset.
func (s *Server) resolveThreadProviderModel(thread *store.Thread, providerName, model string) (string, string) {
	if !s.knownProvider(providerName) {
		providerName = thread.ActiveProvider
	}
	if model == "" {
		if providerName == thread.ActiveProvider {
			model = thread.ActiveModel
		}
		if model == "" {
			model = defaultModel(providerName)
		}
	}
	return providerName, model
}

// prepareThreadWorktree makes a thread's worktree usable before a prompt runs:
// a resolved worktree thread gets its worktree recreated, and a worktree
// directory that vanished is an error. Immediate and queued sends share it.
func (s *Server) prepareThreadWorktree(ctx context.Context, thread *store.Thread) error {
	if thread.Resolved && thread.WorktreeBranch != nil {
		newBase, err := s.recreateThreadWorktree(ctx, thread)
		if err != nil {
			return err
		}
		if newBase != "" {
			thread.WorktreeBase = &newBase
		}
	}
	if worktreeMissing(thread) {
		return errors.New("Worktree directory is missing: " + thread.CWD)
	}
	return nil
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

	if err := s.prepareThreadWorktree(r.Context(), thread); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	providerName := firstNonEmpty(req.Provider, req.ActiveProvider, req.ActiveProviderCamel, thread.ActiveProvider)
	if !s.knownProvider(providerName) {
		writeError(w, http.StatusBadRequest, "unknown provider: "+providerName)
		return
	}
	model := firstNonEmpty(req.Model, req.ActiveModel, req.ActiveModelCamel)
	providerName, model = s.resolveThreadProviderModel(thread, providerName, model)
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

	if req.RedirectTurnID != "" {
		item := queuedPrompt(content, providerName, model, attachmentMetas(attachments))
		item.ModelMentions = req.ModelMentions
		queued, err := s.enqueueIfBusy(id, item, req.RedirectTurnID)
		if err != nil {
			writeError(w, queueErrorStatus(err), err.Error())
			return
		}
		if queued == nil {
			writeError(w, http.StatusConflict, "turn has ended")
			return
		}
		keepAttachments = true
		writeJSON(w, http.StatusAccepted, map[string]any{"redirected": true, "item": item})
		return
	}

	// A running turn turns this POST into an enqueue. If the slot frees in the
	// race window, retry the start instead of stranding the prompt in a queue.
	for attempt := 0; attempt < 3; attempt++ {
		userMsg, newTitle, err := s.launchTurn(r.Context(), thread, providerName, model, content, attachments, req.ModelMentions...)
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
		item.ModelMentions = req.ModelMentions
		queued, queueErr := s.enqueueIfBusy(id, item, "")
		if queueErr != nil {
			writeError(w, queueErrorStatus(queueErr), queueErr.Error())
			return
		}
		if queued == nil {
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
		state := queued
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

// queueErrorStatus maps expected enqueue failures to client errors and leaves
// unexpected store errors as 500.
func queueErrorStatus(err error) int {
	switch {
	case errors.Is(err, errQueueFull):
		return http.StatusBadRequest
	case errors.Is(err, errQueueConflict):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

// launchTurn reserves a turn slot and starts the shared send path: auto-title,
// reopen, provider/model persistence, handoff, user-message append, slash
// expansion, and the runTurn goroutine. Immediate sends, queued dispatches, and
// send-now all flow through here so they behave identically.
func (s *Server) launchTurn(reqCtx context.Context, thread *store.Thread, providerName, model, content string, attachments []store.Attachment, mentions ...provider.ModelMention) (store.Message, string, error) {
	return s.launchPrompt(reqCtx, thread, providerName, model, content, attachments, "", mentions)
}

func (s *Server) launchPrompt(reqCtx context.Context, thread *store.Thread, providerName, model, content string, attachments []store.Attachment, queueID string, mentions []provider.ModelMention) (store.Message, string, error) {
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
	return s.launchReservedPrompt(ctx, turn, thread, providerName, model, content, attachments, queueID, nil, mentions)
}

// launchReservedPrompt runs the shared send pipeline on a turn slot already
// reserved by the caller. Edit & resend truncates the transcript while holding
// the reservation so no concurrent send can interleave between truncate and
// launch. beforeRun, when non-nil, publishes after the user message is
// persisted and before the provider goroutine starts.
func (s *Server) launchReservedPrompt(ctx context.Context, turn *turnState, thread *store.Thread, providerName, model, content string, attachments []store.Attachment, queueID string, beforeRun func(), mentions []provider.ModelMention) (store.Message, string, error) {
	threadID := thread.ID

	// Coalesce the placeholder-title, reopen, and provider/model writes into a
	// single UpdateThread so the hot path pays one SQLite write, not three.
	var (
		updates         store.UpdateThreadParams
		newTitle        string
		providerChanged bool
	)
	// The first user message names a placeholder thread (and the sidebar hears
	// about it over SSE). Later messages never overwrite a real title. An
	// image-only message still needs a useful label.
	if isPlaceholderTitle(thread.Title) {
		derived := deriveTitle(content)
		if derived == "" && len(attachments) > 0 {
			derived = attachmentTitleFallback
		}
		if derived != "" {
			newTitle = derived
			updates.Title = &newTitle
		}
	}
	// Sending a message to a resolved thread automatically reopens it.
	if thread.Resolved {
		reopen := false
		updates.Resolved = &reopen
		if thread.WorktreeBranch != nil && thread.WorktreeBase != nil {
			base := *thread.WorktreeBase
			updates.WorktreeBase = &base
		}
	}
	// Mid-thread provider/model switches persist before the handoff is built.
	if providerName != thread.ActiveProvider || model != thread.ActiveModel {
		providerChanged = true
		updates.ActiveProvider = &providerName
		updates.ActiveModel = &model
	}
	if updates.Title != nil || updates.Resolved != nil || updates.ActiveProvider != nil || updates.WorktreeBase != nil {
		updated, updateErr := s.store.UpdateThread(threadID, updates)
		if updateErr != nil {
			if providerChanged {
				s.endTurn(threadID, turn)
				return store.Message{}, "", updateErr
			}
			if updates.Title != nil {
				s.logger.Printf("auto title: %v", updateErr)
			}
			if updates.Resolved != nil {
				s.logger.Printf("reopen thread: %v", updateErr)
			}
			newTitle = ""
		} else {
			thread = updated
			if updates.Title != nil {
				s.hubFor(threadID).publish(provider.StreamEvent{
					Type:     provider.EventThreadUpdated,
					ThreadID: threadID,
					Summary:  newTitle,
				})
			}
		}
	}

	// The handoff must be built before appending the new prompt so the prompt
	// itself is not repeated inside <context_handoff>.
	handoff, err := s.store.BuildDeltaHandoff(threadID, providerName, 0)
	if err != nil {
		s.endTurn(threadID, turn)
		return store.Message{}, "", err
	}
	// Recovery history and the normal delta share one bounded context budget.
	recoveryBudget := store.DefaultHandoffChars
	if handoff != "" {
		recoveryBudget -= utf8.RuneCountInString(handoff)
	}
	if recoveryBudget < 0 {
		recoveryBudget = 0
	}

	userMsg, err := s.store.AppendMessage(store.AppendMessageParams{
		QueueID:     queueID,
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
		TurnID:      turn.turnID,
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
	prompt := expandSlashPrompt(thread.CWD, promptText) + routingNote(content, mentions)
	if handoff != "" {
		prompt = handoff + prompt
	}

	if beforeRun != nil {
		beforeRun()
	}
	images := s.imageAttachments(attachments)
	if !s.spawn(func() {
		s.runTurn(ctx, turn, thread, providerName, model, prompt, userMsg.Seq, recoveryBudget, images)
	}) {
		s.endTurn(threadID, turn)
		return *userMsg, "", errServerClosed
	}
	return *userMsg, newTitle, nil
}

// beginTurn reserves a turn slot for exactly one thread. The shared mutex only
// guards the map: it is never held across provider I/O, so turns in different
// threads run and stream fully in parallel. A server that is shutting down
// rejects new turns.
func (s *Server) beginTurn(threadID, providerName, model string) (context.Context, *turnState, error) {
	return s.reserveTurn(threadID, providerName, model, false)
}

func (s *Server) reserveTurn(threadID, providerName, model string, mirrored bool) (context.Context, *turnState, error) {
	s.checkpoints.gate.RLock()
	defer s.checkpoints.gate.RUnlock()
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
			Mirrored:  mirrored,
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
	userSeq, recoveryBudget int,
	attachments []provider.ImageAttachment,
) {
	// clean drives auto-dispatch: only a completed turn (err == nil) may start
	// the next queued prompt. Cancel and error park the queue instead.
	clean := false
	// Registered first so it runs last (defers are LIFO): endTurn releases the
	// slot before the next queued turn tries to reserve it.
	defer func() {
		s.dispatchAfterTurn(thread.ID, clean)
		// Results of delegated tasks that finished during this turn.
		s.deliverWakes(thread.ID)
	}()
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
			if childID, timing := s.mirrorNativeSubagent(thread, providerName, event); childID != "" {
				// The mirror is a real thread now, so the card opens like a
				// delegated child instead of staying a read-only chip.
				event.ChildThreadID = childID
				event.SubagentTiming = timing
				event.Native = false
			}
		}
		if event.Type == provider.EventUsage && event.Usage != nil {
			s.trackUsage(thread.ID, providerName, model, event.Usage)
		}
		s.trackProviderQuestion(thread.ID, s.providers[providerName], event)
		s.publishTurnEvent(h, turn, event, thread.ID)
	}

	p := s.providers[providerName]
	savedSessionID, syncedSeq := s.providerSession(thread, providerName)
	params := provider.SendParams{
		ThreadID:    thread.ID,
		SessionID:   savedSessionID,
		CWD:         thread.CWD,
		Model:       model,
		Prompt:      prompt,
		Attachments: attachments,
		Busy:        s.mcpBusy(thread.ID),
	}
	if cp, ok := p.(provider.CapableProvider); ok {
		if cp.Capabilities().SupportsMCP {
			params.MCPURL = s.mcpURL(thread.ID)
		}
	} else if providerName == store.ProviderACP {
		params.MCPURL = s.mcpURL(thread.ID)
	}
	if recoveryBudget > 0 && syncedSeq > 0 {
		// Any provider whose saved session vanished (vanished Codex rollout,
		// restarted ACP child, purged OpenCode session) can lazily replay the
		// prefix it had already consumed while staying inside the 16k budget.
		upTo := syncedSeq
		params.RecoverContext = func() (string, error) {
			return s.store.BuildHistoryHandoff(thread.ID, upTo, recoveryBudget)
		}
	}

	sessionID, finalText, summaries, err := s.sendWithCheckpoint(ctx, p, params, emit, userSeq)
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

	s.persistTurnOutput(thread.ID, providerName, model, userSeq, finalText, summaries)
	_ = s.store.SetThreadStatus(thread.ID, store.StatusIdle)
	clean = true
	s.finishTurn(h, turn, thread.ID, provider.StreamEvent{Type: provider.EventDone, ThreadID: thread.ID, Status: "done"})
}

// persistTurnOutput appends the assistant answer and tool summaries, then
// advances providerName's synced cursor through the last persisted row.
func (s *Server) persistTurnOutput(threadID, providerName, model string, lastSeq int, finalText string, summaries []string) {
	if strings.TrimSpace(finalText) != "" {
		assistant, err := s.store.AppendMessage(store.AppendMessageParams{
			ThreadID: threadID,
			Role:     store.RoleAssistant,
			Provider: providerName,
			Model:    model,
			Content:  finalText,
		})
		if err != nil {
			s.logger.Printf("persist assistant message: %v", err)
		} else {
			lastSeq = assistant.Seq
		}
	}
	for _, summary := range summaries {
		if strings.TrimSpace(summary) == "" {
			continue
		}
		row, err := s.store.AppendMessage(store.AppendMessageParams{
			ThreadID: threadID,
			Role:     store.RoleToolSummary,
			Provider: providerName,
			Model:    model,
			Content:  summary,
		})
		if err != nil {
			s.logger.Printf("persist tool summary: %v", err)
			continue
		}
		lastSeq = row.Seq
	}
	if lastSeq > 0 {
		_ = s.store.SetSyncedSeq(threadID, providerName, lastSeq)
	}
}

func (s *Server) cancelReleaseWait() time.Duration {
	if s.cancelWait > 0 {
		return s.cancelWait
	}
	return cancelReleaseWait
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
	// Stop means the user took over: finished children must not restart it.
	s.suppressWakes(id)
	// ...and delegated work it started must not keep running (and spending)
	// behind the user's back.
	s.cancelDelegatedTasks(id)

	if turn != nil {
		turn.cancel()
	}
	if p := s.providers[thread.ActiveProvider]; p != nil {
		sid, _ := s.providerSession(thread, thread.ActiveProvider)
		cancelCtx, cancel := context.WithTimeout(context.Background(), cancelProviderWait)
		_ = p.Cancel(cancelCtx, sid)
		cancel()
	}
	if turn != nil {
		// Wait (bounded) for the provider goroutine to give the turn slot back
		// and persist the terminal status, so an immediate resend is accepted
		// instead of racing into a 409. runTurn normally publishes the terminal
		// event itself; finishTurn makes this a one-time safety net.
		if wait := s.cancelReleaseWait(); !turn.waitReleased(wait) {
			// The provider ignored the cancel. Settle the UI anyway; the slot
			// stays reserved (a resend is queued) until the provider returns.
			s.logger.Printf("cancel %s: provider still running after %s", id, wait)
		}
		s.finishTurn(s.hubFor(id), turn, id, provider.StreamEvent{
			Type:     provider.EventDone,
			ThreadID: id,
			Status:   "cancelled",
		})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

// cancelDelegatedTasks cancels every running delegated task under parentID,
// including tasks those children delegated in turn, so a Stop on the parent
// halts the whole tree.
func (s *Server) cancelDelegatedTasks(parentID string) {
	visited := map[string]struct{}{parentID: {}}
	pending := []string{parentID}
	for len(pending) > 0 {
		threadID := pending[0]
		pending = pending[1:]

		s.mu.Lock()
		var running []*delegateTask
		for _, task := range s.tasks {
			if task.parentID == threadID && task.active() {
				running = append(running, task)
			}
		}
		s.mu.Unlock()

		for _, task := range running {
			if childID := task.childID(); childID != "" {
				if _, seen := visited[childID]; !seen {
					visited[childID] = struct{}{}
					pending = append(pending, childID)
				}
			}
			if _, err := s.CancelTask(context.Background(), task.id); err != nil {
				s.logger.Printf("cancel %s: delegated task %s: %v", parentID, task.id, err)
			}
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

	view := r.URL.Query().Get("view")
	if view != "summary" && view != "files" {
		writeError(w, http.StatusBadRequest, "view must be summary or files")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), defaultGitTimeout)
	defer cancel()
	baseRef := ""
	if thread.WorktreeBranch != nil {
		if thread.WorktreeBase != nil {
			baseRef = *thread.WorktreeBase
		}
		if baseRef == "" {
			// Older worktrees predate storage of the source commit.
			for _, ref := range []string{"refs/remotes/origin/HEAD", "main", "master"} {
				if commit, err := runGit(ctx, thread.CWD, "rev-parse", "--verify", "--quiet", ref); err == nil && commit != "" {
					baseRef = commit
					break
				}
			}
		}
	}

	files, truncated, err := gitDiffFilesAgainst(ctx, thread.CWD, baseRef, view == "files")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	response := map[string]any{"truncated": truncated}
	if view == "files" {
		response["files"] = files
	} else {
		var added, deleted int
		for _, file := range files {
			added += file.Added
			deleted += file.Deleted
		}
		response["added"], response["deleted"] = added, deleted
	}
	writeJSON(w, http.StatusOK, response)
}

func routingNote(content string, mentions []provider.ModelMention) string {
	if len(mentions) == 0 {
		return ""
	}
	present := map[string]bool{}
	for token := range strings.FieldsSeq(content) {
		if strings.HasPrefix(token, "@") {
			present[strings.TrimRight(token, ",.!?:;)]}")] = true
		}
	}
	var refs []string
	for _, m := range mentions {
		if !present[m.Token] || !strings.HasPrefix(m.Token, "@") || m.Provider == "" || m.Model == "" {
			continue
		}
		delete(present, m.Token)
		refs = append(refs, fmt.Sprintf(`%s -> provider=%q, model=%q`, m.Token, m.Provider, m.Model))
	}
	if len(refs) == 0 {
		return ""
	}
	return "\n\n[Model references: " + strings.Join(refs, "; ") + "]"
}
