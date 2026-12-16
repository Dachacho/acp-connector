package httpapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	// A delegated fan-out is bounded so one agent cannot fork an unbounded
	// number of provider turns on a low-RAM machine.
	maxActiveDelegationsGlobal    = 8
	maxActiveDelegationsPerParent = 4
	// Prevent recursive delegation chains (e.g. ACP -> ACP -> ACP) from
	// fork-bombing when MCP-capable providers are used as delegation targets.
	maxDelegationDepth = 2
)

// --- delegation (mcp.Delegator) ----------------------------------------

type delegateTask struct {
	id        string
	parentID  string
	provider  string
	model     string
	title     string
	createdAt time.Time
	// cancel is installed once at reservation and never replaced, so Close and
	// CancelTask can call it safely even while the reservation is still being
	// filled in (the wrapper is a no-op until the turn context is armed).
	cancel context.CancelFunc
	done   chan struct{}

	// mu guards every field that is filled in after the task is published, so
	// CancelTask, DELETE, and the child goroutine can all read them safely.
	mu            sync.Mutex
	childThreadID string
	cardMessageID string
	innerCancel   context.CancelFunc
	// cancelPending remembers a cancellation that arrived before the turn
	// context was armed, so it is applied as soon as the task starts.
	cancelPending bool
	status        string
	summary       string
	errText       string
	finishedAt    time.Time
	// Wake bookkeeping (see wake.go): blocked tool-call waiters, whether the
	// parent already received the terminal status, whether a wake is queued,
	// and whether the user's Stop on the parent cancelled wakes.
	waiters    int
	delivered  bool
	wakeQueued bool
	noWake     bool
}

// newDelegateTask reserves a task slot in the running state. The caller must
// publish it under s.mu before doing any slow work.
func newDelegateTask(parentID, providerName, model, title string) *delegateTask {
	task := &delegateTask{
		id:        "task_" + shortID(),
		parentID:  parentID,
		provider:  providerName,
		model:     model,
		title:     title,
		createdAt: time.Now(),
		done:      make(chan struct{}),
		status:    "running",
	}
	task.cancel = task.cancelTurn
	return task
}

// cancelTurn cancels the delegated turn once beginTurn has armed it. Before
// that it is a no-op, so a cancellation racing the reservation never panics.
func (t *delegateTask) cancelTurn() {
	t.mu.Lock()
	cancel := t.innerCancel
	if cancel == nil {
		t.cancelPending = true
	}
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// active reports whether the task still occupies a delegation slot.
func (t *delegateTask) active() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status == "running"
}

// childID returns the delegated child thread id, or "" while the task is still
// being reserved.
func (t *delegateTask) childID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.childThreadID
}

// armTurn publishes the child thread and its turn cancellation, reporting
// whether a cancellation arrived before the turn existed so the caller can
// apply it to the freshly armed context.
func (t *delegateTask) armTurn(childID string, cancel context.CancelFunc) (cancelPending bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.childThreadID = childID
	t.innerCancel = cancel
	return t.cancelPending
}

// setCardID records the persisted parent-thread card message once it exists.
func (t *delegateTask) setCardID(id string) {
	t.mu.Lock()
	t.cardMessageID = id
	t.mu.Unlock()
}

func (t *delegateTask) cardID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cardMessageID
}

// subagentCard is the JSON content of the RoleSystem message that persists a
// delegated child card in the parent transcript, so it survives reloads.
type subagentCard struct {
	Kind          string `json:"kind"`
	TaskID        string `json:"taskId"`
	ChildThreadID string `json:"childThreadId"`
	Title         string `json:"title"`
	Status        string `json:"status"`
	Summary       string `json:"summary"`
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
	provider.SubagentTiming
}

// finish applies a terminal status. The first terminal transition wins, so a
// completion racing a cancellation cannot overwrite the winner.
func (t *delegateTask) finish(status, summary, errText string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status != "running" {
		return false
	}
	t.status = status
	t.finishedAt = time.Now()
	if summary != "" {
		t.summary = summary
	}
	if errText != "" {
		t.errText = errText
	}
	return true
}

// terminalBefore reports whether the task finished before cutoff.
func (t *delegateTask) terminalBefore(cutoff time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status != "running" && !t.finishedAt.IsZero() && t.finishedAt.Before(cutoff)
}

func (t *delegateTask) timing() provider.SubagentTiming {
	t.mu.Lock()
	defer t.mu.Unlock()
	timing := provider.SubagentTiming{StartedAt: t.createdAt.UnixMilli()}
	if !t.finishedAt.IsZero() {
		timing.FinishedAt = t.finishedAt.UnixMilli()
	}
	return timing
}

func (t *delegateTask) snapshot() mcp.DelegateStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return mcp.DelegateStatus{
		TaskID:        t.id,
		ChildThreadID: t.childThreadID,
		Status:        t.status,
		Summary:       t.summary,
		Error:         t.errText,
		Provider:      t.provider,
		Model:         t.model,
	}
}

// hasActiveDelegations reports whether any running delegated task descends
// from threadID (directly or through nested delegation). Delegated children
// default to the parent's cwd, so a resolve must not remove that worktree
// while one is still working in it.
func (s *Server) hasActiveDelegations(threadID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	parentOf := make(map[string]string, len(s.tasks))
	for _, task := range s.tasks {
		if child := task.childID(); child != "" {
			parentOf[child] = task.parentID
		}
	}
	for _, task := range s.tasks {
		if !task.active() {
			continue
		}
		cur := task.parentID
		for depth := 0; cur != "" && depth <= len(s.tasks); depth++ {
			if cur == threadID {
				return true
			}
			cur = parentOf[cur]
		}
	}
	return false
}

// reserveDelegation atomically enforces the global and per-parent caps and
// publishes a running placeholder for the new task. The placeholder is what
// makes the reservation visible to concurrent delegates; it is removed again by
// releaseDelegation if the child thread or its turn cannot be created.
func (s *Server) reserveDelegation(parentID, providerName, model, title string) (*delegateTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// A DELETE that already committed must reject the delegation outright: its
	// cascade has run, so any child thread created now would be orphaned.
	if _, gone := s.deleted[parentID]; gone {
		return nil, errThreadDeleted
	}
	if s.closed {
		return nil, errServerClosed
	}

	global, perParent := 0, 0
	for _, task := range s.tasks {
		if !task.active() {
			continue
		}
		global++
		if task.parentID == parentID {
			perParent++
		}
	}
	if global >= maxActiveDelegationsGlobal {
		return nil, fmt.Errorf("delegation limit reached: %d tasks already running", maxActiveDelegationsGlobal)
	}
	if perParent >= maxActiveDelegationsPerParent {
		return nil, fmt.Errorf("delegation limit reached: %d tasks already running for this thread", maxActiveDelegationsPerParent)
	}

	task := newDelegateTask(parentID, providerName, model, title)
	s.tasks[task.id] = task
	return task, nil
}

// delegationDepth counts how many ancestor threads parentID sits beneath.
func (s *Server) delegationDepth(parentID string) int {
	depth := 0
	cur := strings.TrimSpace(parentID)
	seen := make(map[string]struct{}, maxDelegationDepth+1)
	for cur != "" && depth <= maxDelegationDepth {
		if _, dup := seen[cur]; dup {
			break
		}
		seen[cur] = struct{}{}
		t, err := s.store.GetThread(cur)
		if err != nil || t.ParentThreadID == nil || strings.TrimSpace(*t.ParentThreadID) == "" {
			break
		}
		depth++
		cur = strings.TrimSpace(*t.ParentThreadID)
	}
	return depth
}

// releaseDelegation discards a reservation that never became a real task and
// wakes anyone waiting on its done channel.
func (s *Server) releaseDelegation(task *delegateTask) {
	if task == nil {
		return
	}
	s.mu.Lock()
	if s.tasks[task.id] == task {
		delete(s.tasks, task.id)
	}
	s.mu.Unlock()
	close(task.done)
}

// DelegateTask implements mcp.Delegator.
func (s *Server) DelegateTask(ctx context.Context, req mcp.DelegateRequest) (mcp.DelegateStatus, error) {
	taskText := strings.TrimSpace(req.Task)
	if taskText == "" {
		return mcp.DelegateStatus{}, errors.New("task is required")
	}

	cwd := strings.TrimSpace(req.CWD)
	parentID := strings.TrimSpace(req.ParentThreadID)
	if cwd == "" && parentID != "" {
		if parent, err := s.store.GetThread(parentID); err == nil {
			cwd = parent.CWD
		}
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if cwd == "" {
		return mcp.DelegateStatus{}, errors.New("cwd is required")
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = filepath.Clean(abs)
	}
	if err := unsafeThreadCWD(cwd); err != nil {
		return mcp.DelegateStatus{}, err
	}

	if parentID != "" && s.delegationDepth(parentID) >= maxDelegationDepth {
		return mcp.DelegateStatus{}, fmt.Errorf("delegation depth limit reached (max %d)", maxDelegationDepth)
	}

	prefs, err := s.preferences()
	if err != nil {
		return mcp.DelegateStatus{}, err
	}
	targetProvider, model := prefs.worker()
	if strings.TrimSpace(req.Model) == "" {
		// Warm discovery even when this task uses a provider default.
		s.liveModels(ctx, cwd)
		if err := ctx.Err(); err != nil {
			return mcp.DelegateStatus{}, err
		}
	}
	if strings.TrimSpace(req.Provider) != "" || strings.TrimSpace(req.Model) != "" {
		targetProvider, model, err = s.ResolveModel(ctx, cwd, req.Provider, req.Model, prefs.Pins)
		if err != nil {
			return mcp.DelegateStatus{}, err
		}
	}
	if s.providers[targetProvider] == nil {
		return mcp.DelegateStatus{}, fmt.Errorf("provider %q unavailable", targetProvider)
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = truncateText(firstLine(taskText), 60)
	}

	// Check the caps and reserve the slot in one critical section so racing
	// delegates cannot both observe a free slot and overshoot the limit.
	task, err := s.reserveDelegation(parentID, targetProvider, model, title)
	if err != nil {
		return mcp.DelegateStatus{}, err
	}

	child, err := s.store.CreateThread(store.CreateThreadParams{
		Title:          title,
		CWD:            cwd,
		ParentThreadID: parentID,
		ActiveProvider: targetProvider,
		ActiveModel:    model,
		Status:         store.StatusRunning,
	})
	if err != nil {
		s.releaseDelegation(task)
		return mcp.DelegateStatus{}, err
	}

	taskCtx, turn, err := s.beginTurn(child.ID, targetProvider, model)
	if err != nil {
		s.releaseDelegation(task)
		// The child was created for this task alone; don't leave it behind.
		_, _ = s.store.DeleteThreadTree(child.ID)
		if errors.Is(err, errServerClosed) {
			return mcp.DelegateStatus{}, err
		}
		return mcp.DelegateStatus{}, errors.New("a turn is already running in the child thread")
	}

	// Arm the task and check for a concurrent parent DELETE in one critical
	// section: DELETE either observes the armed child id and removes its row,
	// or this check observes the deletion and unwinds the child here. Either
	// way no orphaned child thread is left behind in SQLite.
	s.mu.Lock()
	_, parentGone := s.deleted[parentID]
	cancelPending := false
	if !parentGone {
		cancelPending = task.armTurn(child.ID, turn.cancel)
	}
	s.mu.Unlock()

	if parentGone {
		s.endTurn(child.ID, turn)
		_, _ = s.store.DeleteThreadTree(child.ID)
		s.releaseDelegation(task)
		return mcp.DelegateStatus{}, errThreadDeleted
	}
	if cancelPending {
		turn.cancel()
	}

	if !s.spawn(func() {
		s.runDelegated(taskCtx, turn, task, child, taskText, model)
	}) {
		s.endTurn(child.ID, turn)
		_, _ = s.store.DeleteThreadTree(child.ID)
		s.releaseDelegation(task)
		return mcp.DelegateStatus{}, errServerClosed
	}
	// Persist the card only once the child really runs, so a failed spawn
	// leaves no card behind.
	s.persistSubagentCard(task)

	if !req.Wait {
		return waitOutcome(task, false), nil
	}
	return s.boundedWait(ctx, task), nil
}

// boundedWait blocks until task finishes, the caller goes away, or the wait
// limit passes. A wait that ends without delivering a terminal status hands
// the task back to the wake path, so its result still reaches the parent.
func (s *Server) boundedWait(ctx context.Context, task *delegateTask) mcp.DelegateStatus {
	task.beginWait()
	timer := time.NewTimer(s.taskWaitTimeout())
	defer timer.Stop()
	timedOut := false
	select {
	case <-task.done:
	case <-ctx.Done():
	case <-timer.C:
		timedOut = true
	}
	out := waitOutcome(task, timedOut)
	delivered := out.Status != "running" && ctx.Err() == nil
	task.endWait(delivered)
	if !delivered {
		s.maybeWake(task)
	}
	return out
}

func (s *Server) runDelegated(ctx context.Context, turn *turnState, task *delegateTask, child *store.Thread, taskText, model string) {
	clean := false
	defer func() {
		s.dispatchAfterTurn(child.ID, clean)
		// The child may itself be a parent whose tasks finished meanwhile.
		s.deliverWakes(child.ID)
		// done is closed by now, so a blocked waiter has had its chance.
		s.maybeWake(task)
	}()
	defer close(task.done)
	defer s.endTurn(child.ID, turn)
	defer s.finishNativeMirrors(child.ID)
	defer func() {
		if r := recover(); r != nil {
			s.logger.Printf("delegated task %s panic: %v\n%s", task.id, r, debug.Stack())
			message := fmt.Sprintf("internal error: %v", r)
			if task.finish("error", "", message) {
				s.updateSubagentCard(task, "error", message)
				s.publishSubagent(task, "error", message)
			}
			_ = s.store.SetThreadStatus(child.ID, store.StatusError)
			s.finishTurn(s.hubFor(child.ID), turn, child.ID, provider.StreamEvent{
				Type:     provider.EventError,
				ThreadID: child.ID,
				Error:    message,
			})
		}
	}()

	h := s.hubFor(child.ID)

	fail := func(err error) {
		cancelled := ctx.Err() != nil || errors.Is(err, context.Canceled)
		status := "error"
		threadStatus := store.StatusError
		message := err.Error()
		if cancelled {
			status = "cancelled"
			threadStatus = store.StatusIdle
			message = "cancelled"
		}
		if task.finish(status, "", message) {
			s.updateSubagentCard(task, status, message)
			s.publishSubagent(task, status, message)
		}
		_ = s.store.SetThreadStatus(child.ID, threadStatus)
		if cancelled {
			s.finishTurn(h, turn, child.ID, provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: "cancelled"})
			return
		}
		s.finishTurn(h, turn, child.ID, provider.StreamEvent{Type: provider.EventError, ThreadID: child.ID, Error: err.Error()})
	}

	targetProvider := firstNonEmpty(task.provider, child.ActiveProvider, store.ProviderOpenCode)
	p := s.providers[targetProvider]
	if p == nil {
		fail(fmt.Errorf("%s provider unavailable", targetProvider))
		return
	}

	userMsg, err := s.store.AppendMessage(store.AppendMessageParams{
		ThreadID: child.ID,
		Role:     store.RoleUser,
		Provider: targetProvider,
		Model:    model,
		Content:  taskText,
	})
	if err != nil {
		fail(err)
		return
	}

	// Announce the child immediately so the parent card appears before the
	// provider emits its first delta.
	s.publishSubagent(task, "running", taskText)
	lastProgress := time.Now()

	// Keep only the newest output for the parent card: the head is never shown
	// and a growing builder would make every update O(transcript).
	progress := ""
	emit := func(event provider.StreamEvent) {
		if event.Type == provider.EventChildSession {
			// The delegated worker spawned its own subagent: mirror it under
			// the child thread so every level stays openable.
			s.startMirroredChild(child, event)
			return
		}
		if event.Type == provider.EventSubagent && event.Native {
			if childID, t := s.mirrorNativeSubagent(child, targetProvider, event); childID != "" {
				event.ChildThreadID = childID
				event.Native = false
				event.SubagentTiming = t
			}
		}
		if event.Type == provider.EventUsage && event.Usage != nil {
			s.trackUsage(child.ID, targetProvider, model, event.Usage)
		}
		s.trackProviderQuestion(child.ID, p, event)
		// Child turns stream through the same hub + snapshot path as normal
		// turns, so opening the child thread shows live thoughts and tools.
		s.publishTurnEvent(h, turn, event, child.ID)

		text := event.Text
		switch event.Type {
		case provider.EventTextDelta:
			progress = truncateTail(progress+event.Text, subagentLimit)
			text = progress
		case provider.EventToolStart, provider.EventToolEnd:
			// Tool transitions are rare and meaningful: always forward them.
			s.publishSubagent(task, "running", event.Summary)
			return
		case provider.EventError:
			text = event.Error
		}
		if text == "" {
			text = progress
		}
		if time.Since(lastProgress) < subagentThrottle {
			return
		}
		lastProgress = time.Now()
		s.publishSubagent(task, "running", text)
	}

	savedSessionID, _ := s.providerSession(child, targetProvider)
	params := provider.SendParams{
		ThreadID:  child.ID,
		SessionID: savedSessionID,
		CWD:       child.CWD,
		Model:     model,
		Prompt:    taskText,
		Busy:      s.mcpBusy(child.ID),
	}
	if cp, ok := p.(provider.CapableProvider); ok {
		if cp.Capabilities().SupportsMCP {
			params.MCPURL = s.mcpURL(child.ID)
		}
	} else if targetProvider == store.ProviderACP {
		params.MCPURL = s.mcpURL(child.ID)
	}
	sessionID, finalText, summaries, err := s.sendWithCheckpoint(ctx, p, params, emit, userMsg.Seq)
	if sessionID != "" {
		_ = s.store.SetProviderSession(child.ID, targetProvider, sessionID)
	}
	if err != nil {
		fail(err)
		return
	}

	s.persistTurnOutput(child.ID, targetProvider, model, userMsg.Seq, finalText, summaries)
	_ = s.store.SetThreadStatus(child.ID, store.StatusIdle)
	terminalStatus := "done"
	if task.finish("done", truncateText(finalText, summaryLimit), "") {
		s.updateSubagentCard(task, "done", finalText)
		s.publishSubagent(task, "done", finalText)
	} else if task.snapshot().Status == "cancelled" {
		// A cancellation won the race while the provider was finishing.
		terminalStatus = "cancelled"
	}
	clean = terminalStatus == "done"
	s.finishTurn(h, turn, child.ID, provider.StreamEvent{Type: provider.EventDone, ThreadID: child.ID, Status: terminalStatus})
}

// persistSubagentCard appends the parent-thread card message that mirrors a
// delegated task and remembers its id for later status updates.
func (s *Server) persistSubagentCard(task *delegateTask) {
	if task.parentID == "" {
		return
	}
	card := newSubagentCard(task.id, task.childID(), task.title, task.provider, task.model, "running", "", task.timing())
	task.setCardID(s.storeSubagentCard("", task.parentID, card))
	// A terminal transition that ran before the card id existed could not
	// update the card. finish and setCardID both hold task.mu, so either that
	// update saw the id or this check sees the terminal status.
	if snap := task.snapshot(); snap.Status != "running" {
		s.updateSubagentCard(task, snap.Status, firstNonEmpty(snap.Summary, snap.Error, snap.Status))
	}
}

// updateSubagentCard rewrites the persisted card with the terminal status and a
// tail-truncated summary (the newest output matters, not the oldest).
func (s *Server) updateSubagentCard(task *delegateTask, status, summary string) {
	if task == nil {
		return
	}
	cardID := task.cardID()
	if cardID == "" {
		return
	}
	s.storeSubagentCard(cardID, task.parentID, newSubagentCard(task.id, task.childID(), task.title, task.provider, task.model, status, summary, task.timing()))
}

func (s *Server) publishSubagent(task *delegateTask, status, text string) {
	if task.parentID == "" {
		return
	}
	if status == "running" && !task.active() {
		// The task already reached a terminal state (for example a cancellation
		// won) and must not flip back to running in the UI.
		return
	}
	s.publishSubagentCard(task.parentID, task.id, task.childID(), task.title, task.provider, task.model, status, text, task.timing())
}

// CancelTask implements mcp.Delegator. The first terminal transition wins: a
// cancellation that loses the race returns the status that already won.
func (s *Server) CancelTask(ctx context.Context, taskID string) (mcp.DelegateStatus, error) {
	s.mu.Lock()
	task := s.ownedTaskLocked(ctx, taskID)
	s.mu.Unlock()
	if task == nil {
		return mcp.DelegateStatus{}, fmt.Errorf("unknown task: %s", taskID)
	}
	if !task.finish("cancelled", "", "") {
		task.markDelivered()
		return task.snapshot(), nil
	}
	task.markDelivered()

	// cancelTurn records a pending cancellation when the turn is not armed yet,
	// so a cancellation during the reservation window is never dropped.
	task.cancel()
	s.updateSubagentCard(task, "cancelled", "cancelled")
	s.publishSubagent(task, "cancelled", "cancelled")

	childID := task.childID()
	if childID == "" {
		// Still reserving the child thread: runDelegated reports the terminal
		// status as soon as the turn starts.
		return task.snapshot(), nil
	}
	targetProvider := firstNonEmpty(task.provider, store.ProviderOpenCode)
	if p := s.providers[targetProvider]; p != nil {
		if child, err := s.store.GetThread(childID); err == nil {
			sid, _ := s.providerSession(child, targetProvider)
			ctx, cancel := context.WithTimeout(context.Background(), cancelProviderWait)
			_ = p.Cancel(ctx, sid)
			cancel()
		}
	}
	return task.snapshot(), nil
}

// ownedTaskLocked looks up taskID for the calling agent. An MCP caller only
// sees tasks its own thread delegated; anything else reads as unknown so task
// ids of other threads are neither usable nor confirmable. Callers outside an
// MCP request (no caller thread) see every task. s.mu must be held.
func (s *Server) ownedTaskLocked(ctx context.Context, taskID string) *delegateTask {
	task := s.tasks[strings.TrimSpace(taskID)]
	if task == nil {
		return nil
	}
	if caller := mcp.CallerThread(ctx); caller != "" && caller != task.parentID {
		return nil
	}
	return task
}

// TaskResult implements mcp.Delegator.
func (s *Server) TaskResult(ctx context.Context, taskID string) (mcp.DelegateStatus, error) {
	s.mu.Lock()
	task := s.ownedTaskLocked(ctx, taskID)
	s.mu.Unlock()
	if task == nil {
		return mcp.DelegateStatus{}, fmt.Errorf("unknown task: %s", taskID)
	}
	task.markDelivered()
	return waitOutcome(task, false), nil
}

// WaitTask implements mcp.TaskWaiter with the same bounded wait as WaitTasks.
func (s *Server) WaitTask(ctx context.Context, taskID string) (mcp.DelegateStatus, error) {
	results, err := s.WaitTasks(ctx, []string{taskID})
	if err != nil {
		return mcp.DelegateStatus{}, err
	}
	return results[0], nil
}

// WaitTasks implements mcp.TaskWaiter. It returns when every listed task has
// finished or the wait limit passes, whichever is first; still-running tasks
// come back with waitTimedOut and will wake the parent when they finish.
func (s *Server) WaitTasks(ctx context.Context, taskIDs []string) ([]mcp.DelegateStatus, error) {
	tasks := make([]*delegateTask, len(taskIDs))
	s.mu.Lock()
	for i, id := range taskIDs {
		task := s.ownedTaskLocked(ctx, id)
		if task == nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("unknown task: %s", id)
		}
		tasks[i] = task
	}
	s.mu.Unlock()

	for _, task := range tasks {
		task.beginWait()
	}
	timer := time.NewTimer(s.taskWaitTimeout())
	defer timer.Stop()
	timedOut := false
wait:
	for _, task := range tasks {
		select {
		case <-task.done:
		case <-ctx.Done():
			break wait
		case <-timer.C:
			timedOut = true
			break wait
		}
	}
	cancelled := ctx.Err() != nil
	results := make([]mcp.DelegateStatus, len(tasks))
	for i, task := range tasks {
		results[i] = waitOutcome(task, timedOut)
		delivered := !cancelled && results[i].Status != "running"
		task.endWait(delivered)
		if !delivered {
			s.maybeWake(task)
		}
	}
	if cancelled {
		return nil, ctx.Err()
	}
	return results, nil
}
