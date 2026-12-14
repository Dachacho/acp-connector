package httpapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Dachacho/acp-connector/internal/checkpoint"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

type checkpointRecord struct {
	ID            string
	Seq           int
	State         string
	Changes       []checkpoint.Change
	Undo, Pending bool
	Notice        string
	Skipped       int
}

type workspaceUse struct {
	count   int
	overlap bool
}

type checkpointManager struct {
	gate   sync.RWMutex // excludes thread admission and deletion during restore
	mu     sync.Mutex
	active map[string]*workspaceUse
}

func (m *checkpointManager) enter(root string) (*workspaceUse, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		m.active = make(map[string]*workspaceUse)
	}
	use := m.active[root]
	if use == nil {
		use = &workspaceUse{}
		m.active[root] = use
	} else {
		use.overlap = true
	}
	use.count++
	return use, use.overlap
}

func (s *Server) leaveWorkspace(w checkpoint.Workspace) {
	m, root := &s.checkpoints, w.Root
	m.mu.Lock()
	defer m.mu.Unlock()
	use := m.active[root]
	use.count--
	if use.count == 0 {
		delete(m.active, root)
		s.removeOrphanedCheckpoint(w)
	}
}

// Called under checkpoints.mu after the last writer exits or its thread is deleted.
func (s *Server) removeOrphanedCheckpoint(w checkpoint.Workspace) {
	if s.checkpoints.active[w.Root] != nil {
		return
	}
	var record checkpointRecord
	if errors.Is(s.store.Checkpoint(w.Root, &record), sql.ErrNoRows) {
		if err := os.RemoveAll(w.Dir); err != nil {
			s.logger.Printf("remove checkpoint: %v", err)
		}
	}
}

func (s *Server) workspace(cwd string) (checkpoint.Workspace, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
	defer cancel()
	return checkpoint.Open(ctx, cwd, s.store.Path())
}

// Passive sessions have no reliable before-image. Invalidate the enclosing
// turn even when the mirrored child finishes before the parent does.
func (s *Server) watchWorkspace(cwd string) func() {
	w, err := s.workspace(cwd)
	if err != nil {
		return func() {}
	}
	s.checkpoints.enter(w.Root)
	return func() { s.leaveWorkspace(w) }
}

func (s *Server) sendWithCheckpoint(ctx context.Context, p provider.Provider, params provider.SendParams, emit func(provider.StreamEvent), seq int) (string, string, []string, error) {
	w, err := s.workspace(params.CWD)
	if err != nil {
		return p.Send(ctx, params, emit)
	}
	m := &s.checkpoints
	use, concurrent := m.enter(w.Root)
	defer s.leaveWorkspace(w)
	var old checkpointRecord
	err = s.store.Checkpoint(w.Root, &old)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", nil, err
	}
	if old.Pending {
		return "", "", nil, errors.New("finish the interrupted restore before starting another turn")
	}
	record := checkpointRecord{ID: rand.Text(), Seq: seq, Notice: "Checkpoint incomplete. Automatic revert unavailable."}
	if concurrent {
		record.Notice = "Revert unavailable: overlapping agents in this worktree"
	}
	save := func() error { return s.store.PutCheckpoint(w.Root, params.ThreadID, record) }
	if err := save(); err != nil {
		return "", "", nil, err
	}
	if concurrent {
		return p.Send(ctx, params, emit)
	}
	capture := func(used int64) (checkpoint.Snapshot, error) {
		captureCtx, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
		defer cancel()
		return w.Capture(captureCtx, used)
	}
	var before checkpoint.Snapshot
	if err = os.RemoveAll(w.Dir); err == nil {
		before, err = capture(0)
	}
	if err != nil {
		record.Notice = "Revert unavailable: " + err.Error()
		_ = save()
		return p.Send(ctx, params, emit)
	}
	defer func() {
		after, err := capture(before.Bytes)
		if err == nil {
			record.Changes, err = checkpoint.Changes(before, after)
		}
		m.mu.Lock()
		if use.overlap {
			err = errors.New("overlapping agents in this worktree")
		}
		record.ID = rand.Text()
		record.State = before.State
		record.Notice = ""
		record.Skipped = len(before.Skipped) + len(after.Skipped)
		if err != nil {
			record.Changes = nil
			record.Notice = "Revert unavailable: " + err.Error()
		}
		saveErr := save()
		m.mu.Unlock()
		if saveErr != nil {
			s.logger.Printf("checkpoint: %v", saveErr)
		} else if err == nil {
			if compactErr := w.Compact(record.Changes); compactErr != nil {
				s.logger.Printf("compact checkpoint: %v", compactErr)
			}
		}
	}()
	return p.Send(ctx, params, emit)
}

func (s *Server) checkpointInfo(id string) any {
	var c checkpointRecord
	if _, err := s.store.CheckpointForThread(id, &c); err != nil {
		return nil
	}
	if len(c.Changes) == 0 && c.Notice == "" {
		return nil
	}
	limit := min(len(c.Changes), 100)
	paths := make([]string, 0, limit)
	for _, change := range c.Changes[:limit] {
		paths = append(paths, change.Path)
	}
	return map[string]any{"id": c.ID, "seq": c.Seq, "count": len(c.Changes), "paths": paths, "undo": c.Undo, "pending": c.Pending, "notice": c.Notice, "excluded": c.Skipped > 0}
}

func (s *Server) handleCheckpoint(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"checkpoint": s.checkpointInfo(r.PathValue("id"))})
}

func (s *Server) handleRevert(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.ID == "" {
		writeError(w, 400, "checkpoint id required")
		return
	}
	if s.restoreCheckpoint(w, r.PathValue("id"), req.ID, nil, nil) {
		writeJSON(w, 200, map[string]any{"ok": true})
	}
}

func (s *Server) restoreCheckpoint(w http.ResponseWriter, id, version string, target *store.Message, reserved *turnState) bool {
	m := &s.checkpoints
	m.gate.Lock()
	defer m.gate.Unlock()
	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return false
	}
	if target != nil {
		if err := s.store.CheckLatestUser(id, target.ID); err != nil {
			writeError(w, 409, err.Error())
			return false
		}
	}
	var c checkpointRecord
	root, err := s.store.CheckpointForThread(id, &c)
	if err != nil || (version != "" && c.ID != version) || (target != nil && (c.Seq != target.Seq || c.Undo || c.Notice != "")) || len(c.Changes) == 0 {
		writeError(w, 409, "Checkpoint expired. Reload the thread.")
		return false
	}
	ws, err := s.workspace(thread.CWD)
	if err != nil || ws.Root != root {
		writeError(w, 409, "Worktree changed")
		return false
	}
	m.mu.Lock()
	busy := m.active[root] != nil
	m.mu.Unlock()
	s.mu.Lock()
	var ids []string
	for tid, active := range s.turns {
		if active == reserved {
			continue
		}
		ids = append(ids, tid)
	}
	s.mu.Unlock()
	for _, tid := range ids {
		t, e := s.store.GetThread(tid)
		if e != nil {
			busy = true
			break
		}
		cwd, e := filepath.EvalSymlinks(t.CWD)
		if e != nil || cwd == root || strings.HasPrefix(cwd, root+"/") {
			busy = true
			break
		}
	}
	if busy {
		writeError(w, 409, "Wait for active turns in this worktree to finish.")
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = ws.Restore(ctx, c.State, c.Changes, c.Undo, c.Pending, func() error {
		c.Pending = true
		return s.store.PutCheckpoint(root, id, c)
	})
	if err != nil {
		writeError(w, 409, err.Error())
		return false
	}
	action := "Reverted"
	if c.Undo {
		action = "Restored"
	}
	c.Undo = !c.Undo
	c.Pending = false
	c.ID = rand.Text()
	if err := s.store.PutCheckpoint(root, id, c); err != nil {
		writeError(w, 500, err.Error())
		return false
	}
	if target != nil {
		return true
	}
	_, err = s.store.AppendMessage(store.AppendMessageParams{ThreadID: id, Role: store.RoleSystem, Content: fmt.Sprintf("%s working files for prompt #%d (%d files). Check the workspace before continuing.", action, c.Seq, len(c.Changes))})
	if err != nil {
		s.logger.Printf("checkpoint note: %v", err)
	}
	return true
}
