package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

type queuePayload struct {
	Items  []provider.QueuedPrompt `json:"items"`
	Paused bool                    `json:"paused"`
}

func (e *testEnv) getQueue(t *testing.T, threadID string) queuePayload {
	t.Helper()
	resp := e.do(t, http.MethodGet, "/api/threads/"+threadID+"/queue", nil, e.token)
	return decodeResponse[queuePayload](t, resp)
}

// readUntilStopping consumes SSE until stop reports true for the accumulated
// slice. Unlike readUntil it does not need the stopping event to be the last.
func readUntilStopping(t *testing.T, scanner *bufio.Scanner, stop func([]provider.StreamEvent) bool) []provider.StreamEvent {
	t.Helper()
	events := make([]provider.StreamEvent, 0, 16)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event provider.StreamEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatalf("decode sse event %q: %v", line, err)
		}
		events = append(events, event)
		if stop(events) {
			return events
		}
	}
	t.Fatalf("sse stream ended early: %v", scanner.Err())
	return nil
}

func countDone(events []provider.StreamEvent) int {
	n := 0
	for _, event := range events {
		if event.Type == provider.EventDone || event.Type == provider.EventError {
			n++
		}
	}
	return n
}

func waitStarted(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestQueueFIFODispatch(t *testing.T) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFirst)

	var mu sync.Mutex
	var prompts []string
	calls := 0

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		mu.Lock()
		calls++
		n := calls
		prompts = append(prompts, p.Prompt)
		mu.Unlock()
		started <- struct{}{}
		if n == 1 {
			select {
			case <-release:
			case <-ctx.Done():
				return p.ThreadID, "", nil, ctx.Err()
			}
		}
		return p.ThreadID, "reply", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first send = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()
	waitStarted(t, started, "first turn")

	for _, content := range []string{"second", "third"} {
		resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": content}, "")
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("queued send %q = %d, want 202", content, resp.StatusCode)
		}
		out := decodeResponse[struct {
			Queued      bool                    `json:"queued"`
			Item        provider.QueuedPrompt   `json:"item"`
			Queue       []provider.QueuedPrompt `json:"queue"`
			QueuePaused bool                    `json:"queuePaused"`
		}](t, resp)
		if !out.Queued || out.Item.Content != content {
			t.Fatalf("queued payload for %q = %+v", content, out)
		}
	}

	q := env.getQueue(t, thread.ID)
	if len(q.Items) != 2 || q.Paused {
		t.Fatalf("queue before release = %+v, want 2 unpaused items", q)
	}

	releaseFirst()
	events := readUntilStopping(t, scanner, func(events []provider.StreamEvent) bool {
		return countDone(events) == 3
	})
	if got := countDone(events); got != 3 {
		t.Fatalf("done events = %d, want 3", got)
	}
	userEchoes, queueUpdates := 0, 0
	for _, event := range events {
		switch event.Type {
		case provider.EventUserMessage:
			userEchoes++
		case provider.EventQueueUpdated:
			if event.Queue != nil {
				queueUpdates++
			}
		}
	}
	if userEchoes < 3 {
		t.Errorf("user_message events = %d, want one per dispatched turn", userEchoes)
	}
	if queueUpdates < 3 {
		t.Errorf("queue_updated events = %d, want updates as the FIFO drains", queueUpdates)
	}

	mu.Lock()
	gotCalls := calls
	gotPrompts := append([]string(nil), prompts...)
	mu.Unlock()
	if gotCalls != 3 {
		t.Fatalf("provider calls = %d, want 3", gotCalls)
	}
	for i, want := range []string{"first", "second", "third"} {
		if !strings.Contains(gotPrompts[i], want) {
			t.Errorf("prompt %d = %q, want it to contain %q", i, gotPrompts[i], want)
		}
	}

	if q := env.getQueue(t, thread.ID); len(q.Items) != 0 || q.Paused {
		t.Fatalf("queue after dispatch = %+v, want empty", q)
	}
}

func TestQueuePausesOnCancelAndResume(t *testing.T) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, 4)
	var mu sync.Mutex
	calls := 0
	var prompts []string

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		mu.Lock()
		calls++
		n := calls
		prompts = append(prompts, p.Prompt)
		mu.Unlock()
		started <- struct{}{}
		if n == 1 {
			<-ctx.Done()
			return p.ThreadID, "", nil, ctx.Err()
		}
		return p.ThreadID, "reply", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	resp.Body.Close()
	waitStarted(t, started, "first turn")

	for _, content := range []string{"second", "third"} {
		resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": content}, "")
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("queued send %q = %d", content, resp.StatusCode)
		}
		resp.Body.Close()
	}

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/cancel", nil, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()

	// The cancelled turn is done, and the queue must pause after it.
	readUntilStopping(t, scanner, func(events []provider.StreamEvent) bool {
		for _, event := range events {
			if event.Type == provider.EventQueueUpdated && event.Queue != nil && event.Queue.Paused {
				return true
			}
		}
		return false
	})

	q := env.getQueue(t, thread.ID)
	if len(q.Items) != 2 || !q.Paused {
		t.Fatalf("queue after cancel = %+v, want 2 paused items", q)
	}
	mu.Lock()
	if calls != 1 {
		mu.Unlock()
		t.Fatalf("provider calls after cancel = %d, want 1 (queue paused)", calls)
	}
	mu.Unlock()

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/queue/resume", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resume = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// The head ("second") dispatches, then its clean completion dispatches "third".
	readUntilStopping(t, scanner, func(events []provider.StreamEvent) bool {
		return countDone(events) == 2
	})

	mu.Lock()
	gotCalls := calls
	gotPrompts := append([]string(nil), prompts...)
	mu.Unlock()
	if gotCalls != 3 {
		t.Fatalf("provider calls after resume = %d, want 3", gotCalls)
	}
	if !strings.Contains(gotPrompts[1], "second") || !strings.Contains(gotPrompts[2], "third") {
		t.Errorf("resume order = %q, want second then third", gotPrompts[1:])
	}
	if q := env.getQueue(t, thread.ID); len(q.Items) != 0 {
		t.Fatalf("queue after resume drain = %+v, want empty", q)
	}
}

func TestQueuePausesOnErrorAndHydratesThread(t *testing.T) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, 2)
	releaseErr := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseErr) }) }
	t.Cleanup(release)

	var mu sync.Mutex
	calls := 0

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		started <- struct{}{}
		if n == 1 {
			select {
			case <-releaseErr:
			case <-ctx.Done():
				return p.ThreadID, "", nil, ctx.Err()
			}
			return p.ThreadID, "", nil, context.DeadlineExceeded
		}
		return p.ThreadID, "reply", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	resp.Body.Close()
	waitStarted(t, started, "first turn")

	for _, content := range []string{"second", "third"} {
		resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": content}, "")
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("queued send %q = %d", content, resp.StatusCode)
		}
		resp.Body.Close()
	}

	release()
	readUntilStopping(t, scanner, func(events []provider.StreamEvent) bool {
		for _, event := range events {
			if event.Type == provider.EventQueueUpdated && event.Queue != nil && event.Queue.Paused {
				return true
			}
		}
		return false
	})

	q := env.getQueue(t, thread.ID)
	if len(q.Items) != 2 || !q.Paused {
		t.Fatalf("queue after error = %+v, want 2 paused items", q)
	}
	mu.Lock()
	if calls != 1 {
		mu.Unlock()
		t.Fatalf("provider calls after error = %d, want 1", calls)
	}
	mu.Unlock()

	// GET /api/threads/{id} hydrates queue + queuePaused.
	resp = env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, "")
	detail := decodeResponse[struct {
		Queue       []provider.QueuedPrompt `json:"queue"`
		QueuePaused bool                    `json:"queuePaused"`
	}](t, resp)
	if len(detail.Queue) != 2 || !detail.QueuePaused {
		t.Fatalf("hydrated queue = %+v, want 2 items paused", detail)
	}
}

func TestQueueEditRemoveClear(t *testing.T) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFirst)

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		return p.ThreadID, "reply", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	resp.Body.Close()
	waitStarted(t, started, "first turn")

	var ids []string
	for _, content := range []string{"second", "third", "fourth"} {
		resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": content}, "")
		out := decodeResponse[struct {
			Item provider.QueuedPrompt `json:"item"`
		}](t, resp)
		ids = append(ids, out.Item.ID)
	}

	resp = env.do(t, http.MethodPatch, "/api/threads/"+thread.ID+"/queue/"+ids[0], map[string]any{
		"content": "second edited",
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch queue item = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	q := env.getQueue(t, thread.ID)
	if len(q.Items) != 3 || q.Items[0].Content != "second edited" {
		t.Fatalf("queue after edit = %+v", q)
	}

	resp = env.do(t, http.MethodDelete, "/api/threads/"+thread.ID+"/queue/"+ids[1], nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remove queue item = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	q = env.getQueue(t, thread.ID)
	if len(q.Items) != 2 || q.Items[0].ID != ids[0] || q.Items[1].ID != ids[2] {
		t.Fatalf("queue after remove = %+v", q)
	}

	resp = env.do(t, http.MethodDelete, "/api/threads/"+thread.ID+"/queue", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear queue = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	q = env.getQueue(t, thread.ID)
	if len(q.Items) != 0 || q.Paused {
		t.Fatalf("queue after clear = %+v, want empty", q)
	}

	releaseFirst()
}

func TestQueueSendNowCancelsAndDispatches(t *testing.T) {
	for _, mode := range []string{"send-now", "redirect", "delegated redirect"} {
		t.Run(mode, func(t *testing.T) { testPriorityPrompt(t, mode) })
	}
}

func testPriorityPrompt(t *testing.T, mode string) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, 4)
	releaseSecond := make(chan struct{})
	var releaseOnce sync.Once
	releaseChosen := func() { releaseOnce.Do(func() { close(releaseSecond) }) }
	t.Cleanup(releaseChosen)

	var mu sync.Mutex
	calls := 0
	var prompts []string

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		mu.Lock()
		calls++
		n := calls
		prompts = append(prompts, p.Prompt)
		mu.Unlock()
		started <- struct{}{}
		switch n {
		case 1:
			<-ctx.Done()
			return p.ThreadID, "", nil, ctx.Err()
		case 2:
			select {
			case <-releaseSecond:
			case <-ctx.Done():
				return p.ThreadID, "", nil, ctx.Err()
			}
		}
		return p.ThreadID, "reply", nil, nil
	})

	var id string
	if mode == "delegated redirect" {
		task, err := env.server.DelegateTask(t.Context(), mcp.DelegateRequest{CWD: t.TempDir(), Task: "first"})
		if err != nil {
			t.Fatal(err)
		}
		id = task.ChildThreadID
	} else {
		id = env.createThread(t, map[string]any{
			"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
		}).ID
	}
	scanner, closeSSE := env.openSSE(t, id)
	defer closeSSE()
	path := "/api/threads/" + id
	post := func(content, redirectID string) *http.Response {
		return env.do(t, http.MethodPost, path+"/messages", map[string]any{"content": content, "redirectTurnId": redirectID}, "")
	}
	if mode != "delegated redirect" {
		post("first", "").Body.Close()
	}
	waitStarted(t, started, "first turn")
	target := env.server.activeTurn(id).TurnID
	queue := func(content string) string {
		return decodeResponse[struct {
			Item provider.QueuedPrompt `json:"item"`
		}](t, post(content, "")).Item.ID
	}
	alpha := queue("alpha")
	var resp *http.Response
	if mode == "send-now" {
		resp = env.do(t, http.MethodPost, path+"/queue/"+queue("beta")+"/send-now", nil, "")
	} else {
		resp = post("beta", target)
	}
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send-now = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()

	waitStarted(t, started, "send-now turn")
	stale := post("wrong turn", target)
	stale.Body.Close()
	if stale.StatusCode != http.StatusConflict {
		t.Fatalf("stale redirect = %d", stale.StatusCode)
	}
	q := env.getQueue(t, id)
	if len(q.Items) != 1 || q.Items[0].ID != alpha {
		t.Fatalf("queue after send-now = %+v, want alpha preserved", q)
	}
	mu.Lock()
	gotPrompts := append([]string(nil), prompts...)
	mu.Unlock()
	if len(gotPrompts) < 2 || !strings.Contains(gotPrompts[1], "beta") {
		t.Fatalf("send-now dispatch prompt = %q, want beta", gotPrompts)
	}

	releaseChosen()
	readUntilStopping(t, scanner, func(events []provider.StreamEvent) bool {
		return countDone(events) == 3
	})
}

func TestQueueRejectsAtCapacity(t *testing.T) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, maxQueuedPrompts+2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFirst)

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		return p.ThreadID, "reply", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	resp.Body.Close()
	waitStarted(t, started, "first turn")

	for i := 0; i < maxQueuedPrompts; i++ {
		resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
			"content": fmt.Sprintf("queued-%d", i),
		}, "")
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("queue %d = %d, want 202", i, resp.StatusCode)
		}
		resp.Body.Close()
	}

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "overflow"}, "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("overflow send = %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()

	releaseFirst()
}

func TestQueueClearedOnThreadDelete(t *testing.T) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, 2)
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return p.ThreadID, "", nil, ctx.Err()
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	resp.Body.Close()
	waitStarted(t, started, "first turn")

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "queued"}, "")
	resp.Body.Close()

	resp = env.do(t, http.MethodDelete, "/api/threads/"+thread.ID, nil, "")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete thread = %d, want 204", resp.StatusCode)
	}
	resp.Body.Close()

	env.server.queueMu.Lock()
	_, exists := env.server.queues[thread.ID]
	env.server.queueMu.Unlock()
	if exists {
		t.Fatal("queue survived thread deletion")
	}
	if rows, err := env.store.ListQueue(thread.ID); err != nil || len(rows) != 0 {
		t.Fatalf("persisted queue after deletion: %v %v", rows, err)
	}
}

func TestQueueUpdatedBroadcastsToEveryClient(t *testing.T) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFirst)

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		return p.ThreadID, "reply", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	first, closeFirst := env.openSSE(t, thread.ID)
	defer closeFirst()
	second, closeSecond := env.openSSE(t, thread.ID)
	defer closeSecond()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	resp.Body.Close()
	waitStarted(t, started, "first turn")

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "queued"}, "")
	resp.Body.Close()

	waitQueue := func(scanner *bufio.Scanner) {
		readUntilStopping(t, scanner, func(events []provider.StreamEvent) bool {
			for _, event := range events {
				if event.Type == provider.EventQueueUpdated && event.Queue != nil && len(event.Queue.Items) == 1 {
					return true
				}
			}
			return false
		})
	}
	waitQueue(first)
	waitQueue(second)

	resp = env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, "")
	detail := decodeResponse[struct {
		Queue       []provider.QueuedPrompt `json:"queue"`
		QueuePaused bool                    `json:"queuePaused"`
	}](t, resp)
	if len(detail.Queue) != 1 || detail.Queue[0].Content != "queued" || detail.QueuePaused {
		t.Fatalf("hydrated queue = %+v", detail)
	}

	releaseFirst()
}

func TestQueueReorderRestartAndResume(t *testing.T) {
	env := newTestEnv(t, "")
	started := make(chan struct{})
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		close(started)
		<-ctx.Done()
		return p.ThreadID, "", nil, ctx.Err()
	})
	id := env.createThread(t, map[string]any{"cwd": t.TempDir(), "provider": store.ProviderOpenCode}).ID
	base := "/api/threads/" + id
	send := func(body map[string]any) sendMessageResponse {
		return decodeResponse[sendMessageResponse](t, env.do(t, "POST", base+"/messages", body, ""))
	}
	send(map[string]any{"content": "running"})
	waitStarted(t, started, "running")
	a := send(map[string]any{"content": "first @opus", "modelMentions": []provider.ModelMention{
		{Token: "@opus", Provider: "claude", Model: "opus#effort=medium"},
	}}).Item
	b := send(map[string]any{"content": "second", "attachments": []map[string]any{attachmentBody("queued.png", "image/png", pngData(16))}}).Item
	if len(b.Attachments) != 1 {
		t.Fatal("missing attachment")
	}
	decodeResponse[queuePayload](t, env.do(t, "PATCH", base+"/queue/"+b.ID, map[string]string{"content": "edited"}, ""))
	before, after := []string{a.ID, b.ID}, []string{b.ID, a.ID}
	reorder := func(ids []string, want int) {
		resp := env.do(t, "POST", base+"/queue/reorder", map[string]any{"before": before, "ids": ids}, "")
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("reorder %v: got %d want %d", ids, resp.StatusCode, want)
		}
	}
	reorder([]string{a.ID, a.ID}, 409)
	reorder([]string{b.ID, "other"}, 409)
	reorder(after, 200)
	reorder(before, 409)
	if q := env.getQueue(t, id); q.Paused || len(q.Items) != 2 || q.Items[0].ID != b.ID {
		t.Fatalf("live queue: %+v", q)
	}

	env.server.Close()
	env.ts.Close()
	path := env.store.Path()
	if err := env.store.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	restarted := newTestEnvWith(t, "", func(cfg *Config) { cfg.Store = st; cfg.AttachmentsDir = env.server.attachmentsDir })
	defer restarted.server.Close()
	q := restarted.getQueue(t, id)
	if !q.Paused || len(q.Items) != 2 || q.Items[0].ID != b.ID || q.Items[0].Content != "edited" || q.Items[1].ID != a.ID {
		t.Fatalf("restored queue: %+v", q)
	}
	resp := restarted.do(t, "GET", b.Attachments[0].URL, nil, "")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("restored image: %d", resp.StatusCode)
	}
	scanner, stop := restarted.openSSE(t, id)
	defer stop()
	decodeResponse[queuePayload](t, restarted.do(t, "POST", base+"/queue/resume", nil, ""))
	readUntilStopping(t, scanner, func(events []provider.StreamEvent) bool { return countDone(events) == 2 })
	if rows, err := st.ListQueue(id); err != nil || len(rows) != 0 {
		t.Fatalf("remaining queue: %+v %v", rows, err)
	}
	msgs, err := st.ListMessages(id)
	if err != nil {
		t.Fatal(err)
	}
	var users []store.Message
	for _, msg := range msgs {
		if msg.Role == store.RoleUser {
			users = append(users, msg)
		}
	}
	if len(users) != 3 || users[1].Content != "edited" || len(users[1].Attachments) != 1 || users[2].Content != "first @opus" {
		t.Fatalf("messages: %+v", users)
	}
	if prompt := restarted.opencode.lastCall(t).Prompt; !strings.HasSuffix(prompt, `[Model references: @opus -> provider="claude", model="opus#effort=medium"]`) {
		t.Fatalf("restored prompt: %q", prompt)
	}
}

// A queued prompt must not launch into a worktree directory that vanished
// while the previous turn ran; the queue pauses instead, like a direct send
// that is rejected.
func TestQueuePausesWhenWorktreeMissing(t *testing.T) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFirst)

	var mu sync.Mutex
	calls := 0
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		return p.ThreadID, "reply", nil, nil
	})

	cwd := filepath.Join(t.TempDir(), "wt")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	thread := env.createThread(t, map[string]any{
		"cwd": cwd, "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	branch := "feature/gone"
	if _, err := env.store.UpdateThread(thread.ID, store.UpdateThreadParams{WorktreeBranch: &branch}); err != nil {
		t.Fatalf("mark worktree thread: %v", err)
	}
	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	resp.Body.Close()
	waitStarted(t, started, "first turn")

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "second"}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("queued send = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()

	if err := os.RemoveAll(cwd); err != nil {
		t.Fatal(err)
	}
	releaseFirst()
	readUntilStopping(t, scanner, func(events []provider.StreamEvent) bool {
		for _, event := range events {
			if event.Type == provider.EventQueueUpdated && event.Queue != nil && event.Queue.Paused {
				return true
			}
		}
		return false
	})

	if q := env.getQueue(t, thread.ID); len(q.Items) != 1 || !q.Paused {
		t.Fatalf("queue = %+v, want the prompt kept and the queue paused", q)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (no launch into a missing worktree)", calls)
	}
}
