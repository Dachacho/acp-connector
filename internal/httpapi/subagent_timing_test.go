package httpapi

import (
	"encoding/json"
	"testing"

	"github.com/Dachacho/acp-connector/internal/provider"
)

func TestHubPublishesSubagentTimingOnWire(t *testing.T) {
	h := newHub()
	defer h.close()
	sub := h.subscribeFrom(0)
	defer sub.cancel()

	timing := provider.SubagentTiming{StartedAt: 1000, FinishedAt: 1750}
	h.publish(provider.StreamEvent{
		SubagentTiming: timing,
		Type:           provider.EventSubagent,
		ThreadID:       "thr_parent",
		ToolID:         "task_1",
		ToolName:       "Explorer",
		Status:         "done",
		ChildThreadID:  "thr_child",
	})

	frame := <-sub.events
	var got struct {
		Type          provider.EventType `json:"type"`
		ToolID        string             `json:"toolId"`
		ChildThreadID string             `json:"childThreadId"`
		StartedAt     int64              `json:"startedAt"`
		FinishedAt    int64              `json:"finishedAt"`
	}
	if err := json.Unmarshal(frame.data, &got); err != nil {
		t.Fatalf("decode published subagent event %q: %v", frame.data, err)
	}
	if got.Type != provider.EventSubagent || got.ToolID != "task_1" || got.ChildThreadID != "thr_child" {
		t.Fatalf("wire event = %+v, want subagent_update for task_1/thr_child", got)
	}
	if got.StartedAt != 1000 || got.FinishedAt != 1750 {
		t.Errorf("wire timing = %d/%d, want 1000/1750", got.StartedAt, got.FinishedAt)
	}
}
