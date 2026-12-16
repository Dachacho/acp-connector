package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// blockingSend installs a fake provider send that reports every start on
// started and then blocks until release is closed. Closing release lets every
// blocked child finish deterministically, with no sleeps.
func blockingSend(t *testing.T, env *testEnv) (started <-chan struct{}, release func()) {
	t.Helper()
	startCh := make(chan struct{}, 2*maxActiveDelegationsGlobal)
	releaseCh := make(chan struct{})
	var once sync.Once
	releaseAll := func() { once.Do(func() { close(releaseCh) }) }

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		startCh <- struct{}{}
		select {
		case <-releaseCh:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		return p.ThreadID + "-session", "done", nil, nil
	})

	t.Cleanup(func() {
		releaseAll()
		cancelDelegations(env)
	})
	return startCh, releaseAll
}

// cancelDelegations cancels any task that is still running and waits (bounded)
// for it to stop, so no goroutine outlives the test that owns the store.
func cancelDelegations(env *testEnv) {
	env.server.mu.Lock()
	tasks := make([]*delegateTask, 0, len(env.server.tasks))
	for _, task := range env.server.tasks {
		tasks = append(tasks, task)
	}
	env.server.mu.Unlock()

	for _, task := range tasks {
		_, _ = env.server.CancelTask(context.Background(), task.id)
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for _, task := range tasks {
		select {
		case <-task.done:
		case <-deadline.C:
			return
		}
	}
}

func waitDelegateStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("delegated provider never started")
	}
}

func waitDelegateDone(t *testing.T, env *testEnv, taskID string) {
	t.Helper()
	env.server.mu.Lock()
	task := env.server.tasks[taskID]
	env.server.mu.Unlock()
	if task == nil {
		t.Fatalf("task %s is not registered", taskID)
	}
	select {
	case <-task.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("task %s did not finish", taskID)
	}
}

func delegateDirect(t *testing.T, env *testEnv, parentID, text string) mcp.DelegateStatus {
	t.Helper()
	status, err := env.server.DelegateTask(context.Background(), mcp.DelegateRequest{
		ParentThreadID: parentID,
		Task:           text,
		Wait:           false,
	})
	if err != nil {
		t.Fatalf("DelegateTask(%q) error = %v", text, err)
	}
	if status.Status != "running" {
		t.Fatalf("DelegateTask(%q) status = %q, want running", text, status.Status)
	}
	return status
}

func childCount(t *testing.T, env *testEnv, parentID string) int {
	t.Helper()
	children, err := env.store.ListChildThreads(parentID)
	if err != nil {
		t.Fatalf("ListChildThreads(%s): %v", parentID, err)
	}
	return len(children)
}

func TestCancelEmitsSingleTerminalEvent(t *testing.T) {
	env := newTestEnv(t, "")
	started := make(chan struct{}, 1)
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return p.ThreadID, "", nil, ctx.Err()
	})

	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	sub := env.server.hubFor(thread.ID).subscribeFrom(0)

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "cancel me",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send status = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()
	<-started

	cancelResp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/cancel", nil, "")
	if cancelResp.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel status = %d, want 202", cancelResp.StatusCode)
	}
	cancelResp.Body.Close()

	// The cancel response only returns after the turn slot is released, so any
	// terminal event has already been published at this point.
	sub.cancel()
	dones, turnID := 0, ""
	for event := range sub.events {
		if event.Type == provider.EventDone {
			dones++
			turnID = event.TurnID
		}
	}
	if dones != 1 {
		t.Fatalf("terminal done events = %d, want exactly 1", dones)
	}
	if turnID == "" {
		t.Error("terminal event carried no turn id")
	}
}

func TestSubscribeFromCursorEdges(t *testing.T) {
	h := newHub()
	defer h.close()
	for i := 0; i < 3; i++ {
		h.publish(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: "thr_1", Text: "x"})
	}

	// A cursor far in the future (for example MaxInt64) must not overflow into
	// a false replay; it asks for a snapshot instead.
	future := h.subscribeFrom(1<<63 - 1)
	if !future.evicted || len(future.replay) != 0 || future.seq != 3 {
		t.Errorf("future cursor = evicted %v replay %d seq %d, want evicted/0/3", future.evicted, len(future.replay), future.seq)
	}
	future.cancel()

	// A cursor from before a restart is newer than this hub's seq.
	restarted := newHub()
	defer restarted.close()
	stale := restarted.subscribeFrom(999)
	if !stale.evicted {
		t.Error("stale post-restart cursor did not request a snapshot")
	}
	stale.cancel()

	// A cursor sitting exactly on the newest seq needs nothing.
	current := h.subscribeFrom(3)
	if current.evicted || len(current.replay) != 0 {
		t.Errorf("current cursor = evicted %v replay %d, want clean resume", current.evicted, len(current.replay))
	}
	current.cancel()

	// A cursor inside the ring replays only the frames after it.
	inside := h.subscribeFrom(1)
	defer inside.cancel()
	if inside.evicted {
		t.Fatal("cursor inside the ring was evicted")
	}
	if len(inside.replay) != 2 || inside.replay[0].seq != 2 || inside.replay[1].seq != 3 {
		t.Errorf("replay seqs = %+v, want 2,3", inside.replay)
	}
}

func TestSetSeqIsMonotonic(t *testing.T) {
	turn := &turnState{}
	turn.setSeq(5)
	turn.setSeq(3)
	turn.mu.Lock()
	seq := turn.snap.Seq
	turn.mu.Unlock()
	if seq != 5 {
		t.Errorf("snapshot seq = %d after out-of-order setSeq, want 5", seq)
	}
}

func TestActiveTurnSnapshotCollectsNativeSubagents(t *testing.T) {
	env := newTestEnv(t, "")
	const uuid = "123e4567-e89b-12d3-a456-426614174000"

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	releaseTurn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseTurn)

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		emit(provider.StreamEvent{
			Type:     provider.EventSubagent,
			ThreadID: p.ThreadID,
			ToolID:   uuid,
			ToolName: "Explorer",
			Status:   "running",
			Summary:  "mapping the repo",
			Native:   true,
		})
		emit(provider.StreamEvent{
			Type:     provider.EventSubagent,
			ThreadID: p.ThreadID,
			ToolID:   uuid,
			ToolName: "Explorer",
			Status:   "running",
			Native:   true,
			SubagentTool: &provider.SubagentToolUpdate{
				ID:      "call_1",
				Name:    "read_file",
				Status:  "in_progress",
				Summary: "README.md",
			},
		})
		emit(provider.StreamEvent{
			Type:     provider.EventSubagent,
			ThreadID: p.ThreadID,
			ToolID:   uuid,
			ToolName: "Explorer",
			Status:   "running",
			Native:   true,
			SubagentTool: &provider.SubagentToolUpdate{
				ID:      "call_2",
				Name:    "grep",
				Status:  "completed",
				Summary: "found 2 matches",
			},
		})
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		return p.ThreadID, "done", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "spawn a native subagent",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider never started streaming")
	}

	detail := decodeResponse[struct {
		ActiveTurn *ActiveTurnSnapshot `json:"activeTurn"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if detail.ActiveTurn == nil {
		t.Fatal("activeTurn missing while the turn is mid-stream")
	}
	subs := detail.ActiveTurn.Subagents
	if len(subs) != 1 {
		t.Fatalf("subagents = %+v, want one native subagent", subs)
	}
	sub := subs[0]
	if sub.Native || sub.ChildThreadID == "" || sub.TaskID != uuid || sub.Title != "Explorer" {
		t.Errorf("subagent = %+v, want an openable Explorer with a mirrored thread", sub)
	}
	if sub.StartedAt <= 0 || sub.FinishedAt != 0 {
		t.Errorf("running native subagent timing = %d/%d, want start only", sub.StartedAt, sub.FinishedAt)
	}
	mirror, err := env.store.GetThread(sub.ChildThreadID)
	if err != nil {
		t.Fatalf("get mirrored thread: %v", err)
	}
	if mirror.ParentThreadID == nil || *mirror.ParentThreadID != thread.ID {
		t.Errorf("mirror parent = %v, want %s", mirror.ParentThreadID, thread.ID)
	}
	// The mirror belongs to the provider that declared the subagent, so this
	// fake (which emits through the opencode provider) stores an opencode id.
	if mirror.OpenCodeSessionID == nil || *mirror.OpenCodeSessionID != uuid {
		t.Errorf("mirror session = %v, want %s", mirror.OpenCodeSessionID, uuid)
	}
	if len(sub.Tools) != 2 {
		t.Fatalf("subagent tools = %+v, want 2", sub.Tools)
	}
	if sub.Tools[0].ID != "call_1" || sub.Tools[0].Status != "in_progress" || sub.Tools[0].Summary != "README.md" {
		t.Errorf("tools[0] = %+v", sub.Tools[0])
	}
	if sub.Tools[1].ID != "call_2" || sub.Tools[1].Status != "completed" || sub.Tools[1].Summary != "found 2 matches" {
		t.Errorf("tools[1] = %+v", sub.Tools[1])
	}

	releaseTurn()
}

// Codex can report the same agent as finished through both its collab item and
// a subAgentActivity item. A repeated terminal update must reuse the mirror
// instead of creating a duplicate child thread.
func TestNativeSubagentRepeatedTerminalKeepsOneMirror(t *testing.T) {
	env := newTestEnv(t, "")
	const agent = "agent-thread-1"

	env.opencode.setSend(func(_ context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		for _, status := range []string{"running", "done", "done"} {
			emit(provider.StreamEvent{
				Type:     provider.EventSubagent,
				ThreadID: p.ThreadID,
				ToolID:   agent,
				ToolName: "Explorer",
				Status:   status,
				Summary:  "mapping the repo",
				Native:   true,
			})
		}
		return p.ThreadID, "parent done", nil, nil
	})

	parent := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	parentSSE, closeParentSSE := env.openSSE(t, parent.ID)
	defer closeParentSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+parent.ID+"/messages", map[string]any{
		"content": "spawn a native subagent",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()
	readUntil(t, parentSSE, isDone)

	children, err := env.store.ListChildThreads(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 1 {
		t.Fatalf("child mirrors = %d (%+v), want exactly 1", len(children), children)
	}
	messages, err := env.store.ListMessages(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	var card subagentCard
	found := false
	for _, message := range messages {
		if message.Role != store.RoleSystem || !strings.Contains(message.Content, `"kind":"subagent"`) {
			continue
		}
		if err := json.Unmarshal([]byte(message.Content), &card); err != nil {
			t.Fatalf("decode native card %q: %v", message.Content, err)
		}
		found = true
	}
	if !found {
		t.Fatal("parent transcript has no native subagent card")
	}
	if card.StartedAt <= 0 || card.FinishedAt < card.StartedAt {
		t.Errorf("native card timing = %d/%d, want completed interval", card.StartedAt, card.FinishedAt)
	}
}

func TestOpenCodeChildSessionIsMirroredAsThread(t *testing.T) {
	env := newTestEnv(t, "")
	const childSessionID = "ses_child_mirror"

	watcherStarted := make(chan struct{})
	releaseWatcher := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWatcher) }) }
	t.Cleanup(release)

	env.opencode.setWatch(func(ctx context.Context, sessionID, threadID, model string, emit func(provider.StreamEvent)) (string, []string, error) {
		if sessionID != childSessionID {
			t.Errorf("watched session = %q, want %q", sessionID, childSessionID)
		}
		emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: threadID, Text: "child working"})
		emit(provider.StreamEvent{
			Type: provider.EventToolStart, ThreadID: threadID,
			ToolID: "call_1", ToolName: "read", Summary: "README.md",
		})
		startOnce.Do(func() { close(watcherStarted) })
		select {
		case <-releaseWatcher:
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
		return "child working", []string{"read: ok"}, nil
	})

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		emit(provider.StreamEvent{
			Type: provider.EventChildSession, ThreadID: p.ThreadID,
			ChildSessionID: childSessionID, ToolName: "explorer",
		})
		select {
		case <-watcherStarted:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		release()
		return p.ThreadID, "parent done", nil, nil
	})

	parent := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	parentSSE, closeParentSSE := env.openSSE(t, parent.ID)
	defer closeParentSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+parent.ID+"/messages", map[string]any{
		"content": "spawn a subagent",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	// The parent stream announces the mirrored child as a subagent card.
	events := readUntil(t, parentSSE, func(ev provider.StreamEvent) bool {
		return ev.Type == provider.EventSubagent && ev.ChildThreadID != ""
	})
	var childID string
	for _, ev := range events {
		if ev.Type == provider.EventSubagent && ev.ChildThreadID != "" {
			childID = ev.ChildThreadID
		}
	}
	if childID == "" {
		t.Fatal("parent stream never announced a child thread")
	}

	// Opening the child mirrors its turn: live events, then done.
	childSSE, closeChildSSE := env.openSSE(t, childID)
	defer closeChildSSE()
	childEvents := readUntil(t, childSSE, isDone)
	if last := childEvents[len(childEvents)-1]; last.Type != provider.EventDone {
		t.Fatalf("child terminal = %+v, want done", last)
	}

	child, err := env.store.GetThread(childID)
	if err != nil {
		t.Fatalf("get child thread: %v", err)
	}
	if child.ParentThreadID == nil || *child.ParentThreadID != parent.ID {
		t.Errorf("child parent = %v, want %s", child.ParentThreadID, parent.ID)
	}
	if child.OpenCodeSessionID == nil || *child.OpenCodeSessionID != childSessionID {
		t.Errorf("child opencode session = %v, want %s", child.OpenCodeSessionID, childSessionID)
	}
	if child.Status != store.StatusIdle {
		t.Errorf("child status = %q, want idle", child.Status)
	}

	childMessages, err := env.store.ListMessages(childID)
	if err != nil {
		t.Fatalf("list child messages: %v", err)
	}
	var sawText, sawSummary bool
	for _, msg := range childMessages {
		if msg.Role == store.RoleAssistant && msg.Content == "child working" {
			sawText = true
		}
		if msg.Role == store.RoleToolSummary && msg.Content == "read: ok" {
			sawSummary = true
		}
	}
	if !sawText || !sawSummary {
		t.Errorf("child messages missing mirrored transcript (text=%v summary=%v): %+v", sawText, sawSummary, childMessages)
	}

	// The terminal card update rewrites the persisted parent card.
	readUntil(t, parentSSE, func(ev provider.StreamEvent) bool {
		return ev.Type == provider.EventSubagent && ev.ChildThreadID == childID && ev.Status == "done"
	})
	parentMessages, err := env.store.ListMessages(parent.ID)
	if err != nil {
		t.Fatalf("list parent messages: %v", err)
	}
	var card subagentCard
	found := false
	for _, msg := range parentMessages {
		if msg.Role != store.RoleSystem || !strings.Contains(msg.Content, `"kind":"subagent"`) {
			continue
		}
		if err := json.Unmarshal([]byte(msg.Content), &card); err != nil {
			t.Fatalf("decode card %q: %v", msg.Content, err)
		}
		found = true
	}
	if !found {
		t.Fatal("parent transcript has no subagent card")
	}
	if card.TaskID != childSessionID || card.ChildThreadID != childID || card.Status != "done" {
		t.Errorf("card = %+v, want done %s -> %s", card, childSessionID, childID)
	}
	if card.StartedAt <= 0 || card.FinishedAt < card.StartedAt {
		t.Errorf("mirrored card timing = %d/%d, want completed interval", card.StartedAt, card.FinishedAt)
	}
}

func TestUpdateActiveToolIgnoresFinishedNameMatch(t *testing.T) {
	tools := []ActiveTool{{ID: "t1", Name: "grep", Status: "done", Summary: "old"}}
	updateActiveTool(&tools, ActiveTool{Name: "grep", Status: "running"})
	if len(tools) != 2 || tools[1].Status != "running" {
		t.Fatalf("tools after anonymous start = %+v, want a second running call", tools)
	}

	finished := []ActiveTool{{ID: "t1", Name: "grep", Status: "done", Summary: "old"}}
	updateActiveTool(&finished, ActiveTool{Name: "grep", Status: "done", Summary: "new"})
	if len(finished) != 1 || finished[0].Summary != "old" {
		t.Errorf("finished tool was overwritten by an anonymous completion: %+v", finished)
	}
}

func TestTurnStatePreservesToolStartSummaryOnEnd(t *testing.T) {
	turn := &turnState{
		turnID: "turn-1",
		snap:   ActiveTurnSnapshot{StartedAt: 1},
	}
	turn.observe(&provider.StreamEvent{
		Type:     provider.EventToolStart,
		ToolID:   "call-fail",
		ToolName: "bash",
		Status:   "running",
		Summary:  "rg missing",
	})
	turn.observe(&provider.StreamEvent{
		Type:     provider.EventToolEnd,
		ToolID:   "call-fail",
		ToolName: "bash",
		Status:   "failed",
		Summary:  "exit status 1",
	})

	snap := turn.snapshot()
	if snap == nil || len(snap.Tools) != 1 {
		t.Fatalf("snapshot tools = %+v, want 1 tool", snap)
	}
	got := snap.Tools[0]
	if got.Summary != "rg missing" || got.Output != "exit status 1" || got.Status != "failed" {
		t.Fatalf("tool = %+v, want summary=%q output=%q status=%q", got, "rg missing", "exit status 1", "failed")
	}
}

func TestTurnPanicIsRecovered(t *testing.T) {
	env := newTestEnv(t, "")
	env.opencode.setSend(func(context.Context, provider.SendParams, func(provider.StreamEvent)) (string, string, []string, error) {
		panic("boom")
	})

	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "explode",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send status = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()

	events := readUntil(t, scanner, isDone)
	last := events[len(events)-1]
	if last.Type != provider.EventError || !strings.Contains(last.Error, "boom") {
		t.Fatalf("terminal event = %+v, want an error mentioning boom", last)
	}

	stored, err := env.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if stored.Status != store.StatusError {
		t.Errorf("thread status = %q, want error", stored.Status)
	}
}

func TestDelegatedPanicIsRecovered(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title":    "Panic parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	env.opencode.setSend(func(context.Context, provider.SendParams, func(provider.StreamEvent)) (string, string, []string, error) {
		panic("child boom")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := env.server.DelegateTask(ctx, mcp.DelegateRequest{
		ParentThreadID: parent.ID,
		Task:           "explode",
		Wait:           true,
	})
	if err != nil {
		t.Fatalf("DelegateTask error = %v", err)
	}
	if status.Status != "error" || !strings.Contains(status.Error, "child boom") {
		t.Fatalf("delegate status = %+v, want error mentioning child boom", status)
	}

	child, err := env.store.GetThread(status.ChildThreadID)
	if err != nil {
		t.Fatalf("get child: %v", err)
	}
	if child.Status != store.StatusError {
		t.Errorf("child thread status = %q, want error", child.Status)
	}
	if env.server.turnActive(status.ChildThreadID) {
		t.Error("panicking delegated turn still occupies its slot")
	}
}

func TestPruneIdleRuntimeState(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	env.server.hubFor(thread.ID).publish(provider.StreamEvent{
		Type:     provider.EventTextDelta,
		ThreadID: thread.ID,
		Text:     "old",
	})

	task := newDelegateTask(thread.ID, store.ProviderOpenCode, "", "finished")
	task.finish("done", "ok", "")
	env.server.mu.Lock()
	env.server.tasks[task.id] = task
	env.server.mu.Unlock()

	env.server.trackUsage(thread.ID, store.ProviderOpenCode, store.DefaultOpenCodeModel, &provider.UsageInfo{InputTokens: 7})

	env.server.prune(time.Now().Add(usageIdleTTL + time.Minute))

	env.server.mu.Lock()
	_, hubExists := env.server.hubs[thread.ID]
	_, taskExists := env.server.tasks[task.id]
	_, usageExists := env.server.threadUsage[thread.ID]
	env.server.mu.Unlock()
	if hubExists {
		t.Error("idle hub was not pruned")
	}
	if taskExists {
		t.Error("finished task was not pruned")
	}
	if usageExists {
		t.Error("stale thread usage was not pruned")
	}
}

func TestCloseRejectsNewWork(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	env.server.Close()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "too late",
	}, "")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("send after close status = %d, want 503", resp.StatusCode)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodGet, "/api/threads/"+thread.ID+"/events", nil, "")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("events after close status = %d, want 503", resp.StatusCode)
	}
	resp.Body.Close()

	if _, err := env.server.DelegateTask(context.Background(), mcp.DelegateRequest{
		ParentThreadID: thread.ID,
		Task:           "too late",
	}); !errors.Is(err, errServerClosed) {
		t.Errorf("DelegateTask after close error = %v, want %v", err, errServerClosed)
	}

	if _, err := env.server.AskQuestion(context.Background(), mcp.AskQuestionRequest{
		ParentThreadID: thread.ID,
		Questions:      []mcp.QuestionItem{{Question: "late?", Options: []string{"yes"}}},
	}); !errors.Is(err, errServerClosed) {
		t.Errorf("AskQuestion after close error = %v, want %v", err, errServerClosed)
	}
}

func TestDelegateTaskPerParentLimit(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title":    "Cap parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	started, release := blockingSend(t, env)

	tasks := make([]mcp.DelegateStatus, 0, maxActiveDelegationsPerParent)
	for i := 0; i < maxActiveDelegationsPerParent; i++ {
		tasks = append(tasks, delegateDirect(t, env, parent.ID, fmt.Sprintf("task %d", i)))
	}
	for range tasks {
		waitDelegateStarted(t, started)
	}

	_, err := env.server.DelegateTask(context.Background(), mcp.DelegateRequest{
		ParentThreadID: parent.ID,
		Task:           "one too many",
		Wait:           false,
	})
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("over-limit DelegateTask error = %v, want a limit error", err)
	}
	if got := childCount(t, env, parent.ID); got != maxActiveDelegationsPerParent {
		t.Errorf("child threads after rejected delegate = %d, want %d", got, maxActiveDelegationsPerParent)
	}

	release()
	for _, status := range tasks {
		waitDelegateDone(t, env, status.TaskID)
	}

	// The finished tasks no longer occupy slots, so the parent may fan out again.
	next := delegateDirect(t, env, parent.ID, "after release")
	waitDelegateStarted(t, started)
	waitDelegateDone(t, env, next.TaskID)
	if got := childCount(t, env, parent.ID); got != maxActiveDelegationsPerParent+1 {
		t.Errorf("child threads after accepted delegate = %d, want %d", got, maxActiveDelegationsPerParent+1)
	}
}

func TestDelegateTaskGlobalLimit(t *testing.T) {
	env := newTestEnv(t, "")
	parents := make([]store.Thread, 0, 3)
	for i := 0; i < 3; i++ {
		parents = append(parents, env.createThread(t, map[string]any{
			"title":    fmt.Sprintf("Global parent %d", i),
			"cwd":      t.TempDir(),
			"provider": store.ProviderOpenCode,
			"model":    store.DefaultOpenCodeModel,
		}))
	}
	started, release := blockingSend(t, env)

	tasks := make([]mcp.DelegateStatus, 0, maxActiveDelegationsGlobal)
	for _, parent := range parents[:2] {
		for i := 0; i < maxActiveDelegationsPerParent; i++ {
			tasks = append(tasks, delegateDirect(t, env, parent.ID, fmt.Sprintf("%s task %d", parent.Title, i)))
		}
	}
	if len(tasks) != maxActiveDelegationsGlobal {
		t.Fatalf("seeded %d tasks, want %d", len(tasks), maxActiveDelegationsGlobal)
	}
	for range tasks {
		waitDelegateStarted(t, started)
	}

	_, err := env.server.DelegateTask(context.Background(), mcp.DelegateRequest{
		ParentThreadID: parents[2].ID,
		Task:           "global overflow",
		Wait:           false,
	})
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("global over-limit DelegateTask error = %v, want a limit error", err)
	}
	if got := childCount(t, env, parents[2].ID); got != 0 {
		t.Errorf("third parent children after rejected delegate = %d, want 0", got)
	}

	release()
	for _, status := range tasks {
		waitDelegateDone(t, env, status.TaskID)
	}

	// With all eight slots free, the same parent is accepted again.
	next := delegateDirect(t, env, parents[2].ID, "after global release")
	waitDelegateStarted(t, started)
	waitDelegateDone(t, env, next.TaskID)
	if got := childCount(t, env, parents[2].ID); got != 1 {
		t.Errorf("third parent children after accepted delegate = %d, want 1", got)
	}
}

func TestDeleteParentCancelsDelegatedTask(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title":    "Delete parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	started := make(chan struct{}, 1)
	contextDone := make(chan struct{}, 1)
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case contextDone <- struct{}{}:
		default:
		}
		return p.ThreadID, "", nil, ctx.Err()
	})

	status := delegateDirect(t, env, parent.ID, "work until the parent is deleted")
	waitDelegateStarted(t, started)

	resp := env.do(t, http.MethodDelete, "/api/threads/"+parent.ID, nil, "")
	if resp.StatusCode != http.StatusNoContent {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("delete status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	select {
	case <-contextDone:
	case <-time.After(5 * time.Second):
		t.Fatal("delegated provider context was not cancelled by delete")
	}

	env.server.mu.Lock()
	_, stillRegistered := env.server.tasks[status.TaskID]
	env.server.mu.Unlock()
	if stillRegistered {
		t.Error("deleted thread's task is still registered")
	}
	if _, err := env.store.GetThread(status.ChildThreadID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("child thread after parent delete error = %v, want sql.ErrNoRows", err)
	}
}

func TestDelegateTaskRejectsDeletedParent(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title":    "Deleted parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	resp := env.do(t, http.MethodDelete, "/api/threads/"+parent.ID, nil, "")
	if resp.StatusCode != http.StatusNoContent {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("delete status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	_, err := env.server.DelegateTask(context.Background(), mcp.DelegateRequest{
		ParentThreadID: parent.ID,
		Task:           "late work",
		Wait:           false,
	})
	if !errors.Is(err, errThreadDeleted) {
		t.Fatalf("DelegateTask after parent delete error = %v, want %v", err, errThreadDeleted)
	}

	env.server.mu.Lock()
	registered := len(env.server.tasks)
	env.server.mu.Unlock()
	if registered != 0 {
		t.Errorf("tasks registered after rejected delegate = %d, want 0", registered)
	}
	children, err := env.store.ListChildThreads(parent.ID)
	if err != nil {
		t.Fatalf("ListChildThreads(%s): %v", parent.ID, err)
	}
	if len(children) != 0 {
		t.Errorf("child threads after rejected delegate = %d, want 0", len(children))
	}
}

func TestCancelTaskDuringReservationWindow(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title":    "Reservation cancel",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	if _, err := env.server.CancelTask(context.Background(), "task_missing"); err == nil {
		t.Fatal("CancelTask(unknown) error = nil, want an unknown-task error")
	}

	// Publish a reservation exactly as reserveDelegation does, but leave the
	// turn unarmed to model a cancellation landing inside that window.
	task := newDelegateTask(parent.ID, store.ProviderOpenCode, "", "reserved")
	env.server.mu.Lock()
	env.server.tasks[task.id] = task
	env.server.mu.Unlock()
	t.Cleanup(func() { env.server.releaseDelegation(task) })

	status, err := env.server.CancelTask(context.Background(), task.id)
	if err != nil {
		t.Fatalf("CancelTask(reserved) error = %v", err)
	}
	if status.Status != "cancelled" {
		t.Errorf("CancelTask(reserved) status = %q, want cancelled", status.Status)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !task.armTurn("thr_reserved_child", cancel) {
		t.Fatal("armTurn did not report the cancellation that arrived before the turn was armed")
	}
	cancel()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("armed turn context was not cancelled")
	}
}

func TestDeleteRacingDelegateLeavesNoOrphan(t *testing.T) {
	env := newTestEnv(t, "")
	started, release := blockingSend(t, env)
	defer release()

	for i := 0; i < 12; i++ {
		parent := env.createThread(t, map[string]any{
			"title":    fmt.Sprintf("Race parent %d", i),
			"cwd":      t.TempDir(),
			"provider": store.ProviderOpenCode,
			"model":    store.DefaultOpenCodeModel,
		})

		delegated := make(chan struct{})
		go func() {
			defer close(delegated)
			_, _ = env.server.DelegateTask(context.Background(), mcp.DelegateRequest{
				ParentThreadID: parent.ID,
				Task:           "race the delete",
				Wait:           false,
			})
		}()

		resp := env.do(t, http.MethodDelete, "/api/threads/"+parent.ID, nil, "")
		if resp.StatusCode != http.StatusNoContent {
			payload, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("iteration %d delete status = %d: %s", i, resp.StatusCode, payload)
		}
		resp.Body.Close()
		<-delegated

		// Drain any child that did start, so its turn is torn down before the
		// next iteration reuses the fake provider.
	drain:
		for {
			select {
			case <-started:
			default:
				break drain
			}
		}

		children, err := env.store.ListChildThreads(parent.ID)
		if err != nil {
			t.Fatalf("iteration %d: ListChildThreads(%s): %v", i, parent.ID, err)
		}
		if len(children) != 0 {
			t.Fatalf("iteration %d left %d orphaned child threads", i, len(children))
		}
	}
}

func TestDelegateTaskTargetsAnyProviderAndEnforcesDepth(t *testing.T) {
	env := newTestEnv(t, "")
	cwd := t.TempDir()
	acpCalled := make(chan provider.SendParams, 1)
	env.acp.setSend(func(_ context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		acpCalled <- p
		return "acp-child-sess", "acp child reply", nil, nil
	})

	parent := env.createThread(t, map[string]any{
		"cwd":      cwd,
		"provider": store.ProviderOpenCode,
	})

	status, err := env.server.DelegateTask(context.Background(), mcp.DelegateRequest{
		ParentThreadID: parent.ID,
		Title:          "ask acp",
		Task:           "review plan",
		Provider:       store.ProviderACP,
		Model:          "gemini-4-neon-high",
		Wait:           true,
	})
	if err != nil {
		t.Fatalf("DelegateTask(acp) error = %v", err)
	}
	if status.Status != "done" || status.Summary != "acp child reply" {
		t.Fatalf("status = %+v, want done / acp child reply", status)
	}
	gotParams := <-acpCalled
	if gotParams.Model != "gemini-4-neon-high" {
		t.Errorf("acp delegated model = %q, want gemini-4-neon-high", gotParams.Model)
	}
	if gotParams.MCPURL == "" {
		t.Error("expected ACP delegated child to receive MCPURL")
	}

	// Build a depth-2 thread (parent -> child -> grandchild) and verify a 3rd level is rejected.
	grandchild, err := env.store.CreateThread(store.CreateThreadParams{
		Title:          "grandchild",
		CWD:            cwd,
		ParentThreadID: status.ChildThreadID,
		ActiveProvider: store.ProviderOpenCode,
	})
	if err != nil {
		t.Fatalf("CreateThread(grandchild): %v", err)
	}
	if _, err := env.server.DelegateTask(context.Background(), mcp.DelegateRequest{
		ParentThreadID: grandchild.ID,
		Task:           "too deep",
	}); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("DelegateTask at max depth error = %v, want depth limit error", err)
	}
}

func TestRunTurnProvidesRecoverContextForAllProviders(t *testing.T) {
	env := newTestEnv(t, "")
	cwd := t.TempDir()
	recoveredCh := make(chan string, 1)
	env.opencode.setSend(func(_ context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		if p.RecoverContext != nil {
			txt, err := p.RecoverContext()
			if err != nil {
				return "", "", nil, err
			}
			recoveredCh <- txt
		}
		return "oc-sess-1", "ok", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd":      cwd,
		"provider": store.ProviderOpenCode,
	})

	events, cancelStream := env.openSSE(t, thread.ID)
	defer cancelStream()

	// Turn 1: establishes opencode_session_id and opencode_synced_seq.
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "first turn",
	}, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("turn 1 status = %d", resp.StatusCode)
	}
	readUntil(t, events, isDone)

	// Turn 2: RecoverContext must now be wired for OpenCode too.
	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "second turn",
	}, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("turn 2 status = %d", resp.StatusCode)
	}
	readUntil(t, events, isDone)

	select {
	case recovered := <-recoveredCh:
		if !strings.Contains(recovered, "first turn") {
			t.Errorf("RecoverContext = %q, want it to include 'first turn'", recovered)
		}
	default:
		t.Fatal("expected RecoverContext to be provided on second OpenCode turn")
	}
}

func TestCodexParentReceivesMCPURLAndDelegatesToAllProviders(t *testing.T) {
	codex := newFakeProvider(store.ProviderCodex, []provider.ModelInfo{
		{Provider: store.ProviderCodex, ID: store.DefaultCodexModel, Label: "Codex"},
	})
	codex.setCapabilities(provider.Capabilities{
		SupportsMCP:        true,
		PersistentSessions: true,
		SupportsImages:     true,
	})
	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.Providers[store.ProviderCodex] = codex
	})

	parent := env.createThread(t, map[string]any{
		"title":    "Codex parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderCodex,
		"model":    store.DefaultCodexModel,
	})

	scanner, closeSSE := env.openSSE(t, parent.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+parent.ID+"/messages", map[string]any{
		"content": "delegate the work",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	events := readUntil(t, scanner, isDone)
	if last := events[len(events)-1]; last.Type != provider.EventDone {
		t.Fatalf("parent turn ended with %+v", last)
	}

	parentCall := codex.lastCall(t)
	wantParentURL := env.server.mcpURL(parent.ID)
	if parentCall.MCPURL != wantParentURL {
		t.Fatalf("parent codex MCPURL = %q, want %q", parentCall.MCPURL, wantParentURL)
	}
	if !strings.Contains(parentCall.MCPURL, "/mcp?thread_id="+parent.ID) ||
		!strings.Contains(parentCall.MCPURL, "key="+env.server.threadMCPKey(parent.ID)) {
		t.Errorf("parent codex MCPURL = %q, want thread-scoped /mcp with key", parentCall.MCPURL)
	}

	delegate := func(targetProvider string) mcp.DelegateStatus {
		t.Helper()
		resp := env.do(t, http.MethodPost, env.mcpPath(parent.ID), map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "delegate_task",
				"arguments": map[string]any{
					"title":    "delegate to " + targetProvider,
					"task":     "work for " + targetProvider,
					"provider": targetProvider,
					"wait":     true,
				},
			},
		}, "")
		status := toolStatus(t, decodeResponse[map[string]any](t, resp))
		if status.Status != "done" {
			t.Fatalf("delegate to %s status = %+v, want done", targetProvider, status)
		}
		if status.ChildThreadID == "" {
			t.Fatalf("delegate to %s missing childThreadId: %+v", targetProvider, status)
		}

		child, err := env.store.GetThread(status.ChildThreadID)
		if err != nil {
			t.Fatalf("get %s child thread: %v", targetProvider, err)
		}
		if child.ParentThreadID == nil || *child.ParentThreadID != parent.ID {
			t.Errorf("%s child parent = %v, want %s", targetProvider, child.ParentThreadID, parent.ID)
		}
		if child.ActiveProvider != targetProvider {
			t.Errorf("%s child provider = %q, want %q", targetProvider, child.ActiveProvider, targetProvider)
		}
		return status
	}

	childIDs := make(map[string]string, 3)
	var codexChildID string
	for _, targetProvider := range []string{store.ProviderOpenCode, store.ProviderACP, store.ProviderCodex} {
		status := delegate(targetProvider)
		childIDs[targetProvider] = status.ChildThreadID
		if targetProvider == store.ProviderCodex {
			codexChildID = status.ChildThreadID
		}
	}

	codexChildCall := codex.lastCall(t)
	wantChildURL := env.server.mcpURL(codexChildID)
	if codexChildCall.ThreadID != codexChildID {
		t.Errorf("codex child SendParams.ThreadID = %q, want %q", codexChildCall.ThreadID, codexChildID)
	}
	if codexChildCall.MCPURL != wantChildURL {
		t.Errorf("codex child MCPURL = %q, want %q", codexChildCall.MCPURL, wantChildURL)
	}

	children, err := env.store.ListChildThreads(parent.ID)
	if err != nil {
		t.Fatalf("ListChildThreads(%s): %v", parent.ID, err)
	}
	if len(children) != 3 {
		t.Fatalf("child threads = %d, want 3", len(children))
	}
	for _, child := range children {
		found := false
		for _, wantID := range childIDs {
			if child.ID == wantID {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("unexpected child thread %s", child.ID)
		}
	}
}

// A cancellation that lands before the parent card exists cannot update it;
// persisting the card afterwards must still record the terminal status.
func TestPersistSubagentCardAfterCancelRecordsTerminal(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{"title": "Parent", "cwd": t.TempDir()})

	task := newDelegateTask(parent.ID, store.ProviderOpenCode, "", "late card")
	if !task.finish("cancelled", "", "") {
		t.Fatal("finish returned false for a running task")
	}
	env.server.persistSubagentCard(task)

	messages, err := env.store.ListMessages(parent.ID)
	if err != nil {
		t.Fatalf("list parent messages: %v", err)
	}
	var card subagentCard
	found := false
	for _, msg := range messages {
		if msg.Role != store.RoleSystem || !strings.Contains(msg.Content, `"kind":"subagent"`) {
			continue
		}
		if err := json.Unmarshal([]byte(msg.Content), &card); err != nil {
			t.Fatalf("decode card: %v", err)
		}
		found = true
	}
	if !found {
		t.Fatal("no subagent card persisted")
	}
	if card.Status != "cancelled" {
		t.Fatalf("card status = %q, want cancelled", card.Status)
	}
}

// An agent may only read, wait on or cancel tasks its own thread delegated,
// even when it knows another thread's task id.
func TestMCPTaskToolsAreScopedToTheParentThread(t *testing.T) {
	env := newTestEnv(t, "")
	owner := env.createThread(t, map[string]any{"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel})
	other := env.createThread(t, map[string]any{"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel})

	task := newDelegateTask(owner.ID, store.ProviderOpenCode, "", "reserved")
	env.server.mu.Lock()
	env.server.tasks[task.id] = task
	env.server.mu.Unlock()
	t.Cleanup(func() { env.server.releaseDelegation(task) })

	call := func(threadID, tool string, args map[string]any) string {
		t.Helper()
		resp := env.do(t, http.MethodPost, env.mcpPath(threadID), map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": tool, "arguments": args},
		}, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s as %s: HTTP %d", tool, threadID, resp.StatusCode)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return string(body)
	}

	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"task_result", map[string]any{"taskId": task.id}},
		{"wait_tasks", map[string]any{"taskIds": []string{task.id}}},
		{"cancel_task", map[string]any{"taskId": task.id}},
	} {
		if got := call(other.ID, c.tool, c.args); !strings.Contains(got, "unknown task") {
			t.Errorf("%s from another thread = %s, want unknown task", c.tool, got)
		}
	}
	if snap := task.snapshot(); snap.Status != "running" {
		t.Fatalf("task status after foreign cancel = %q, want running", snap.Status)
	}
	if got := call(owner.ID, "cancel_task", map[string]any{"taskId": task.id}); !strings.Contains(got, `cancelled`) {
		t.Errorf("cancel_task from owner = %s, want cancelled", got)
	}
}
