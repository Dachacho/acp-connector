package httpapi

import (
	"context"
	"fmt"
	"strings"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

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
	// provider is the parent's provider (acp or codex): the mirror belongs to
	// whichever agent declared the subagent, not to ACP by default.
	provider string
	turn     *turnState
	tools    map[string]struct{}
	// done marks a terminal mirror that stays registered until its parent turn
	// ends. Codex can repeat the terminal signal (collab call and subagent
	// activity); recreating the mirror would duplicate the child thread.
	done bool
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
func (s *Server) mirrorNativeSubagent(parent *store.Thread, providerName string, event provider.StreamEvent) string {
	if parent == nil {
		return ""
	}
	subID := strings.TrimSpace(event.ToolID)
	if subID == "" {
		return ""
	}

	s.mu.Lock()
	m := s.nativeMirrors[subID]
	if m != nil && m.done {
		s.mu.Unlock()
		return m.threadID
	}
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
			ActiveProvider: providerName,
			ActiveModel:    parent.ActiveModel,
			Status:         store.StatusRunning,
		})
		if err != nil {
			s.logger.Printf("mirror native subagent %s: create thread: %v", subID, err)
			return ""
		}
		if err := s.store.SetProviderSession(child.ID, providerName, subID); err != nil {
			s.logger.Printf("mirror native subagent %s: set session id: %v", subID, err)
		}
		_, turn, err := s.reserveTurn(child.ID, providerName, child.ActiveModel, true)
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
			provider: providerName,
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
					Provider: m.provider,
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
	if s.nativeMirrors[subID] != m || m.done {
		s.mu.Unlock()
		return
	}
	m.done = true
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
			Provider: m.provider,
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
// provider never finalized must not leave a thread stuck on running. Finished
// mirrors are released here, so a repeated terminal signal cannot recreate
// them during the same parent turn.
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
		s.releaseNativeMirror(ids[i], m)
	}
}

// releaseNativeMirror forgets a mirror once its parent turn is over, so the
// same agent thread can open a fresh mirror in a later turn.
func (s *Server) releaseNativeMirror(subID string, m *nativeMirror) {
	s.mu.Lock()
	if s.nativeMirrors[subID] == m {
		delete(s.nativeMirrors, subID)
	}
	s.mu.Unlock()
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
