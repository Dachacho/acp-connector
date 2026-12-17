package httpapi

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Dachacho/ramen/internal/provider"
	"github.com/Dachacho/ramen/internal/store"
)

// --- threads ------------------------------------------------------------

type createThreadRequest struct {
	Title             string `json:"title"`
	CWD               string `json:"cwd"`
	Provider          string `json:"provider"`
	ActiveProvider    string `json:"activeProvider"`
	Model             string `json:"model"`
	ActiveModel       string `json:"activeModel"`
	CreateWorktree    bool   `json:"createWorktree"`
	Branch            string `json:"branch"`
	ParentThreadID    string `json:"parentThreadId"`
	ParentThreadIDSnk string `json:"parent_thread_id"`
}

// threadSummary is a thread row plus the live prompt (if any) blocking it, so
// the sidebar can show "needs input" even after a reload.
type threadSummary struct {
	store.Thread
	PendingQuestion *provider.PendingQuestion `json:"pendingQuestion,omitempty"`
}

// listThreads returns top-level threads and lazily records the source repo of
// worktree threads created before worktree_repo existed. Backfill is
// best-effort: a failure leaves the column empty and the UI groups by cwd.
func (s *Server) listThreads() ([]store.Thread, error) {
	threads, err := s.store.ListThreads()
	if err != nil {
		return nil, err
	}
	for i := range threads {
		s.backfillWorktreeRepo(&threads[i])
	}
	return threads, nil
}

// backfillWorktreeRepo resolves and stores a worktree's source repository once.
// SetThreadWorktreeRepo leaves updated_at untouched, so the sidebar order holds.
func (s *Server) backfillWorktreeRepo(thread *store.Thread) {
	if thread.WorktreeBranch == nil || thread.WorktreeRepo != nil {
		return
	}
	s.mu.Lock()
	_, missed := s.worktreeRepoMisses[thread.CWD]
	s.mu.Unlock()
	if missed {
		return
	}
	repo, err := worktreeSourceRepo(thread.CWD)
	if err != nil || repo == "" {
		s.mu.Lock()
		if s.worktreeRepoMisses == nil {
			s.worktreeRepoMisses = make(map[string]struct{})
		}
		s.worktreeRepoMisses[thread.CWD] = struct{}{}
		s.mu.Unlock()
		return
	}
	if err := s.store.SetThreadWorktreeRepo(thread.ID, repo); err != nil {
		return
	}
	thread.WorktreeRepo = &repo
}

func (s *Server) handleListThreads(w http.ResponseWriter, _ *http.Request) {
	threads, err := s.listThreads()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pending := s.pendingQuestions()
	rows := make([]threadSummary, len(threads))
	for i, thread := range threads {
		rows[i] = threadSummary{Thread: thread, PendingQuestion: pending[thread.ID]}
	}
	writeJSON(w, http.StatusOK, map[string]any{"threads": rows})
}

func (s *Server) handleCreateThread(w http.ResponseWriter, r *http.Request) {
	var req createThreadRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	cwd := strings.TrimSpace(req.CWD)
	if cwd == "" {
		writeError(w, http.StatusBadRequest, "cwd is required")
		return
	}
	if !filepath.IsAbs(cwd) {
		writeError(w, http.StatusBadRequest, "cwd must be an absolute path: "+cwd)
		return
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		writeError(w, http.StatusBadRequest, "cwd is invalid: "+cwd)
		return
	}
	cwd = filepath.Clean(abs)
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		writeError(w, http.StatusBadRequest, "cwd is not a directory: "+cwd)
		return
	}
	if err := unsafeThreadCWD(cwd); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	providerName := firstNonEmpty(req.Provider, req.ActiveProvider, store.ProviderOpenCode)
	if !s.knownProvider(providerName) {
		writeError(w, http.StatusBadRequest, "unknown provider: "+providerName)
		return
	}
	model := firstNonEmpty(req.Model, req.ActiveModel, defaultModel(providerName))
	parent := firstNonEmpty(req.ParentThreadID, req.ParentThreadIDSnk)

	// Validate the parent before touching git: a bad request must never leave a
	// fresh worktree behind on disk.
	if parent != "" {
		if _, err := s.store.GetThread(parent); err != nil {
			writeError(w, http.StatusBadRequest, "parent thread not found: "+parent)
			return
		}
	}

	worktreeBranch := ""
	worktreeRepo := ""
	worktreeBase := ""
	if req.CreateWorktree {
		if _, err := exec.LookPath("git"); err != nil {
			writeError(w, http.StatusBadRequest, "worktrees need git, and git isn't installed here. install git, or start the thread without a worktree.")
			return
		}
		branch := strings.TrimSpace(req.Branch)
		if branch == "" {
			branch = "ramen/" + shortID()
		}
		dest := s.worktreeDestination(cwd, branch)
		ctx, cancel := context.WithTimeout(r.Context(), defaultGitTimeout)
		worktreeBase, _ = gitHeadCommit(ctx, cwd)
		err := gitWorktreeAdd(ctx, cwd, branch, dest)
		cancel()
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		worktreeRepo = cwd
		if repo, err := worktreeSourceRepo(cwd); err == nil && repo != "" {
			worktreeRepo = repo
		}
		cwd = dest
		worktreeBranch = branch
	}

	thread, err := s.store.CreateThread(store.CreateThreadParams{
		Title:          firstNonEmpty(req.Title, placeholderTitle),
		CWD:            cwd,
		WorktreeBranch: worktreeBranch,
		WorktreeRepo:   worktreeRepo,
		WorktreeBase:   worktreeBase,
		ParentThreadID: parent,
		ActiveProvider: providerName,
		ActiveModel:    model,
	})
	if err != nil {
		if worktreeBranch != "" {
			if cleanupErr := removeWorktreeFrom(worktreeRepo, cwd, worktreeBranch); cleanupErr != nil {
				s.logger.Printf("kept worktree %s: %v", cwd, cleanupErr)
			}
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"thread": thread})
}

func (s *Server) worktreeDestination(cwd, branch string) string {
	repo := filepath.Base(filepath.Clean(cwd))
	name := sanitizeBranch(repo) + "-" + sanitizeBranch(branch)
	return filepath.Join(s.worktrees, name+"-"+shortID())
}

func (s *Server) handleGetThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	before := 0
	if r.URL.Query().Has("before") {
		before, err = strconv.Atoi(r.URL.Query().Get("before"))
		if err != nil || before < 1 {
			writeError(w, http.StatusBadRequest, "before must be a positive sequence number")
			return
		}
	}
	var active *ActiveTurnSnapshot
	if before == 0 {
		// Read the in-flight snapshot BEFORE the transcript. A turn that completes
		// between the two reads may then appear both in the snapshot and as its
		// persisted answer, but it can never be missing from both.
		active = s.activeTurn(id)
	}
	messages, more, err := s.store.MessagePage(id, before)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.decorateMessages(messages)
	if before > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"messages": messages, "hasMore": more})
		return
	}
	thread.GitBranch = gitCurrentBranch(r.Context(), thread.CWD)
	if thread.GitBranch == "" && thread.WorktreeBranch != nil {
		thread.GitBranch = *thread.WorktreeBranch
	}
	children, err := s.store.ListChildThreads(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	response := map[string]any{
		"thread":   thread,
		"messages": messages,
		"hasMore":  more,
		"children": children,
	}
	if worktreeMissing(thread) {
		response["worktreeMissing"] = true
	}
	// A running turn's in-flight text/tools/thoughts are not persisted yet, so
	// clients that switch back to (or reload on) this thread hydrate from here.
	if active != nil {
		response["activeTurn"] = active
	} else if c := s.checkpointInfo(id); c != nil {
		response["checkpoint"] = c
	}
	if question := s.pendingQuestion(id); question != nil {
		response["pendingQuestion"] = question
	}
	if queue, err := s.queueState(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	} else if len(queue.Items) > 0 {
		response["queue"] = queue.Items
		response["queuePaused"] = queue.Paused
	}
	if usage := s.threadUsageFor(id); usage != nil {
		response["usage"] = usage
	}
	writeJSON(w, http.StatusOK, response)
}

type patchThreadRequest struct {
	Title               *string `json:"title"`
	ActiveProvider      *string `json:"active_provider"`
	ActiveProviderCamel *string `json:"activeProvider"`
	ActiveModel         *string `json:"active_model"`
	ActiveModelCamel    *string `json:"activeModel"`
	WorktreeBranch      *string `json:"worktree_branch"`
	WorktreeBranchCamel *string `json:"worktreeBranch"`
	Status              *string `json:"status"`
	Resolved            *bool   `json:"resolved"`
}

func (s *Server) handlePatchThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req patchThreadRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}

	params := store.UpdateThreadParams{
		WorktreeBranch: firstStringPtr(req.WorktreeBranch, req.WorktreeBranchCamel),
		Resolved:       req.Resolved,
	}

	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			writeError(w, http.StatusBadRequest, "title must not be blank")
			return
		}
		params.Title = &title
	}

	if provider := firstStringPtr(req.ActiveProvider, req.ActiveProviderCamel); provider != nil {
		name := strings.TrimSpace(*provider)
		if !s.knownProvider(name) {
			writeError(w, http.StatusBadRequest, "unknown provider: "+name)
			return
		}
		if name != thread.ActiveProvider && s.turnActive(id) {
			writeError(w, http.StatusConflict, "cannot switch provider while a turn is running")
			return
		}
		params.ActiveProvider = &name
	}

	if model := firstStringPtr(req.ActiveModel, req.ActiveModelCamel); model != nil {
		activeModel := strings.TrimSpace(*model)
		if activeModel == "" {
			writeError(w, http.StatusBadRequest, "activeModel must not be blank")
			return
		}
		params.ActiveModel = &activeModel
	}

	if req.Status != nil {
		status := strings.TrimSpace(*req.Status)
		switch status {
		case store.StatusIdle, store.StatusError:
			params.Status = &status
		default:
			writeError(w, http.StatusBadRequest, "status must be idle or error")
			return
		}
	}

	resolving := !thread.Resolved && req.Resolved != nil && *req.Resolved
	reopening := thread.Resolved && req.Resolved != nil && !*req.Resolved
	if reopening && thread.WorktreeBranch != nil {
		newBase, err := s.recreateThreadWorktree(r.Context(), thread)
		if err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if newBase != "" {
			params.WorktreeBase = &newBase
		}
	}

	thread, err = s.store.UpdateThread(id, params)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	response := map[string]any{"thread": thread}
	if resolving && thread.WorktreeBranch != nil {
		worktreeRemoved := false
		worktreeKept := false
		if s.turnActive(id) || s.hasActiveDelegations(id) {
			worktreeKept = true
		} else if err := s.removeThreadWorktree(*thread); err != nil {
			// Dirty worktrees are preserved: resolving archives the thread
			// without discarding local changes.
			s.logger.Printf("kept worktree %s: %v", thread.CWD, err)
			worktreeKept = true
		} else {
			worktreeRemoved = true
		}
		response["worktreeRemoved"] = worktreeRemoved
		response["worktreeKept"] = worktreeKept
	}
	writeJSON(w, http.StatusOK, response)
}

// errThreadDeleted rejects work addressed to a thread whose DELETE has already
// committed. Callers surface it to the tool that raced the deletion.
var errThreadDeleted = errors.New("thread was deleted")

func (s *Server) handleDeleteThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	s.queueMu.Lock()
	s.checkpoints.gate.RLock()
	gateLocked := true
	defer func() {
		if gateLocked {
			s.checkpoints.gate.RUnlock()
		}
	}()
	// One transaction removes the thread and every delegated descendant.
	threads, err := s.store.DeleteThreadTree(id)
	if err != nil {
		s.queueMu.Unlock()
		writeStoreError(w, err, "thread not found")
		return
	}

	deleted := make(map[string]struct{}, len(threads))
	ids := make([]string, 0, len(threads))
	for _, thread := range threads {
		deleted[thread.ID] = struct{}{}
		ids = append(ids, thread.ID)
	}

	// Collect runtime state under the map lock, then tear it down outside so a
	// provider goroutine can never deadlock against a gated cancellation.
	s.mu.Lock()
	turns := make(map[string]*turnState, len(ids))
	hubs := make([]*hub, 0, len(ids))
	taskCancels := make([]context.CancelFunc, 0, len(s.tasks))
	orphanChildren := make([]string, 0, len(s.tasks))
	for _, threadID := range ids {
		s.deleted[threadID] = struct{}{}
		if turn := s.turns[threadID]; turn != nil {
			turns[threadID] = turn
		}
		if h := s.hubs[threadID]; h != nil {
			delete(s.hubs, threadID)
			hubs = append(hubs, h)
		}
		delete(s.threadUsage, threadID)
		delete(s.queues, threadID)
	}
	for taskID, task := range s.tasks {
		_, parentGone := deleted[task.parentID]
		childID := task.childID()
		_, childGone := deleted[childID]
		if !parentGone && !childGone {
			continue
		}
		if childID != "" && !childGone {
			// The child row appeared after DeleteThreadTree ran, so its cascade
			// missed it; delete it below to leave no orphan behind.
			orphanChildren = append(orphanChildren, childID)
			deleted[childID] = struct{}{}
			s.deleted[childID] = struct{}{}
		}
		if task.cancel != nil {
			taskCancels = append(taskCancels, task.cancel)
		}
		delete(s.tasks, taskID)
	}
	for subID, mirror := range s.nativeMirrors {
		_, threadGone := deleted[mirror.threadID]
		_, parentGone := deleted[mirror.parentID]
		if threadGone || parentGone {
			delete(s.nativeMirrors, subID)
		}
	}
	s.mu.Unlock()
	s.queueMu.Unlock()

	for threadID, turn := range turns {
		s.endTurn(threadID, turn)
	}
	// Unblock any ask_question tool waiting on a deleted thread. Its defer now
	// publishes into the throwaway hub returned by hubFor, not a live one.
	for _, threadID := range ids {
		s.cancelPendingQuestion(threadID)
	}
	for _, cancel := range taskCancels {
		cancel()
	}
	for _, childID := range orphanChildren {
		_, _ = s.store.DeleteThreadTree(childID)
	}
	for _, h := range hubs {
		h.close()
	}
	// The database rows are gone and runtime state is torn down; release the
	// checkpoint gate before any git subprocess I/O (workspace/worktree removal)
	// so a long git call cannot block concurrent restores or admissions.
	gateLocked = false
	s.checkpoints.gate.RUnlock()
	var kept []string
	for _, thread := range threads {
		s.removeThreadAttachments(thread.ID)
		if workspace, err := s.workspace(thread.CWD); err == nil {
			s.checkpoints.mu.Lock()
			s.removeOrphanedCheckpoint(workspace)
			s.checkpoints.mu.Unlock()
		}
		if err := s.removeThreadWorktree(thread); err != nil {
			s.logger.Printf("kept worktree %s: %v", thread.CWD, err)
			kept = append(kept, thread.CWD)
		}
	}
	if len(kept) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"keptWorktrees": kept})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func worktreeMissing(thread *store.Thread) bool {
	if thread.WorktreeBranch == nil || thread.Resolved {
		return false
	}
	info, err := os.Stat(thread.CWD)
	return errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir())
}

// recreateThreadWorktree restores the worktree of a resolved thread whose clean
// worktree was removed on resolve. It is a no-op when the worktree is still on
// disk or the thread is not a managed worktree thread. A fresh branch (for
// example a merged auto-named ramen/* branch whose tip was deleted) is recreated
// from HEAD and its new base commit is returned for the caller to store.
func (s *Server) recreateThreadWorktree(ctx context.Context, thread *store.Thread) (string, error) {
	if thread.WorktreeBranch == nil || thread.WorktreeRepo == nil {
		return "", nil
	}
	cwd := filepath.Clean(thread.CWD)
	root := filepath.Clean(s.worktrees)
	if cwd == root || !pathWithin(root, cwd) {
		return "", nil
	}
	if _, err := os.Stat(cwd); !errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	repo := *thread.WorktreeRepo
	branch := *thread.WorktreeBranch
	ref := "refs/heads/" + branch
	branchExisted := true
	if _, err := runGit(ctx, repo, "show-ref", "--verify", "--quiet", ref); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return "", err
		}
		branchExisted = false
	}
	if err := gitWorktreeAdd(ctx, repo, branch, cwd); err != nil {
		return "", err
	}
	if branchExisted {
		return "", nil
	}
	newBase, _ := gitHeadCommit(ctx, cwd)
	return newBase, nil
}

// removeThreadWorktree deletes a worktree created by POST /api/threads, but only
// for paths under the server's own worktree root. User directories are never
// touched.
func (s *Server) removeThreadWorktree(thread store.Thread) error {
	if thread.WorktreeBranch == nil {
		return nil
	}
	cwd := filepath.Clean(thread.CWD)
	root := filepath.Clean(s.worktrees)
	if cwd == root || !pathWithin(root, cwd) {
		return nil
	}
	repo := ""
	if thread.WorktreeRepo != nil {
		repo = *thread.WorktreeRepo
	}
	return removeWorktreeFrom(repo, cwd, *thread.WorktreeBranch)
}
