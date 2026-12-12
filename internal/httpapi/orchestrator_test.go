package httpapi

import (
	"context"
	"database/sql"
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
		_ = env.server.CancelTask(context.Background(), task.id)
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

	if err := env.server.CancelTask(context.Background(), "task_missing"); err == nil {
		t.Fatal("CancelTask(unknown) error = nil, want an unknown-task error")
	}

	// Publish a reservation exactly as reserveDelegation does, but leave the
	// turn unarmed to model a cancellation landing inside that window.
	task := newDelegateTask(parent.ID, "reserved")
	env.server.mu.Lock()
	env.server.tasks[task.id] = task
	env.server.mu.Unlock()
	t.Cleanup(func() { env.server.releaseDelegation(task) })

	if err := env.server.CancelTask(context.Background(), task.id); err != nil {
		t.Fatalf("CancelTask(reserved) error = %v", err)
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
