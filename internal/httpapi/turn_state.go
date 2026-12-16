package httpapi

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Dachacho/acp-connector/internal/provider"
)

// maxActiveTools bounds the in-flight snapshot's tool list so a long turn
// cannot grow it without limit.
const maxActiveTools = 200

// --- message turns ------------------------------------------------------

// ActiveTool is one tool call visible in an in-flight turn.
type ActiveTool struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Summary string `json:"summary,omitempty"`
	Output  string `json:"output,omitempty"`
}

// ActiveSubagent is one delegated child task visible in an in-flight turn.
type ActiveSubagent struct {
	provider.SubagentTiming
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
	Mirrored  bool             `json:"mirrored,omitempty"`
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
	// text and thought accumulate deltas with strings.Builder so long turns
	// stay linear instead of copying the whole transcript on every event.
	text    strings.Builder
	thought strings.Builder
	// textUnits is the UTF-16 length of the accumulated text, maintained
	// incrementally so a long turn does not rescan the whole transcript for
	// every delta.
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
	out.Text = t.text.String()
	out.Thought = t.thought.String()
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
		t.text.WriteString(event.Text)
	case provider.EventThought:
		t.thought.WriteString(event.Text)
	case provider.EventToolStart, provider.EventToolEnd:
		status := event.Status
		if status == "" {
			if event.Type == provider.EventToolStart {
				status = "running"
			} else {
				status = "done"
			}
		}
		tool := ActiveTool{
			ID:     event.ToolID,
			Name:   event.ToolName,
			Status: status,
		}
		detail := firstNonEmpty(event.Summary, event.Error, event.Text)
		if event.Type == provider.EventToolStart {
			tool.Summary = detail
		} else {
			tool.Output = detail
		}
		updateActiveTool(&t.snap.Tools, tool)
		if len(t.snap.Tools) > maxActiveTools {
			t.snap.Tools = append([]ActiveTool(nil), t.snap.Tools[len(t.snap.Tools)-maxActiveTools:]...)
		}
	case provider.EventSubagent:
		next := ActiveSubagent{
			SubagentTiming: event.SubagentTiming,
			TaskID:         firstNonEmpty(event.ToolID, event.ChildThreadID),
			ChildThreadID:  event.ChildThreadID,
			Title:          event.ToolName,
			Status:         firstNonEmpty(event.Status, "running"),
			Summary:        truncateText(firstNonEmpty(event.Summary, event.Text, event.Error), subagentLimit),
			Native:         event.Native,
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
		if next.Output != "" {
			current.Output = truncateText(next.Output, summaryLimit)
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
	if next.Output != "" {
		next.Output = truncateText(next.Output, summaryLimit)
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
			if current.StartedAt == 0 {
				current.StartedAt = next.StartedAt
			}
			if current.FinishedAt == 0 {
				current.FinishedAt = next.FinishedAt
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
