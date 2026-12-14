package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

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

	ctx, turn, err := s.reserveTurn(child.ID, store.ProviderOpenCode, child.ActiveModel, true)
	if err != nil {
		s.logger.Printf("mirror child session %s: begin turn: %v", sessionID, err)
		_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
		return
	}

	releaseWorkspace := s.watchWorkspace(child.CWD)
	cardID := s.persistChildCard(parent.ID, sessionID, child.ID, title)
	s.publishChildCard(parent.ID, sessionID, child.ID, title, "running", "")
	if !s.spawn(func() {
		defer releaseWorkspace()
		s.watchChildSession(ctx, turn, child, sessionID, cardID, parent.ID, title)
	}) {
		releaseWorkspace()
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
