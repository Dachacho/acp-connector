package httpapi

import (
	"testing"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// TestNativeMirrorToolEndForTerminalToolStatuses: native subagent tools that
// finish as cancelled or errored must still emit EventToolEnd and persist their
// summary, not only "completed"/"failed" ones.
func TestNativeMirrorToolEndForTerminalToolStatuses(t *testing.T) {
	tests := []struct {
		name        string
		toolID      string
		toolStatus  string
		toolSummary string
	}{
		{name: "cancelled", toolID: "tool-cancelled", toolStatus: "cancelled", toolSummary: "partial output"},
		{name: "error", toolID: "tool-error", toolStatus: "error", toolSummary: "boom"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t, "")
			parent := env.createThread(t, map[string]any{
				"title":    "Parent",
				"cwd":      t.TempDir(),
				"provider": store.ProviderACP,
			})

			childID, _ := env.server.mirrorNativeSubagent(&parent, store.ProviderACP, provider.StreamEvent{
				Type:     provider.EventSubagent,
				ToolID:   "subagent-1",
				ToolName: "Researcher",
				SubagentTool: &provider.SubagentToolUpdate{
					ID: "tool-seed", Name: "read", Status: "running", Summary: "seed",
				},
			})
			if childID == "" {
				t.Fatal("mirrorNativeSubagent returned empty child thread id")
			}

			scanner, closeSSE := env.openSSE(t, childID)
			defer closeSSE()

			env.server.mirrorNativeSubagent(&parent, store.ProviderACP, provider.StreamEvent{
				Type:     provider.EventSubagent,
				ToolID:   "subagent-1",
				ToolName: "Researcher",
				SubagentTool: &provider.SubagentToolUpdate{
					ID: tt.toolID, Name: "grep", Status: tt.toolStatus, Summary: tt.toolSummary,
				},
			})

			events := readUntil(t, scanner, func(ev provider.StreamEvent) bool {
				return ev.Type == provider.EventToolEnd && ev.ToolID == tt.toolID
			})
			last := events[len(events)-1]
			if last.Type != provider.EventToolEnd || last.ToolID != tt.toolID ||
				last.ToolName != "grep" || last.Status != tt.toolStatus || last.Summary != tt.toolSummary {
				t.Fatalf("terminal tool event = %+v, want EventToolEnd for %s/%s", last, tt.toolID, tt.toolStatus)
			}

			messages, err := env.store.ListMessages(childID)
			if err != nil {
				t.Fatalf("ListMessages(%s): %v", childID, err)
			}
			want := "grep: " + tt.toolSummary
			sawSummary := false
			for _, msg := range messages {
				if msg.Role == store.RoleToolSummary && msg.Content == want {
					sawSummary = true
				}
			}
			if !sawSummary {
				t.Fatalf("child messages missing durable tool summary %q: %+v", want, messages)
			}
		})
	}
}
