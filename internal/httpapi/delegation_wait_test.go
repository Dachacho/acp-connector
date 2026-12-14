package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

func TestWaitTaskAndWaitTasks(t *testing.T) {
	env := newTestEnv(t, "")
	t.Cleanup(func() { cancelDelegations(env) })

	parent := env.createThread(t, map[string]any{
		"title":    "Parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	started := make(chan string, 4)
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		started <- p.Prompt
		var release <-chan struct{}
		switch p.Prompt {
		case "first":
			release = releaseFirst
		case "second":
			release = releaseSecond
		default:
			return p.ThreadID + "-session", "unexpected prompt", nil, nil
		}
		select {
		case <-release:
			return p.ThreadID + "-session", "summary for " + p.Prompt, nil, nil
		case <-ctx.Done():
			return p.ThreadID + "-session", "", nil, ctx.Err()
		}
	})

	first := delegateDirect(t, env, parent.ID, "first")
	second := delegateDirect(t, env, parent.ID, "second")

	startedPrompts := make(map[string]bool, 2)
	deadline := time.After(5 * time.Second)
	for len(startedPrompts) < 2 {
		select {
		case prompt := <-started:
			startedPrompts[prompt] = true
		case <-deadline:
			t.Fatal("delegated providers never started")
		}
	}

	if _, err := env.server.WaitTask(context.Background(), "task_missing"); err == nil || !strings.Contains(err.Error(), "unknown task: task_missing") {
		t.Fatalf("WaitTask(unknown) error = %v, want unknown task error", err)
	}
	if _, err := env.server.WaitTasks(context.Background(), []string{first.TaskID, "task_missing"}); err == nil || !strings.Contains(err.Error(), "unknown task: task_missing") {
		t.Fatalf("WaitTasks(with unknown) error = %v, want unknown task error", err)
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := env.server.WaitTask(cancelledCtx, first.TaskID); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitTask(cancelled ctx) error = %v, want context.Canceled", err)
	}
	if _, err := env.server.WaitTasks(cancelledCtx, []string{first.TaskID, second.TaskID}); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitTasks(cancelled ctx) error = %v, want context.Canceled", err)
	}

	type waitResult struct {
		status mcp.DelegateStatus
		err    error
	}
	waitOne := make(chan waitResult, 1)
	waiting := make(chan struct{})
	go func() {
		close(waiting)
		status, err := env.server.WaitTask(context.Background(), first.TaskID)
		waitOne <- waitResult{status: status, err: err}
	}()
	<-waiting
	select {
	case got := <-waitOne:
		t.Fatalf("WaitTask returned before the task finished: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseFirst)
	select {
	case got := <-waitOne:
		if got.err != nil {
			t.Fatalf("WaitTask error = %v", got.err)
		}
		if got.status.Status != "done" || got.status.Summary != "summary for first" {
			t.Fatalf("WaitTask status = %+v, want done/summary for first", got.status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitTask did not return after release")
	}

	waitMany := make(chan struct {
		results []mcp.DelegateStatus
		err     error
	}, 1)
	go func() {
		results, err := env.server.WaitTasks(context.Background(), []string{second.TaskID, first.TaskID})
		waitMany <- struct {
			results []mcp.DelegateStatus
			err     error
		}{results: results, err: err}
	}()
	select {
	case got := <-waitMany:
		t.Fatalf("WaitTasks returned before every task finished: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseSecond)
	select {
	case got := <-waitMany:
		if got.err != nil {
			t.Fatalf("WaitTasks error = %v", got.err)
		}
		if len(got.results) != 2 {
			t.Fatalf("WaitTasks results = %+v, want 2", got.results)
		}
		if got.results[0].TaskID != second.TaskID || got.results[0].Status != "done" || got.results[0].Summary != "summary for second" {
			t.Errorf("results[0] = %+v, want second/done/summary for second", got.results[0])
		}
		if got.results[1].TaskID != first.TaskID || got.results[1].Status != "done" || got.results[1].Summary != "summary for first" {
			t.Errorf("results[1] = %+v, want first/done/summary for first", got.results[1])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitTasks did not return after release")
	}

	body := decodeResponse[map[string]any](t, env.do(t, http.MethodPost, env.mcpPath(parent.ID), map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "wait_tasks",
			"arguments": map[string]any{
				"taskIds": []string{second.TaskID, first.TaskID},
			},
		},
	}, ""))
	result, ok := body["result"].(map[string]any)
	if !ok {
		t.Fatalf("mcp response error: %v", body["error"])
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("mcp content = %v", result["content"])
	}
	firstContent, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("mcp content[0] = %v", content[0])
	}
	text, _ := firstContent["text"].(string)
	var out struct {
		Results []mcp.DelegateStatus `json:"results"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode wait_tasks tool text %q: %v", text, err)
	}
	if len(out.Results) != 2 {
		t.Fatalf("wait_tasks results = %+v, want 2", out.Results)
	}
	if out.Results[0].TaskID != second.TaskID || out.Results[0].Summary != "summary for second" {
		t.Errorf("wait_tasks results[0] = %+v, want second/summary for second", out.Results[0])
	}
	if out.Results[1].TaskID != first.TaskID || out.Results[1].Summary != "summary for first" {
		t.Errorf("wait_tasks results[1] = %+v, want first/summary for first", out.Results[1])
	}
}
