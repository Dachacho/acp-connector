package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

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
	timing := provider.SubagentTiming{StartedAt: child.CreatedAt}
	cardID := s.persistChildCard(parent.ID, sessionID, child.ID, title, timing)
	s.publishSubagentCard(parent.ID, sessionID, child.ID, title, child.ActiveProvider, child.ActiveModel, "running", "", timing)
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

	s.persistTurnOutput(child.ID, store.ProviderOpenCode, child.ActiveModel, 0, finalText, summaries)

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
	timing := provider.SubagentTiming{StartedAt: child.CreatedAt, FinishedAt: time.Now().UnixMilli()}
	s.updateChildCard(cardID, parentID, sessionID, child.ID, title, status, summary, timing)

	terminal := provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: status}
	if status == "error" {
		terminal = provider.StreamEvent{Type: provider.EventError, ThreadID: child.ID, Error: err.Error()}
	}
	s.finishTurn(h, turn, child.ID, terminal)
}

// newSubagentCard builds the persisted JSON card content for a child.
func newSubagentCard(taskID, childThreadID, title, providerName, model, status, summary string, timing provider.SubagentTiming) subagentCard {
	return subagentCard{
		Kind:           "subagent",
		TaskID:         taskID,
		ChildThreadID:  childThreadID,
		Title:          title,
		Status:         status,
		Summary:        truncateTail(strings.TrimSpace(summary), subagentLimit),
		Provider:       providerName,
		Model:          model,
		SubagentTiming: timing,
	}
}

// storeSubagentCard appends the parent-thread card message when cardID is
// empty, or rewrites that message otherwise, returning its message id.
func (s *Server) storeSubagentCard(cardID, parentID string, card subagentCard) string {
	data, err := json.Marshal(card)
	if err != nil {
		return cardID
	}
	if cardID != "" {
		if err := s.store.UpdateMessageContent(cardID, string(data)); err != nil && !errors.Is(err, sql.ErrNoRows) {
			// ErrNoRows is expected when the parent thread was deleted while the
			// child was finishing; the cascade removed its card message.
			s.logger.Printf("update subagent card: %v", err)
		}
		return cardID
	}
	msg, err := s.store.AppendMessage(store.AppendMessageParams{
		ThreadID: parentID,
		Role:     store.RoleSystem,
		Content:  string(data),
	})
	if err != nil {
		s.logger.Printf("persist subagent card: %v", err)
		return ""
	}
	return msg.ID
}

// publishSubagentCard emits a subagent_update for a child card. When the
// parent turn is active the event also updates its snapshot; after the turn
// ends it goes straight to the hub so the card still flips.
func (s *Server) publishSubagentCard(parentID, toolID, childThreadID, title, providerName, model, status, summary string, timing provider.SubagentTiming) {
	if parentID == "" {
		return
	}
	event := provider.StreamEvent{
		SubagentTiming: timing,
		Type:           provider.EventSubagent,
		ThreadID:       parentID,
		ToolID:         toolID,
		ToolName:       title,
		Status:         status,
		Summary:        truncateTail(strings.TrimSpace(summary), subagentLimit),
		ChildThreadID:  childThreadID,
		Provider:       providerName,
		Model:          model,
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

// childCardIdentity resolves the provider/model a mirrored child targets so
// persisted and live subagent cards can show its icon and model label.
func (s *Server) childCardIdentity(childThreadID string) (string, string) {
	if strings.TrimSpace(childThreadID) == "" {
		return "", ""
	}
	child, err := s.store.GetThread(childThreadID)
	if err != nil {
		return "", ""
	}
	return child.ActiveProvider, child.ActiveModel
}

// persistChildCard appends the parent-thread card for a mirrored child and
// returns its message id so the terminal status can rewrite it.
func (s *Server) persistChildCard(parentID, sessionID, childThreadID, title string, timing provider.SubagentTiming) string {
	providerName, model := s.childCardIdentity(childThreadID)
	return s.storeSubagentCard("", parentID, newSubagentCard(sessionID, childThreadID, title, providerName, model, "running", "", timing))
}

// updateChildCard rewrites the persisted card and publishes the terminal
// subagent_update so the live card flips too.
func (s *Server) updateChildCard(cardID, parentID, sessionID, childThreadID, title, status, summary string, timing provider.SubagentTiming) {
	providerName, model := s.childCardIdentity(childThreadID)
	if cardID != "" {
		s.storeSubagentCard(cardID, parentID, newSubagentCard(sessionID, childThreadID, title, providerName, model, status, summary, timing))
	}
	s.publishSubagentCard(parentID, sessionID, childThreadID, title, providerName, model, status, summary, timing)
}
