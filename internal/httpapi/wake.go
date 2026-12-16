package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/store"
)

// Delegated tasks are asynchronous: the parent is told to end its turn, and
// the server wakes it with the results once they land. A finished task is owed
// to its parent until a tool call returns its terminal status (wait_tasks,
// task_result, delegate_task with wait) or a wake turn carries it. Long
// blocking tool calls are what used to strand parents: agent HTTP clients and
// provider idle timers give up long before a slow child finishes.

// defaultTaskWaitLimit caps every blocking task wait. It stays well under the
// ~5 min header timeout of Node MCP clients and the provider turn idle timers.
const defaultTaskWaitLimit = 45 * time.Second

// wakeNext is attached to every still-running task returned to an agent.
const wakeNext = "Completion wakes this thread: the result arrives as a new message. Do not wait on it or poll it. Continue other work, and end your turn when none is left."

// wakePrefix marks a server-sent wake message so the UI can render it as a
// notice instead of a user bubble.
const wakePrefix = "[subagent results]"

const wakeSummaryLimit = 4000

func (s *Server) taskWaitTimeout() time.Duration {
	if s.taskWaitLimit > 0 {
		return s.taskWaitLimit
	}
	return defaultTaskWaitLimit
}

// beginWait registers a blocked waiter so a completion racing the wait is
// delivered through the tool call instead of a duplicate wake.
func (t *delegateTask) beginWait() {
	t.mu.Lock()
	t.waiters++
	t.mu.Unlock()
}

// endWait unregisters a waiter. delivered reports whether the caller is
// returning the task's terminal status to the agent.
func (t *delegateTask) endWait(delivered bool) {
	t.mu.Lock()
	t.waiters--
	if delivered && t.status != "running" {
		t.delivered = true
	}
	t.mu.Unlock()
}

// markDelivered records that the agent received the terminal status.
func (t *delegateTask) markDelivered() {
	t.mu.Lock()
	if t.status != "running" {
		t.delivered = true
	}
	t.mu.Unlock()
}

// claimWake reports whether the task still owes its parent a wake and, if so,
// claims it so it is queued exactly once.
func (t *delegateTask) claimWake() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.parentID == "" || t.status == "running" || t.delivered || t.wakeQueued || t.noWake || t.waiters > 0 {
		return false
	}
	t.wakeQueued = true
	return true
}

// owed reports whether a queued wake still has to carry this task.
func (t *delegateTask) owed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.delivered && !t.noWake
}

// suppressWakes drops wakes for every task of parentID: the user pressed Stop
// on the parent, so finished children must not restart it on their own.
func (s *Server) suppressWakes(parentID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, task := range s.tasks {
		if task.parentID != parentID {
			continue
		}
		task.mu.Lock()
		task.noWake = true
		task.mu.Unlock()
	}
	delete(s.wakes, parentID)
}

// maybeWake queues task's result for its parent when nobody else will deliver
// it, then tries to deliver.
func (s *Server) maybeWake(task *delegateTask) {
	if task == nil || !task.claimWake() {
		return
	}
	s.mu.Lock()
	s.wakes[task.parentID] = append(s.wakes[task.parentID], task)
	s.mu.Unlock()
	s.deliverWakes(task.parentID)
}

// wakeLaunchHook, when non-nil, overrides wake turn launching so tests can
// deterministically interleave a racing turn finishing with wake delivery.
var wakeLaunchHook func(s *Server, thread *store.Thread, providerName, model, content string) error

func wakeLaunchPrompt(s *Server, thread *store.Thread, providerName, model, content string) error {
	if wakeLaunchHook != nil {
		return wakeLaunchHook(s, thread, providerName, model, content)
	}
	_, _, err := s.launchPrompt(context.Background(), thread, providerName, model, content, nil, "", nil)
	return err
}

// deliverWakes starts a parent turn carrying every owed result. A busy parent
// keeps them pending; its turn end calls this again.
func (s *Server) deliverWakes(parentID string) {
	for {
		s.mu.Lock()
		pending := s.wakes[parentID]
		_, gone := s.deleted[parentID]
		if len(pending) == 0 || s.closed || gone || s.turns[parentID] != nil {
			if gone {
				delete(s.wakes, parentID)
			}
			s.mu.Unlock()
			return
		}
		delete(s.wakes, parentID)
		s.mu.Unlock()

		owed := pending[:0]
		for _, task := range pending {
			if task.owed() {
				owed = append(owed, task)
			}
		}
		if len(owed) == 0 {
			return
		}
		thread, err := s.store.GetThread(parentID)
		if err != nil {
			return
		}
		name, model := s.resolveThreadProviderModel(thread, "", "")
		if s.providers[name] == nil {
			s.logger.Printf("wake %s: provider %q unavailable", parentID, name)
			return
		}
		if err := s.prepareThreadWorktree(context.Background(), thread); err != nil {
			s.logger.Printf("wake %s: %v", parentID, err)
			return
		}
		err = wakeLaunchPrompt(s, thread, name, model, wakeMessage(owed))
		if errors.Is(err, errTurnRunning) {
			// Another turn won the slot. Requeue these results; if that turn
			// already finished (and its own end-of-turn pass ran before the
			// requeue) retry immediately so they are never stranded.
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}
			if _, gone := s.deleted[parentID]; gone {
				delete(s.wakes, parentID)
				s.mu.Unlock()
				return
			}
			s.wakes[parentID] = append(owed, s.wakes[parentID]...)
			if s.turns[parentID] != nil {
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			continue
		}
		if err != nil {
			s.logger.Printf("wake %s: %v", parentID, err)
			return
		}
		for _, task := range owed {
			task.markDelivered()
		}
		return
	}
}

func wakeMessage(tasks []*delegateTask) string {
	var b strings.Builder
	b.WriteString(wakePrefix)
	if len(tasks) == 1 {
		b.WriteString(" A delegated task finished.\n")
	} else {
		fmt.Fprintf(&b, " %d delegated tasks finished.\n", len(tasks))
	}
	for _, task := range tasks {
		snap := task.snapshot()
		fmt.Fprintf(&b, "\n### %s (%s) — %s\n", task.title, snap.TaskID, snap.Status)
		body := firstNonEmpty(snap.Summary, snap.Error)
		if body != "" {
			b.WriteString(truncateTail(strings.TrimSpace(body), wakeSummaryLimit))
			b.WriteString("\n")
		}
	}
	b.WriteString("\nContinue with these results. Use task_result for a task's full status.")
	return b.String()
}

// waitOutcome decorates a snapshot returned from a bounded wait.
func waitOutcome(task *delegateTask, timedOut bool) mcp.DelegateStatus {
	snap := task.snapshot()
	if snap.Status == "running" {
		snap.WaitTimedOut = timedOut
		snap.Next = wakeNext
	}
	return snap
}
