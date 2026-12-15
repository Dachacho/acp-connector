package httpapi

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

func TestDelegationStateful(t *testing.T) {
	for _, seed := range []int64{7, 41, 103, 997} {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			env := newTestEnv(t, "")
			s := env.server
			ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
			defer stop()
			parent := env.createThread(t, map[string]any{"title": "Parent", "cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel})

			// Hold a real reservation open across cancellation, before DelegateTask's
			// usual armTurn step. Only this manually reserved task needs manual release.
			early, err := s.reserveDelegation(parent.ID, store.ProviderOpenCode, "", "early")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.CancelTask(ctx, early.id); err != nil {
				t.Fatal(err)
			}
			_, cancel := context.WithCancel(ctx)
			defer cancel()
			if !early.armTurn("early-child", cancel) {
				t.Fatal("lost pending cancellation")
			}
			cancel()
			s.releaseDelegation(early)

			type gate struct {
				started chan struct{}
				result  chan error
			}
			gates := map[string]gate{}
			for i := range 8 {
				gates[fmt.Sprint(i)] = gate{make(chan struct{}), make(chan error, 1)}
			}
			env.opencode.setSend(func(turn context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
				g := gates[p.Prompt]
				close(g.started)
				select {
				case err := <-g.result:
					return p.ThreadID, "reply", nil, err
				case <-turn.Done():
					return "", "", nil, turn.Err()
				case <-ctx.Done():
					return "", "", nil, ctx.Err()
				}
			})
			wait := func(ch <-chan struct{}, label string) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatalf("timeout waiting for %s", label)
				}
			}
			check := func(task *delegateTask, want string) {
				t.Helper()
				wait(task.done, task.title)
				st := task.snapshot()
				// The MCP names for succeeded and failed are done and error.
				if (st.Status != "done" && st.Status != "error" && st.Status != "cancelled") || (want != "" && st.Status != want) || strings.Contains(st.Error, "internal error:") || task.active() {
					t.Fatalf("task %s: %+v, expected terminal %q", task.title, st, want)
				}
			}
			check(early, "cancelled")

			// First exercise each outcome with a known winner. Then race completion
			// and cancellation against deletion, retaining pointers across map removal.
			for round := range 2 {
				var tasks [4]*delegateTask
				var workers sync.WaitGroup
				for _, i := range rng.Perm(len(tasks)) {
					prompt := fmt.Sprint(round*4 + i)
					workers.Go(func() {
						st, err := s.DelegateTask(ctx, mcp.DelegateRequest{ParentThreadID: parent.ID, Task: prompt})
						if err != nil {
							t.Errorf("delegate %s: %v", prompt, err)
							return
						}
						s.mu.Lock()
						tasks[i] = s.tasks[st.TaskID]
						s.mu.Unlock()
					})
				}
				ready := make(chan struct{})
				go func() { workers.Wait(); close(ready) }()
				wait(ready, "delegates")
				for _, task := range tasks {
					if task == nil {
						t.Fatal("missing reservation")
					}
					wait(gates[task.title].started, task.title)
				}
				outcomes := rng.Perm(4)
				failure := errors.New("provider failed")
				var actions []func()
				for i, task := range tasks {
					outcome := outcomes[i]
					if outcome == 3 || (round == 1 && rng.Intn(2) == 0) {
						actions = append(actions, func() {
							if _, err := s.CancelTask(ctx, task.id); err != nil && (round == 0 || !strings.Contains(err.Error(), "unknown task")) {
								t.Errorf("cancel: %v", err)
							}
						})
					}
					if outcome != 3 {
						actions = append(actions, func() { gates[task.title].result <- []error{nil, failure, context.Canceled}[outcome] })
					}
				}
				if round == 1 {
					actions = append(actions, func() {
						req, err := http.NewRequestWithContext(ctx, http.MethodDelete, env.ts.URL+"/api/threads/"+parent.ID, nil)
						if err != nil {
							t.Error(err)
							return
						}
						resp, err := env.ts.Client().Do(req)
						if err != nil {
							t.Error(err)
							return
						}
						defer resp.Body.Close()
						if resp.StatusCode != http.StatusNoContent {
							t.Errorf("delete: %s", resp.Status)
						}
					})
				}
				for _, i := range rng.Perm(len(actions)) {
					workers.Go(actions[i])
				}
				settled := make(chan struct{})
				go func() { workers.Wait(); close(settled) }()
				wait(settled, "actions")
				for i, task := range tasks {
					want := ""
					if round == 0 {
						want = []string{"done", "error", "cancelled", "cancelled"}[outcomes[i]]
					}
					check(task, want)
				}
				s.mu.Lock()
				active := 0
				for _, task := range s.tasks {
					if task.active() {
						active++
					}
				}
				s.mu.Unlock()
				if active != 0 {
					t.Fatalf("round %d: %d active slots", round, active)
				}
			}
		})
	}
}
