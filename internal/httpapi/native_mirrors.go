package httpapi

import (
	"strings"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// --- mirrored ACP-native subagents ---------------------------------------

// maxNativeMirrorTools bounds the seen-tool tombstones kept for one native
// subagent so a long-running child cannot grow the map without limit.
const maxNativeMirrorTools = 200

// nativeMirror is the synthetic read-only thread recording one ACP-native
// subagent. ACP exposes no separate conversation for invoke_subagent children
// (their tools arrive on the parent session), so the mirror is fed from those
// prefixed tool updates and gives the card somewhere to open.
type nativeMirror struct {
	threadID string
	cardID   string
	parentID string
	title    string
	// startedAt is epoch ms from the synthetic child thread's createdAt.
	startedAt int64
	// finishedAt is epoch ms set once on the first terminal transition.
	finishedAt int64
	// provider is the parent's provider (acp or codex): the mirror belongs to
	// whichever agent declared the subagent, not to ACP by default.
	provider  string
	turn      *turnState
	tools     map[string]struct{}
	toolOrder []string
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
func (s *Server) mirrorNativeSubagent(parent *store.Thread, providerName string, event provider.StreamEvent) (string, provider.SubagentTiming) {
	if parent == nil {
		return "", provider.SubagentTiming{}
	}
	subID := strings.TrimSpace(event.ToolID)
	if subID == "" {
		return "", provider.SubagentTiming{}
	}

	s.mu.Lock()
	m := s.nativeMirrors[subID]
	if m != nil && m.done {
		threadID := m.threadID
		timing := provider.SubagentTiming{StartedAt: m.startedAt, FinishedAt: m.finishedAt}
		s.mu.Unlock()
		return threadID, timing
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
			return "", provider.SubagentTiming{}
		}
		if err := s.store.SetProviderSession(child.ID, providerName, subID); err != nil {
			s.logger.Printf("mirror native subagent %s: set session id: %v", subID, err)
		}
		_, turn, err := s.reserveTurn(child.ID, providerName, child.ActiveModel, true)
		if err != nil {
			s.logger.Printf("mirror native subagent %s: begin turn: %v", subID, err)
			_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
			return "", provider.SubagentTiming{}
		}
		m = &nativeMirror{
			threadID:  child.ID,
			cardID:    s.persistChildCard(parent.ID, subID, child.ID, title, provider.SubagentTiming{StartedAt: child.CreatedAt}),
			parentID:  parent.ID,
			title:     title,
			startedAt: child.CreatedAt,
			provider:  providerName,
			turn:      turn,
			tools:     make(map[string]struct{}),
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
				if len(m.tools) >= maxNativeMirrorTools && len(m.toolOrder) > 0 {
					oldest := m.toolOrder[0]
					m.toolOrder[0] = ""
					m.toolOrder = m.toolOrder[1:]
					delete(m.tools, oldest)
				}
				m.tools[tool.ID] = struct{}{}
				m.toolOrder = append(m.toolOrder, tool.ID)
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
	s.mu.Lock()
	timing := provider.SubagentTiming{StartedAt: m.startedAt, FinishedAt: m.finishedAt}
	s.mu.Unlock()
	return m.threadID, timing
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
	m.finishedAt = time.Now().UnixMilli()
	startedAt, finishedAt := m.startedAt, m.finishedAt
	s.mu.Unlock()
	timing := provider.SubagentTiming{StartedAt: startedAt, FinishedAt: finishedAt}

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
	s.updateChildCard(m.cardID, m.parentID, subID, m.threadID, m.title, cardStatus, text, timing)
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
