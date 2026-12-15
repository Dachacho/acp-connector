package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// A provider that ignores Stop must not leave the UI on "Stopping…": the
// cancel route settles the turn after its bounded wait, while the slot stays
// reserved until the provider really returns.
func TestCancelSettlesTurnWhenProviderIgnoresIt(t *testing.T) {
	env := newTestEnv(t, "")
	env.server.cancelWait = 10 * time.Millisecond
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		if strings.HasSuffix(p.Prompt, "wedge") {
			close(started)
			<-release // ignores ctx on purpose
			return "s", "", nil, ctx.Err()
		}
		return "s", "ok", nil, nil
	})
	thread := env.createThread(t, map[string]any{"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel})
	events, stop := env.openSSE(t, thread.ID)
	defer stop()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "wedge"}, "")
	resp.Body.Close()
	<-started

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/cancel", nil, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel = %d", resp.StatusCode)
	}
	sawCancelled := false
	for !sawCancelled && events.Scan() {
		line := events.Text()
		sawCancelled = strings.Contains(line, `"type":"done"`) && strings.Contains(line, `"status":"cancelled"`)
	}
	if !sawCancelled {
		t.Fatal("no cancelled done event after the bounded cancel wait")
	}

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "again"}, "")
	if resp.StatusCode != http.StatusAccepted {
		resp.Body.Close()
		t.Fatalf("resend while provider still running = %d, want 202 (queued)", resp.StatusCode)
	}
	body := decodeResponse[struct {
		Queued bool `json:"queued"`
	}](t, resp)
	if !body.Queued {
		t.Fatal("resend while provider still running started a concurrent turn instead of queueing")
	}
}

func TestMCPCallMarksThreadBusy(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{"cwd": t.TempDir(), "provider": store.ProviderACP})
	busy := env.server.mcpBusy(thread.ID)
	if busy() {
		t.Fatal("busy before any MCP call")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp := env.do(t, http.MethodPost, env.mcpPath(thread.ID), map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "ask_question", "arguments": map[string]any{
				"questions": []map[string]any{{"question": "Pick", "options": []string{"A", "B"}}},
			}},
		}, "")
		resp.Body.Close()
	}()
	questionPending := func() bool {
		env.server.mu.Lock()
		defer env.server.mu.Unlock()
		return env.server.questions[thread.ID] != nil
	}
	deadline := time.After(5 * time.Second)
	for !busy() || !questionPending() {
		select {
		case <-deadline:
			t.Fatal("blocked ask_question never marked the thread busy")
		case <-time.After(time.Millisecond):
		}
	}
	env.server.cancelPendingQuestion(thread.ID)
	<-done
	if busy() {
		t.Fatal("still busy after the MCP call returned")
	}
}
