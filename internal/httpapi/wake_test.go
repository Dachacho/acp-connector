package httpapi

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// wakeHarness routes fake OpenCode sends: delegated child prompts block on a
// per-prompt release channel, wake prompts are reported on wakes, and a
// "parent-busy" prompt holds the parent turn until releaseParent closes.
type wakeHarness struct {
	env           *testEnv
	parent        store.Thread
	started       chan string
	wakes         chan string
	release       map[string]chan struct{}
	releaseParent chan struct{}
}

func newWakeHarness(t *testing.T, prompts ...string) *wakeHarness {
	t.Helper()
	env := newTestEnv(t, "")
	t.Cleanup(func() { cancelDelegations(env) })
	h := &wakeHarness{
		env:           env,
		started:       make(chan string, 8),
		wakes:         make(chan string, 8),
		release:       make(map[string]chan struct{}, len(prompts)),
		releaseParent: make(chan struct{}),
	}
	for _, p := range prompts {
		h.release[p] = make(chan struct{})
	}
	h.parent = env.createThread(t, map[string]any{
		"title":    "Parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		switch {
		// Earlier context may be handed off in front of the prompt.
		case strings.Contains(p.Prompt, wakePrefix):
			h.wakes <- p.Prompt
			return p.ThreadID + "-session", "ok", nil, nil
		case strings.HasSuffix(p.Prompt, "parent-busy"):
			h.started <- "parent-busy"
			select {
			case <-h.releaseParent:
				return p.ThreadID + "-session", "parent done", nil, nil
			case <-ctx.Done():
				return p.ThreadID + "-session", "", nil, ctx.Err()
			}
		}
		release, ok := h.release[p.Prompt]
		if !ok {
			return p.ThreadID + "-session", "unexpected", nil, nil
		}
		h.started <- p.Prompt
		select {
		case <-release:
			return p.ThreadID + "-session", "summary for " + p.Prompt, nil, nil
		case <-ctx.Done():
			return p.ThreadID + "-session", "", nil, ctx.Err()
		}
	})
	return h
}

func (h *wakeHarness) awaitStarted(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-h.started:
		if got != want {
			t.Fatalf("started %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%q never started", want)
	}
}

func (h *wakeHarness) awaitWake(t *testing.T) string {
	t.Helper()
	select {
	case got := <-h.wakes:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("parent was never woken")
		return ""
	}
}

// expectNoWake checks no wake is pending once every delegated turn has fully
// unwound (the task done channels close before the wake hook runs, so the
// child turns must be gone from s.turns too).
func (h *wakeHarness) expectNoWake(t *testing.T) {
	t.Helper()
	h.waitIdle(t)
	select {
	case got := <-h.wakes:
		t.Fatalf("unexpected wake: %q", got)
	default:
	}
	h.env.server.mu.Lock()
	pending := len(h.env.server.wakes[h.parent.ID])
	h.env.server.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending wakes = %d, want 0", pending)
	}
}

// waitIdle blocks until no turn is registered on any thread.
func (h *wakeHarness) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		h.env.server.mu.Lock()
		busy := len(h.env.server.turns)
		h.env.server.mu.Unlock()
		if busy == 0 {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("%d turns still running", busy)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestWakeIdleParentWithResult(t *testing.T) {
	h := newWakeHarness(t, "child-a")
	status := delegateDirect(t, h.env, h.parent.ID, "child-a")
	if status.Next == "" || status.Model == "" || status.Provider != store.ProviderOpenCode {
		t.Fatalf("running status = %+v, want next hint, provider and model", status)
	}
	h.awaitStarted(t, "child-a")
	close(h.release["child-a"])

	wake := h.awaitWake(t)
	if !strings.Contains(wake, status.TaskID) || !strings.Contains(wake, "summary for child-a") {
		t.Fatalf("wake message = %q, want task id and summary", wake)
	}
	h.expectNoWake(t)
}

func TestWakeWaitsForBusyParentTurn(t *testing.T) {
	h := newWakeHarness(t, "child-b")
	status := delegateDirect(t, h.env, h.parent.ID, "child-b")
	h.awaitStarted(t, "child-b")

	resp := h.env.do(t, http.MethodPost, "/api/threads/"+h.parent.ID+"/messages", map[string]any{"content": "parent-busy"}, "")
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("send parent message = %d", resp.StatusCode)
	}
	h.awaitStarted(t, "parent-busy")

	close(h.release["child-b"])
	// The child finishing while the parent runs must queue, not interrupt.
	deadline := time.After(5 * time.Second)
	for {
		h.env.server.mu.Lock()
		pending := len(h.env.server.wakes[h.parent.ID])
		h.env.server.mu.Unlock()
		if pending == 1 {
			break
		}
		select {
		case got := <-h.wakes:
			t.Fatalf("woke a busy parent: %q", got)
		case <-deadline:
			t.Fatal("wake was never queued for the busy parent")
		case <-time.After(time.Millisecond):
		}
	}

	close(h.releaseParent)
	if wake := h.awaitWake(t); !strings.Contains(wake, status.TaskID) {
		t.Fatalf("wake message = %q, want %s", wake, status.TaskID)
	}
}

func TestWaitTasksDeliveredResultDoesNotWake(t *testing.T) {
	h := newWakeHarness(t, "child-c")
	status := delegateDirect(t, h.env, h.parent.ID, "child-c")
	h.awaitStarted(t, "child-c")

	got := make(chan string, 1)
	go func() {
		results, err := h.env.server.WaitTasks(context.Background(), []string{status.TaskID})
		if err != nil {
			got <- "error: " + err.Error()
			return
		}
		got <- results[0].Status
	}()
	// Make sure the waiter is registered before the child finishes.
	deadline := time.After(5 * time.Second)
	for {
		h.env.server.mu.Lock()
		task := h.env.server.tasks[status.TaskID]
		h.env.server.mu.Unlock()
		task.mu.Lock()
		waiting := task.waiters > 0
		task.mu.Unlock()
		if waiting {
			break
		}
		select {
		case <-deadline:
			t.Fatal("waiter never registered")
		case <-time.After(time.Millisecond):
		}
	}
	close(h.release["child-c"])
	if s := <-got; s != "done" {
		t.Fatalf("WaitTasks status = %s, want done", s)
	}
	h.expectNoWake(t)
}

func TestWaitTasksTimeoutHandsOffToWake(t *testing.T) {
	h := newWakeHarness(t, "child-d")
	h.env.server.taskWaitLimit = time.Millisecond
	status := delegateDirect(t, h.env, h.parent.ID, "child-d")
	h.awaitStarted(t, "child-d")

	results, err := h.env.server.WaitTasks(context.Background(), []string{status.TaskID})
	if err != nil {
		t.Fatal(err)
	}
	if got := results[0]; got.Status != "running" || !got.WaitTimedOut || got.Next == "" {
		t.Fatalf("timed-out wait = %+v, want running + waitTimedOut + next", got)
	}
	close(h.release["child-d"])
	if wake := h.awaitWake(t); !strings.Contains(wake, "summary for child-d") {
		t.Fatalf("wake message = %q", wake)
	}
}

func TestStopOnParentSuppressesWake(t *testing.T) {
	h := newWakeHarness(t, "child-e")
	delegateDirect(t, h.env, h.parent.ID, "child-e")
	h.awaitStarted(t, "child-e")

	resp := h.env.do(t, http.MethodPost, "/api/threads/"+h.parent.ID+"/cancel", nil, "")
	resp.Body.Close()
	close(h.release["child-e"])
	h.expectNoWake(t)
}

func TestDeliverWakesRetriesWhenRacingTurnFinishes(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title":    "Parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	task := newDelegateTask(parent.ID, store.ProviderOpenCode, store.DefaultOpenCodeModel, "child-race")
	task.mu.Lock()
	task.status = "done"
	task.summary = "finished while racing"
	task.mu.Unlock()

	env.server.mu.Lock()
	env.server.wakes[parent.ID] = []*delegateTask{task}
	env.server.mu.Unlock()

	previous := wakeLaunchHook
	t.Cleanup(func() { wakeLaunchHook = previous })
	var mu sync.Mutex
	attempts := 0
	wakeLaunchHook = func(s *Server, thread *store.Thread, providerName, model, content string) error {
		mu.Lock()
		attempts++
		attempt := attempts
		mu.Unlock()
		if attempt == 1 {
			// The competing turn won the slot, then finished and ran its own
			// end-of-turn deliverWakes after this attempt had dequeued the
			// result but before it requeued it.
			return errTurnRunning
		}
		if !strings.Contains(content, wakePrefix) || !strings.Contains(content, "finished while racing") {
			t.Errorf("retry wake content = %q, want prefix and task summary", content)
		}
		return nil
	}

	env.server.deliverWakes(parent.ID)

	mu.Lock()
	gotAttempts := attempts
	mu.Unlock()
	if gotAttempts != 2 {
		t.Fatalf("wake launch attempts = %d, want 2 (retry after racing turn finished)", gotAttempts)
	}
	task.mu.Lock()
	delivered := task.delivered
	task.mu.Unlock()
	if !delivered {
		t.Fatal("task was not marked delivered after retry")
	}
	env.server.mu.Lock()
	pending := len(env.server.wakes[parent.ID])
	env.server.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending wakes = %d, want 0", pending)
	}
}

func TestWakeBatchesSiblingsForBusyParent(t *testing.T) {
	h := newWakeHarness(t, "child-f", "child-g")
	f := delegateDirect(t, h.env, h.parent.ID, "child-f")
	g := delegateDirect(t, h.env, h.parent.ID, "child-g")
	for range 2 {
		select {
		case <-h.started:
		case <-time.After(5 * time.Second):
			t.Fatal("children never started")
		}
	}
	resp := h.env.do(t, http.MethodPost, "/api/threads/"+h.parent.ID+"/messages", map[string]any{"content": "parent-busy"}, "")
	resp.Body.Close()
	h.awaitStarted(t, "parent-busy")

	close(h.release["child-f"])
	close(h.release["child-g"])
	deadline := time.After(5 * time.Second)
	for {
		h.env.server.mu.Lock()
		pending := len(h.env.server.wakes[h.parent.ID])
		h.env.server.mu.Unlock()
		if pending == 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("pending wakes = %d, want 2", pending)
		case <-time.After(time.Millisecond):
		}
	}
	close(h.releaseParent)
	wake := h.awaitWake(t)
	if !strings.Contains(wake, f.TaskID) || !strings.Contains(wake, g.TaskID) || !strings.Contains(wake, "2 delegated tasks finished") {
		t.Fatalf("batched wake = %q, want both tasks in one message", wake)
	}
	h.expectNoWake(t)
}
