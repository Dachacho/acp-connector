package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return s
}

func mustCreateThread(t *testing.T, s *Store, p CreateThreadParams) *Thread {
	t.Helper()
	th, err := s.CreateThread(p)
	if err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	return th
}

func mustAppendMessage(t *testing.T, s *Store, p AppendMessageParams) *Message {
	t.Helper()
	msg, err := s.AppendMessage(p)
	if err != nil {
		t.Fatalf("AppendMessage() error = %v", err)
	}
	return msg
}

func seedTranscript(t *testing.T, s *Store, threadID string) {
	t.Helper()
	for _, p := range []AppendMessageParams{
		{ThreadID: threadID, Role: RoleUser, Provider: ProviderOpenCode, Model: DefaultOpenCodeModel, Content: "first question"},
		{ThreadID: threadID, Role: RoleAssistant, Provider: ProviderOpenCode, Model: DefaultOpenCodeModel, Content: "first answer"},
		{ThreadID: threadID, Role: RoleUser, Provider: ProviderOpenCode, Model: DefaultOpenCodeModel, Content: "second question"},
	} {
		mustAppendMessage(t, s, p)
	}
}

func TestOpen(t *testing.T) {
	t.Run("configures pragmas and schema", func(t *testing.T) {
		s := newTestStore(t)

		var journalMode string
		if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil {
			t.Fatalf("PRAGMA journal_mode error = %v", err)
		}
		if journalMode != "wal" {
			t.Errorf("journal_mode = %q, want %q", journalMode, "wal")
		}

		var foreignKeys int
		if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
			t.Fatalf("PRAGMA foreign_keys error = %v", err)
		}
		if foreignKeys != 1 {
			t.Errorf("foreign_keys = %d, want 1", foreignKeys)
		}

		var busyTimeout int
		if err := s.db.QueryRow(`PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
			t.Fatalf("PRAGMA busy_timeout error = %v", err)
		}
		if busyTimeout != 5000 {
			t.Errorf("busy_timeout = %d, want 5000", busyTimeout)
		}

		var version int
		if err := s.db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
			t.Fatalf("schema_migrations error = %v", err)
		}
		if want := len(migrations); version != want {
			t.Errorf("schema version = %d, want %d", version, want)
		}

		for _, table := range []string{"threads", "messages", "schema_migrations"} {
			var name string
			err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name)
			if err != nil {
				t.Errorf("table %q missing: %v", table, err)
			}
		}
	})

	t.Run("reopen is idempotent", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state.db")

		first, err := Open(path)
		if err != nil {
			t.Fatalf("first Open() error = %v", err)
		}
		th := mustCreateThread(t, first, CreateThreadParams{CWD: "/work", Title: "persisted"})
		if err := first.Close(); err != nil {
			t.Fatalf("first Close() error = %v", err)
		}

		second, err := Open(path)
		if err != nil {
			t.Fatalf("second Open() error = %v", err)
		}
		t.Cleanup(func() { _ = second.Close() })

		got, err := second.GetThread(th.ID)
		if err != nil {
			t.Fatalf("GetThread() after reopen error = %v", err)
		}
		if got.Title != "persisted" {
			t.Errorf("Title = %q, want %q", got.Title, "persisted")
		}

		var count int
		if err := second.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
			t.Fatalf("count migrations error = %v", err)
		}
		if count != len(migrations) {
			t.Errorf("migration rows = %d, want %d", count, len(migrations))
		}
	})

	t.Run("rejects bad paths", func(t *testing.T) {
		tests := []struct {
			name string
			path string
		}{
			{name: "empty", path: ""},
			{name: "missing directory", path: filepath.Join(t.TempDir(), "missing", "state.db")},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				s, err := Open(tt.path)
				if err == nil {
					_ = s.Close()
					t.Fatalf("Open(%q) error = nil, want error", tt.path)
				}
			})
		}
	})
}

func TestOpenConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")

	const openers = 8
	start := make(chan struct{})
	results := make(chan error, openers)
	for i := 0; i < openers; i++ {
		go func() {
			<-start
			s, err := Open(path)
			if err != nil {
				results <- err
				return
			}
			results <- s.Close()
		}()
	}
	close(start)

	for i := 0; i < openers; i++ {
		if err := <-results; err != nil {
			t.Errorf("concurrent Open() error = %v", err)
		}
	}
}

func TestCreateThreadDefaults(t *testing.T) {
	tests := []struct {
		name         string
		params       CreateThreadParams
		wantErr      bool
		wantTitle    string
		wantProvider string
		wantModel    string
		wantStatus   string
	}{
		{
			name:         "minimal",
			params:       CreateThreadParams{CWD: "/work"},
			wantTitle:    "New Thread",
			wantProvider: ProviderOpenCode,
			wantModel:    DefaultOpenCodeModel,
			wantStatus:   StatusIdle,
		},
		{
			name:         "acp provider default model",
			params:       CreateThreadParams{CWD: "/work", ActiveProvider: ProviderACP},
			wantTitle:    "New Thread",
			wantProvider: ProviderACP,
			wantModel:    DefaultACPModel,
			wantStatus:   StatusIdle,
		},
		{
			name:         "blank title falls back",
			params:       CreateThreadParams{CWD: "  /work  ", Title: "   "},
			wantTitle:    "New Thread",
			wantProvider: ProviderOpenCode,
			wantModel:    DefaultOpenCodeModel,
			wantStatus:   StatusIdle,
		},
		{name: "missing cwd", params: CreateThreadParams{}, wantErr: true},
		{name: "invalid provider with whitespace", params: CreateThreadParams{CWD: "/work", ActiveProvider: "bad provider"}, wantErr: true},
		{name: "unknown status", params: CreateThreadParams{CWD: "/work", Status: "sleeping"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			th, err := s.CreateThread(tt.params)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("CreateThread() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateThread() error = %v", err)
			}
			if th.Title != tt.wantTitle {
				t.Errorf("Title = %q, want %q", th.Title, tt.wantTitle)
			}
			if th.ActiveProvider != tt.wantProvider {
				t.Errorf("ActiveProvider = %q, want %q", th.ActiveProvider, tt.wantProvider)
			}
			if th.ActiveModel != tt.wantModel {
				t.Errorf("ActiveModel = %q, want %q", th.ActiveModel, tt.wantModel)
			}
			if th.Status != tt.wantStatus {
				t.Errorf("Status = %q, want %q", th.Status, tt.wantStatus)
			}
			if th.CWD != "/work" {
				t.Errorf("CWD = %q, want %q", th.CWD, "/work")
			}
			if th.CreatedAt == 0 || th.UpdatedAt == 0 {
				t.Errorf("timestamps not set: created=%d updated=%d", th.CreatedAt, th.UpdatedAt)
			}
			if th.OpenCodeSyncedSeq != 0 || th.ACPSyncedSeq != 0 {
				t.Errorf("synced seqs = %d/%d, want 0/0", th.OpenCodeSyncedSeq, th.ACPSyncedSeq)
			}
			if th.ParentThreadID != nil || th.WorktreeBranch != nil {
				t.Errorf("nullable fields = %v/%v, want nil/nil", th.ParentThreadID, th.WorktreeBranch)
			}
		})
	}
}

func TestGetAndUpdateThread(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{
		Title:          "Demo",
		CWD:            "/work",
		WorktreeBranch: "feature/demo",
		WorktreeRepo:   "/src/repo",
		ActiveProvider: ProviderOpenCode,
		ActiveModel:    DefaultOpenCodeModel,
	})

	got, err := s.GetThread(th.ID)
	if err != nil {
		t.Fatalf("GetThread() error = %v", err)
	}
	if got.ID != th.ID || got.Title != "Demo" {
		t.Errorf("GetThread() = %+v, want id %q title %q", got, th.ID, "Demo")
	}
	if got.WorktreeBranch == nil || *got.WorktreeBranch != "feature/demo" {
		t.Errorf("WorktreeBranch = %v, want %q", got.WorktreeBranch, "feature/demo")
	}
	if got.WorktreeRepo == nil || *got.WorktreeRepo != "/src/repo" {
		t.Errorf("WorktreeRepo = %v, want %q", got.WorktreeRepo, "/src/repo")
	}

	if _, err := s.GetThread("thr_missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetThread(missing) error = %v, want sql.ErrNoRows", err)
	}

	title := "Renamed"
	provider := ProviderACP
	model := DefaultACPModel
	status := StatusRunning
	updated, err := s.UpdateThread(th.ID, UpdateThreadParams{
		Title:          &title,
		ActiveProvider: &provider,
		ActiveModel:    &model,
		Status:         &status,
	})
	if err != nil {
		t.Fatalf("UpdateThread() error = %v", err)
	}
	if updated.Title != "Renamed" || updated.ActiveProvider != ProviderACP ||
		updated.ActiveModel != DefaultACPModel || updated.Status != StatusRunning {
		t.Errorf("UpdateThread() = %+v, want renamed/acp/acp-model/running", updated)
	}

	clear := ""
	cleared, err := s.UpdateThread(th.ID, UpdateThreadParams{WorktreeBranch: &clear})
	if err != nil {
		t.Fatalf("UpdateThread(clear branch) error = %v", err)
	}
	if cleared.WorktreeBranch != nil {
		t.Errorf("WorktreeBranch = %v, want nil", cleared.WorktreeBranch)
	}

	if err := s.SetThreadWorktreeRepo(th.ID, "/src/main"); err != nil {
		t.Fatalf("SetThreadWorktreeRepo() error = %v", err)
	}
	backfilled, err := s.GetThread(th.ID)
	if err != nil {
		t.Fatalf("GetThread(after backfill) error = %v", err)
	}
	if backfilled.WorktreeRepo == nil || *backfilled.WorktreeRepo != "/src/main" {
		t.Errorf("WorktreeRepo = %v, want %q", backfilled.WorktreeRepo, "/src/main")
	}
	if backfilled.UpdatedAt != cleared.UpdatedAt {
		t.Errorf("backfill changed UpdatedAt = %d, want %d", backfilled.UpdatedAt, cleared.UpdatedAt)
	}
	if err := s.SetThreadWorktreeRepo(th.ID, "  "); err == nil {
		t.Error("SetThreadWorktreeRepo(empty) = nil, want error")
	}
	if err := s.SetThreadWorktreeRepo("thr_missing", "/src/main"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("SetThreadWorktreeRepo(missing) error = %v, want sql.ErrNoRows", err)
	}

	noop, err := s.UpdateThread(th.ID, UpdateThreadParams{})
	if err != nil {
		t.Fatalf("UpdateThread(noop) error = %v", err)
	}
	if noop.Title != "Renamed" {
		t.Errorf("UpdateThread(noop).Title = %q, want %q", noop.Title, "Renamed")
	}

	if _, err := s.UpdateThread("thr_missing", UpdateThreadParams{Title: &title}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("UpdateThread(missing) error = %v, want sql.ErrNoRows", err)
	}

	badProvider := "bad provider"
	if _, err := s.UpdateThread(th.ID, UpdateThreadParams{ActiveProvider: &badProvider}); err == nil {
		t.Errorf("UpdateThread(unknown provider) error = nil, want error")
	}
	badStatus := "sleeping"
	if _, err := s.UpdateThread(th.ID, UpdateThreadParams{Status: &badStatus}); err == nil {
		t.Errorf("UpdateThread(unknown status) error = nil, want error")
	}
}

func TestListThreadsAndChildren(t *testing.T) {
	s := newTestStore(t)

	parentA := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "parent-a"})
	parentB := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "parent-b"})
	childA1 := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "child-a1", ParentThreadID: parentA.ID})
	mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "child-a2", ParentThreadID: parentA.ID})
	mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "child-b1", ParentThreadID: parentB.ID})

	threads, err := s.ListThreads()
	if err != nil {
		t.Fatalf("ListThreads() error = %v", err)
	}
	if len(threads) != 2 {
		t.Fatalf("ListThreads() len = %d, want 2", len(threads))
	}
	counts := map[string]int{}
	for _, th := range threads {
		if th.ParentThreadID != nil {
			t.Errorf("ListThreads() returned child thread %q", th.ID)
		}
		counts[th.ID] = th.ChildCount
	}
	if counts[parentA.ID] != 2 {
		t.Errorf("parentA ChildCount = %d, want 2", counts[parentA.ID])
	}
	if counts[parentB.ID] != 1 {
		t.Errorf("parentB ChildCount = %d, want 1", counts[parentB.ID])
	}

	children, err := s.ListChildThreads(parentA.ID)
	if err != nil {
		t.Fatalf("ListChildThreads() error = %v", err)
	}
	if len(children) != 2 {
		t.Fatalf("ListChildThreads() len = %d, want 2", len(children))
	}
	for _, child := range children {
		if child.ParentThreadID == nil || *child.ParentThreadID != parentA.ID {
			t.Errorf("child %q ParentThreadID = %v, want %q", child.ID, child.ParentThreadID, parentA.ID)
		}
		if child.ID == childA1.ID && child.Title != "child-a1" {
			t.Errorf("child title = %q, want %q", child.Title, "child-a1")
		}
	}
}

func TestThreadWorktreeBase(t *testing.T) {
	s := newTestStore(t)

	withBase := mustCreateThread(t, s, CreateThreadParams{
		Title:        "with-base",
		CWD:          "/work",
		WorktreeBase: "/src/repo/.worktrees/feature",
	})
	if withBase.WorktreeBase == nil || *withBase.WorktreeBase != "/src/repo/.worktrees/feature" {
		t.Fatalf("CreateThread() WorktreeBase = %v, want %q", withBase.WorktreeBase, "/src/repo/.worktrees/feature")
	}

	got, err := s.GetThread(withBase.ID)
	if err != nil {
		t.Fatalf("GetThread() error = %v", err)
	}
	if got.WorktreeBase == nil || *got.WorktreeBase != "/src/repo/.worktrees/feature" {
		t.Errorf("GetThread() WorktreeBase = %v, want %q", got.WorktreeBase, "/src/repo/.worktrees/feature")
	}

	withoutBase := mustCreateThread(t, s, CreateThreadParams{
		Title: "without-base",
		CWD:   "/work",
	})
	if withoutBase.WorktreeBase != nil {
		t.Errorf("CreateThread() WorktreeBase = %v, want nil when omitted", withoutBase.WorktreeBase)
	}
	gotWithout, err := s.GetThread(withoutBase.ID)
	if err != nil {
		t.Fatalf("GetThread(without base) error = %v", err)
	}
	if gotWithout.WorktreeBase != nil {
		t.Errorf("GetThread() WorktreeBase = %v, want nil when omitted", gotWithout.WorktreeBase)
	}

	// Child threads also round-trip worktree_base through ListChildThreads.
	child := mustCreateThread(t, s, CreateThreadParams{
		Title:          "child",
		CWD:            "/work",
		ParentThreadID: withBase.ID,
		WorktreeBase:   "/src/repo/.worktrees/child",
	})
	children, err := s.ListChildThreads(withBase.ID)
	if err != nil {
		t.Fatalf("ListChildThreads() error = %v", err)
	}
	if len(children) != 1 || children[0].ID != child.ID {
		t.Fatalf("ListChildThreads() = %+v, want child %q", children, child.ID)
	}
	if children[0].WorktreeBase == nil || *children[0].WorktreeBase != "/src/repo/.worktrees/child" {
		t.Errorf("ListChildThreads() WorktreeBase = %v, want %q", children[0].WorktreeBase, "/src/repo/.worktrees/child")
	}

	threads, err := s.ListThreads()
	if err != nil {
		t.Fatalf("ListThreads() error = %v", err)
	}
	found := map[string]*Thread{}
	for i := range threads {
		th := &threads[i]
		found[th.ID] = th
	}
	if len(found) != 2 {
		t.Fatalf("ListThreads() len = %d, want 2", len(found))
	}
	if th := found[withBase.ID]; th == nil || th.WorktreeBase == nil || *th.WorktreeBase != "/src/repo/.worktrees/feature" {
		t.Errorf("ListThreads() WorktreeBase for %q = %+v, want %q", withBase.ID, th, "/src/repo/.worktrees/feature")
	}
	if th := found[withoutBase.ID]; th == nil || th.WorktreeBase != nil {
		t.Errorf("ListThreads() WorktreeBase for %q = %+v, want nil", withoutBase.ID, th)
	}
}

func TestAppendMessage(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})

	first := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID: th.ID, Role: RoleUser, Provider: ProviderOpenCode, Model: DefaultOpenCodeModel, Content: "hello",
	})
	second := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID: th.ID, Role: RoleAssistant, Provider: ProviderOpenCode, Model: DefaultOpenCodeModel, Content: "hi",
	})
	third := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID: th.ID, Role: RoleToolSummary, Content: "read file foo.go",
	})

	if first.Seq != 1 || second.Seq != 2 || third.Seq != 3 {
		t.Errorf("seqs = %d,%d,%d, want 1,2,3", first.Seq, second.Seq, third.Seq)
	}
	if first.ID == second.ID || second.ID == third.ID {
		t.Errorf("message ids not unique: %q %q %q", first.ID, second.ID, third.ID)
	}
	if first.Provider != ProviderOpenCode || first.Model != DefaultOpenCodeModel {
		t.Errorf("first message provider/model = %q/%q", first.Provider, first.Model)
	}
	if third.Provider != "" || third.Model != "" {
		t.Errorf("tool summary provider/model = %q/%q, want empty", third.Provider, third.Model)
	}

	msgs, err := s.ListMessages(th.ID)
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("ListMessages() len = %d, want 3", len(msgs))
	}
	if msgs[0].Content != "hello" || msgs[2].Content != "read file foo.go" {
		t.Errorf("ListMessages() order = %q..%q", msgs[0].Content, msgs[2].Content)
	}

	invalid := []struct {
		name string
		p    AppendMessageParams
	}{
		{name: "empty thread", p: AppendMessageParams{Role: RoleUser, Content: "x"}},
		{name: "unknown role", p: AppendMessageParams{ThreadID: th.ID, Role: "wizard", Content: "x"}},
		{name: "missing thread", p: AppendMessageParams{ThreadID: "thr_missing", Role: RoleUser, Content: "x"}},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := s.AppendMessage(tt.p); err == nil {
				t.Fatalf("AppendMessage() error = nil, want error")
			}
		})
	}
}

func TestAppendMessageConcurrentSeq(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})

	const writers = 16
	seqs := make(chan int, writers)
	errs := make(chan error, writers)

	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			msg, err := s.AppendMessage(AppendMessageParams{
				ThreadID: th.ID, Role: RoleUser, Content: "concurrent",
			})
			if err != nil {
				errs <- err
				return
			}
			seqs <- msg.Seq
		}()
	}
	wg.Wait()
	close(seqs)
	close(errs)

	for err := range errs {
		t.Fatalf("AppendMessage() error = %v", err)
	}

	seen := make(map[int]bool, writers)
	for seq := range seqs {
		if seq < 1 || seq > writers {
			t.Errorf("seq = %d, want 1..%d", seq, writers)
		}
		if seen[seq] {
			t.Errorf("duplicate seq %d", seq)
		}
		seen[seq] = true
	}
	if len(seen) != writers {
		t.Errorf("unique seqs = %d, want %d", len(seen), writers)
	}
}

func TestDeleteThreadCascadesMessages(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	child := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", ParentThreadID: th.ID})
	mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "parent msg"})
	mustAppendMessage(t, s, AppendMessageParams{ThreadID: child.ID, Role: RoleUser, Content: "child msg"})

	if _, err := s.DeleteThreadTree(th.ID); err != nil {
		t.Fatalf("DeleteThreadTree() error = %v", err)
	}
	if _, err := s.GetThread(th.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetThread(deleted) error = %v, want sql.ErrNoRows", err)
	}
	msgs, err := s.ListMessages(th.ID)
	if err != nil {
		t.Fatalf("ListMessages(deleted) error = %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("messages after delete = %d, want 0", len(msgs))
	}

	// The descendant child and its messages are removed with the tree.
	if _, err := s.GetThread(child.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetThread(child) error = %v, want sql.ErrNoRows", err)
	}
	childMsgs, err := s.ListMessages(child.ID)
	if err != nil {
		t.Fatalf("ListMessages(child) error = %v", err)
	}
	if len(childMsgs) != 0 {
		t.Errorf("child messages = %d, want 0", len(childMsgs))
	}
}

func TestDeleteThreadTreeRemovesDescendants(t *testing.T) {
	s := newTestStore(t)
	root := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	child := mustCreateThread(t, s, CreateThreadParams{CWD: "/work/child", ParentThreadID: root.ID})
	grandchild := mustCreateThread(t, s, CreateThreadParams{CWD: "/work/grand", ParentThreadID: child.ID})
	sibling := mustCreateThread(t, s, CreateThreadParams{CWD: "/other"})

	for _, id := range []string{root.ID, child.ID, grandchild.ID, sibling.ID} {
		mustAppendMessage(t, s, AppendMessageParams{ThreadID: id, Role: RoleUser, Content: "hello"})
	}

	deleted, err := s.DeleteThreadTree(root.ID)
	if err != nil {
		t.Fatalf("DeleteThreadTree() error = %v", err)
	}
	got := make(map[string]bool, len(deleted))
	for _, th := range deleted {
		got[th.ID] = true
	}
	for _, id := range []string{root.ID, child.ID, grandchild.ID} {
		if !got[id] {
			t.Errorf("deleted ids = %v, missing %q", got, id)
		}
		if _, err := s.GetThread(id); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("GetThread(%q) error = %v, want sql.ErrNoRows", id, err)
		}
		msgs, err := s.ListMessages(id)
		if err != nil {
			t.Fatalf("ListMessages(%q) error = %v", id, err)
		}
		if len(msgs) != 0 {
			t.Errorf("messages for %q = %d, want 0", id, len(msgs))
		}
	}
	if _, err := s.GetThread(sibling.ID); err != nil {
		t.Errorf("sibling thread was deleted: %v", err)
	}

	if _, err := s.DeleteThreadTree("thr_missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("DeleteThreadTree(missing) error = %v, want sql.ErrNoRows", err)
	}
}

func TestListThreadCWDs(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	mustCreateThread(t, s, CreateThreadParams{CWD: "/work/child"})
	mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})

	cwds, err := s.ListThreadCWDs()
	if err != nil {
		t.Fatalf("ListThreadCWDs() error = %v", err)
	}
	if len(cwds) != 2 {
		t.Fatalf("ListThreadCWDs() = %v, want 2 distinct cwds", cwds)
	}
	seen := map[string]bool{cwds[0]: true, cwds[1]: true}
	if !seen["/work"] || !seen["/work/child"] {
		t.Errorf("ListThreadCWDs() = %v, want /work and /work/child", cwds)
	}
}

func TestProviderSessionsAndSyncedSeq(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})

	if err := s.SetProviderSession(th.ID, ProviderOpenCode, "ses_oc"); err != nil {
		t.Fatalf("SetProviderSession(opencode) error = %v", err)
	}
	if err := s.SetProviderSession(th.ID, ProviderACP, "acp-uuid"); err != nil {
		t.Fatalf("SetProviderSession(acp) error = %v", err)
	}
	if err := s.SetSyncedSeq(th.ID, ProviderOpenCode, 4); err != nil {
		t.Fatalf("SetSyncedSeq(opencode) error = %v", err)
	}
	if err := s.SetSyncedSeq(th.ID, ProviderACP, 2); err != nil {
		t.Fatalf("SetSyncedSeq(acp) error = %v", err)
	}

	got, err := s.GetThread(th.ID)
	if err != nil {
		t.Fatalf("GetThread() error = %v", err)
	}
	if got.OpenCodeSessionID == nil || *got.OpenCodeSessionID != "ses_oc" {
		t.Errorf("OpenCodeSessionID = %v, want ses_oc", got.OpenCodeSessionID)
	}
	if got.ACPSessionID == nil || *got.ACPSessionID != "acp-uuid" {
		t.Errorf("ACPSessionID = %v, want acp-uuid", got.ACPSessionID)
	}
	if got.OpenCodeSyncedSeq != 4 || got.ACPSyncedSeq != 2 {
		t.Errorf("synced seqs = %d/%d, want 4/2", got.OpenCodeSyncedSeq, got.ACPSyncedSeq)
	}

	if err := s.SetProviderSession(th.ID, ProviderACP, ""); err != nil {
		t.Fatalf("SetProviderSession(clear) error = %v", err)
	}
	cleared, err := s.GetThread(th.ID)
	if err != nil {
		t.Fatalf("GetThread() error = %v", err)
	}
	if cleared.ACPSessionID != nil {
		t.Errorf("ACPSessionID = %v, want nil", cleared.ACPSessionID)
	}

	errorCases := []struct {
		name string
		call func() error
	}{
		{name: "invalid session provider", call: func() error {
			return s.SetProviderSession(th.ID, "bad provider", "x")
		}},
		{name: "invalid seq provider", call: func() error {
			return s.SetSyncedSeq(th.ID, "bad provider", 1)
		}},
		{name: "negative seq", call: func() error {
			return s.SetSyncedSeq(th.ID, ProviderOpenCode, -1)
		}},
		{name: "unknown status", call: func() error {
			return s.SetThreadStatus(th.ID, "sleeping")
		}},
		{name: "missing thread", call: func() error {
			return s.SetThreadStatus("thr_missing", StatusRunning)
		}},
	}
	for _, tt := range errorCases {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); err == nil {
				t.Fatalf("error = nil, want error")
			}
		})
	}
}

func TestClearACPSessions(t *testing.T) {
	s := newTestStore(t)

	threadA := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	seedTranscript(t, s, threadA.ID)
	if err := s.SetProviderSession(threadA.ID, ProviderACP, "acp-a"); err != nil {
		t.Fatalf("SetProviderSession() error = %v", err)
	}
	if err := s.SetProviderSession(threadA.ID, ProviderOpenCode, "ses-a"); err != nil {
		t.Fatalf("SetProviderSession() error = %v", err)
	}
	if err := s.SetSyncedSeq(threadA.ID, ProviderACP, 3); err != nil {
		t.Fatalf("SetSyncedSeq() error = %v", err)
	}

	threadB := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	if err := s.SetProviderSession(threadB.ID, ProviderACP, "acp-b"); err != nil {
		t.Fatalf("SetProviderSession() error = %v", err)
	}

	threadC := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	if err := s.SetProviderSession(threadC.ID, ProviderOpenCode, "ses-c"); err != nil {
		t.Fatalf("SetProviderSession() error = %v", err)
	}

	if err := s.ClearACPSessions(); err != nil {
		t.Fatalf("ClearACPSessions() error = %v", err)
	}

	a, err := s.GetThread(threadA.ID)
	if err != nil {
		t.Fatalf("GetThread(A) error = %v", err)
	}
	if a.ACPSessionID != nil {
		t.Errorf("A ACPSessionID = %v, want nil", a.ACPSessionID)
	}
	if a.OpenCodeSessionID == nil || *a.OpenCodeSessionID != "ses-a" {
		t.Errorf("A OpenCodeSessionID = %v, want ses-a", a.OpenCodeSessionID)
	}
	if a.ACPSyncedSeq != 3 {
		t.Errorf("A ACPSyncedSeq = %d, want 3 (cursor kept)", a.ACPSyncedSeq)
	}

	b, err := s.GetThread(threadB.ID)
	if err != nil {
		t.Fatalf("GetThread(B) error = %v", err)
	}
	if b.ACPSessionID != nil {
		t.Errorf("B ACPSessionID = %v, want nil", b.ACPSessionID)
	}

	c, err := s.GetThread(threadC.ID)
	if err != nil {
		t.Fatalf("GetThread(C) error = %v", err)
	}
	if c.OpenCodeSessionID == nil || *c.OpenCodeSessionID != "ses-c" {
		t.Errorf("C OpenCodeSessionID = %v, want ses-c", c.OpenCodeSessionID)
	}

	// Empty ACP session must force a full re-handoff despite the kept cursor.
	handoff, err := s.BuildDeltaHandoff(threadA.ID, ProviderACP, 0)
	if err != nil {
		t.Fatalf("BuildDeltaHandoff() error = %v", err)
	}
	for _, want := range []string{"first question", "first answer", "second question"} {
		if !strings.Contains(handoff, want) {
			t.Errorf("handoff missing %q:\n%s", want, handoff)
		}
	}
}

func TestBuildDeltaHandoff(t *testing.T) {
	longOldest := strings.Repeat("old-context ", 20)

	tests := []struct {
		name      string
		build     func(t *testing.T, s *Store) (threadID, provider string, maxChars int)
		wantEmpty bool
		wantErr   bool
		contains  []string
		missing   []string
		maxRunes  int
	}{
		{
			name: "empty thread",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				return th.ID, ProviderOpenCode, 0
			},
			wantEmpty: true,
		},
		{
			name: "no messages after cursor",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				seedTranscript(t, s, th.ID)
				if err := s.SetProviderSession(th.ID, ProviderOpenCode, "ses_1"); err != nil {
					t.Fatalf("SetProviderSession() error = %v", err)
				}
				if err := s.SetSyncedSeq(th.ID, ProviderOpenCode, 3); err != nil {
					t.Fatalf("SetSyncedSeq() error = %v", err)
				}
				return th.ID, ProviderOpenCode, 0
			},
			wantEmpty: true,
		},
		{
			name: "no session includes full transcript",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				seedTranscript(t, s, th.ID)
				return th.ID, ProviderOpenCode, 0
			},
			contains: []string{"<context_handoff>", "</context_handoff>", "first question", "first answer", "second question"},
			missing:  []string{"earlier context truncated"},
		},
		{
			name: "delta only after synced seq",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				seedTranscript(t, s, th.ID)
				if err := s.SetProviderSession(th.ID, ProviderOpenCode, "ses_1"); err != nil {
					t.Fatalf("SetProviderSession() error = %v", err)
				}
				if err := s.SetSyncedSeq(th.ID, ProviderOpenCode, 2); err != nil {
					t.Fatalf("SetSyncedSeq() error = %v", err)
				}
				return th.ID, ProviderOpenCode, 0
			},
			contains: []string{"second question"},
			missing:  []string{"first question", "first answer"},
		},
		{
			name: "provider switch ignores other provider cursor",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				seedTranscript(t, s, th.ID)
				if err := s.SetProviderSession(th.ID, ProviderOpenCode, "ses_1"); err != nil {
					t.Fatalf("SetProviderSession() error = %v", err)
				}
				if err := s.SetSyncedSeq(th.ID, ProviderOpenCode, 2); err != nil {
					t.Fatalf("SetSyncedSeq() error = %v", err)
				}
				return th.ID, ProviderACP, 0
			},
			contains: []string{"first question", "first answer", "second question"},
			missing:  []string{"earlier context truncated"},
		},
		{
			name: "truncates oldest to fit budget",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: longOldest})
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleAssistant, Content: "brand new answer"})
				return th.ID, ProviderOpenCode, 120
			},
			contains: []string{"brand new answer", "[...earlier context truncated]", "<context_handoff>", "</context_handoff>"},
			missing:  []string{"old-context"},
			maxRunes: 120,
		},
		{
			name: "keeps several newest messages when the oldest are dropped",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: longOldest})
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "older-message-0001"})
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "middle-message-001"})
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "newest-message-001"})
				return th.ID, ProviderOpenCode, 121
			},
			contains: []string{"middle-message-001", "newest-message-001", "[...earlier context truncated]"},
			missing:  []string{"old-context", "older-message-0001"},
			maxRunes: 121,
		},
		{
			name: "tiny budget stays within cap without a marker",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: strings.Repeat("héllo ", 100)})
				return th.ID, ProviderOpenCode, 40
			},
			maxRunes: 40,
		},
		{
			name: "default budget keeps short transcript",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "a short question"})
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleAssistant, Content: "a short answer"})
				return th.ID, ProviderOpenCode, 0
			},
			contains: []string{"a short question", "a short answer"},
			missing:  []string{"earlier context truncated"},
			maxRunes: 16000,
		},
		{
			name: "clips a single oversized message",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				mustAppendMessage(t, s, AppendMessageParams{
					ThreadID: th.ID, Role: RoleUser, Content: strings.Repeat("héllo ", 100),
				})
				return th.ID, ProviderOpenCode, 90
			},
			contains: []string{"[...earlier context truncated]", "héllo"},
			maxRunes: 90,
		},
		{
			name: "invalid provider",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				return th.ID, "bad provider", 0
			},
			wantErr: true,
		},
		{
			name: "missing thread",
			build: func(t *testing.T, s *Store) (string, string, int) {
				return "thr_missing", ProviderOpenCode, 0
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			threadID, provider, maxChars := tt.build(t, s)

			got, err := s.BuildDeltaHandoff(threadID, provider, maxChars)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("BuildDeltaHandoff() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("BuildDeltaHandoff() error = %v", err)
			}
			if tt.wantEmpty {
				if got != "" {
					t.Fatalf("BuildDeltaHandoff() = %q, want empty", got)
				}
				return
			}
			if got == "" {
				t.Fatalf("BuildDeltaHandoff() = empty, want content")
			}
			for _, want := range tt.contains {
				if !strings.Contains(got, want) {
					t.Errorf("handoff missing %q:\n%s", want, got)
				}
			}
			for _, unwanted := range tt.missing {
				if strings.Contains(got, unwanted) {
					t.Errorf("handoff unexpectedly contains %q:\n%s", unwanted, got)
				}
			}
			if tt.maxRunes > 0 {
				if n := utf8.RuneCountInString(got); n > tt.maxRunes {
					t.Errorf("handoff runes = %d, want <= %d", n, tt.maxRunes)
				}
				if !utf8.ValidString(got) {
					t.Errorf("handoff is not valid UTF-8")
				}
			}
		})
	}
}

func TestBuildHistoryHandoff(t *testing.T) {
	t.Run("returns the prefix through the cursor", func(t *testing.T) {
		s := newTestStore(t)
		th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", ActiveProvider: ProviderCodex})
		first := mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "first question"})
		answer := mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleAssistant, Content: "first answer"})
		mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "second question"})

		got, err := s.BuildHistoryHandoff(th.ID, answer.Seq, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{first.Content, answer.Content} {
			if !strings.Contains(got, want) {
				t.Errorf("history missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "second question") {
			t.Errorf("history leaked messages after the cursor:\n%s", got)
		}
	})

	t.Run("bounds the prefix to the newest messages", func(t *testing.T) {
		s := newTestStore(t)
		th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
		mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: strings.Repeat("old ", 80)})
		last := mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleAssistant, Content: "newest answer"})

		got, err := s.BuildHistoryHandoff(th.ID, last.Seq, 120)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got, "newest answer") || !strings.Contains(got, "[...earlier context truncated]") {
			t.Fatalf("bounded history = %q", got)
		}
		if n := utf8.RuneCountInString(got); n > 120 {
			t.Fatalf("history runes = %d, want <= 120", n)
		}
	})

	t.Run("missing thread", func(t *testing.T) {
		s := newTestStore(t)
		if _, err := s.BuildHistoryHandoff("thr_missing", 3, 0); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("error = %v, want sql.ErrNoRows", err)
		}
	})
}

func TestJSONUsesCamelCase(t *testing.T) {
	branch := "feature/x"
	parent := "thr_parent"
	session := "ses_1"
	th := Thread{
		ID:                "thr_1",
		Title:             "demo",
		CWD:               "/work",
		WorktreeBranch:    &branch,
		ParentThreadID:    &parent,
		ActiveProvider:    ProviderOpenCode,
		ActiveModel:       DefaultOpenCodeModel,
		OpenCodeSessionID: &session,
		OpenCodeSyncedSeq: 2,
		Status:            StatusIdle,
		CreatedAt:         1,
		UpdatedAt:         2,
		ChildCount:        3,
	}
	data, err := json.Marshal(th)
	if err != nil {
		t.Fatalf("json.Marshal(Thread) error = %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal(Thread) error = %v", err)
	}
	for _, key := range []string{
		"id", "title", "cwd", "worktreeBranch", "parentThreadId", "activeProvider",
		"activeModel", "opencodeSessionId", "opencodeSyncedSeq", "acpSyncedSeq",
		"status", "createdAt", "updatedAt", "childCount",
	} {
		if _, ok := raw[key]; !ok {
			t.Errorf("thread JSON missing key %q: %s", key, data)
		}
	}
	if _, ok := raw["ActiveProvider"]; ok {
		t.Errorf("thread JSON leaked Go field name: %s", data)
	}

	msgData, err := json.Marshal(Message{ID: "msg_1", ThreadID: "thr_1", Seq: 1, Role: RoleUser, Content: "hi", CreatedAt: 3})
	if err != nil {
		t.Fatalf("json.Marshal(Message) error = %v", err)
	}
	var msgRaw map[string]any
	if err := json.Unmarshal(msgData, &msgRaw); err != nil {
		t.Fatalf("json.Unmarshal(Message) error = %v", err)
	}
	for _, key := range []string{"id", "threadId", "seq", "role", "content", "createdAt"} {
		if _, ok := msgRaw[key]; !ok {
			t.Errorf("message JSON missing key %q: %s", key, msgData)
		}
	}
}

func TestResetRunningThreads(t *testing.T) {
	s := newTestStore(t)

	running := mustCreateThread(t, s, CreateThreadParams{
		CWD: "/work/running", Status: StatusRunning,
	})
	idle := mustCreateThread(t, s, CreateThreadParams{
		CWD: "/work/idle", Status: StatusIdle,
	})

	reset, err := s.ResetRunningThreads()
	if err != nil {
		t.Fatalf("ResetRunningThreads() error = %v", err)
	}
	if reset != 1 {
		t.Fatalf("ResetRunningThreads() = %d, want 1", reset)
	}

	got, err := s.GetThread(running.ID)
	if err != nil {
		t.Fatalf("GetThread(running) error = %v", err)
	}
	if got.Status != StatusError {
		t.Errorf("stale running thread status = %q, want error", got.Status)
	}

	untouched, err := s.GetThread(idle.ID)
	if err != nil {
		t.Fatalf("GetThread(idle) error = %v", err)
	}
	if untouched.Status != StatusIdle {
		t.Errorf("idle thread status = %q, want idle", untouched.Status)
	}

	// Nothing left running: the second pass is a no-op.
	if again, err := s.ResetRunningThreads(); err != nil || again != 0 {
		t.Fatalf("second ResetRunningThreads() = %d, %v, want 0, nil", again, err)
	}
}

func TestUpdateMessageContent(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	msg := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID: th.ID, Role: RoleSystem, Content: `{"status":"running"}`,
	})
	sibling := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID: th.ID, Role: RoleUser, Content: "keep me",
	})

	if err := s.UpdateMessageContent(msg.ID, `{"status":"done"}`); err != nil {
		t.Fatalf("UpdateMessageContent() error = %v", err)
	}

	messages, err := s.ListMessages(th.ID)
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(messages))
	}
	if messages[0].ID != msg.ID || messages[0].Content != `{"status":"done"}` || messages[0].Seq != msg.Seq {
		t.Errorf("updated message = %+v", messages[0])
	}
	if messages[1].ID != sibling.ID || messages[1].Content != "keep me" {
		t.Errorf("sibling message changed: %+v", messages[1])
	}

	if err := s.UpdateMessageContent("msg_missing", "x"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("UpdateMessageContent(unknown) error = %v, want sql.ErrNoRows", err)
	}
}

func TestResolveAndReopenThread(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolve.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "ship it"})
	if th.Resolved || th.ResolvedAt != nil {
		t.Fatalf("new thread resolved = %v (%v), want false (nil)", th.Resolved, th.ResolvedAt)
	}

	tr := true
	resolved, err := s.UpdateThread(th.ID, UpdateThreadParams{Resolved: &tr})
	if err != nil {
		t.Fatalf("UpdateThread(resolved=true) error = %v", err)
	}
	if !resolved.Resolved || resolved.ResolvedAt == nil || *resolved.ResolvedAt <= 0 {
		t.Fatalf("resolved thread = %+v, want Resolved=true and positive ResolvedAt", resolved)
	}

	// Reopen DB to verify migration v2 idempotency and persistence.
	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen Open() error = %v", err)
	}
	defer s.Close()

	got, err := s.GetThread(th.ID)
	if err != nil {
		t.Fatalf("GetThread() after reopen error = %v", err)
	}
	if !got.Resolved || got.ResolvedAt == nil {
		t.Fatalf("reopened thread = %+v, want Resolved=true", got)
	}

	fa := false
	reopened, err := s.UpdateThread(th.ID, UpdateThreadParams{Resolved: &fa})
	if err != nil {
		t.Fatalf("UpdateThread(resolved=false) error = %v", err)
	}
	if reopened.Resolved || reopened.ResolvedAt != nil {
		t.Fatalf("reopened thread = %+v, want Resolved=false and nil ResolvedAt", reopened)
	}
}

func TestMigrationV3(t *testing.T) {
	if len(migrations) < 3 {
		t.Fatalf("migrations len = %d, want >= 3", len(migrations))
	}
	if migrations[2].version != 3 {
		t.Fatalf("migrations[2].version = %d, want 3", migrations[2].version)
	}

	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	for _, table := range []string{"usage_events", "settings"} {
		var name string
		if err := s.db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name); err != nil {
			t.Errorf("table %q missing: %v", table, err)
		}
	}
	var index string
	if err := s.db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`,
		"idx_usage_events_created").Scan(&index); err != nil {
		t.Errorf("index idx_usage_events_created missing: %v", err)
	}

	var version int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("schema_migrations error = %v", err)
	}
	if version != len(migrations) {
		t.Errorf("schema version = %d, want %d", version, len(migrations))
	}

	// The v3 statements are additive: replaying them must be a no-op.
	for _, stmt := range migrations[2].statements {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("replaying migration 3 statement error = %v", err)
		}
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen Open() error = %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("count migrations error = %v", err)
	}
	if count != len(migrations) {
		t.Errorf("migration rows = %d, want %d", count, len(migrations))
	}

	// The replayed v3 tables still work after reopen.
	if err := s.SetSetting("usage.goal.daily", "5"); err != nil {
		t.Fatalf("SetSetting() error = %v", err)
	}
	if err := s.RecordUsage(UsageEvent{
		ThreadID: "thr_1", Provider: ProviderOpenCode, Model: DefaultOpenCodeModel,
		InputTokens: 1, OutputTokens: 1,
	}); err != nil {
		t.Fatalf("RecordUsage() error = %v", err)
	}
}

func TestRecordUsageDefaults(t *testing.T) {
	s := newTestStore(t)

	before := nowMillis()
	if err := s.RecordUsage(UsageEvent{
		ThreadID:      "thr_1",
		Provider:      ProviderOpenCode,
		Model:         DefaultOpenCodeModel,
		InputTokens:   10,
		OutputTokens:  5,
		ThoughtTokens: 2,
		ContextUsed:   1024,
		ContextSize:   8192,
		CostUSD:       0.5,
	}); err != nil {
		t.Fatalf("RecordUsage() error = %v", err)
	}

	var (
		id         string
		total      int64
		createdAt  int64
		contextUse int64
		contextSz  int64
	)
	if err := s.db.QueryRow(`SELECT id, total_tokens, created_at, context_used, context_size
		FROM usage_events`).Scan(&id, &total, &createdAt, &contextUse, &contextSz); err != nil {
		t.Fatalf("query usage_events error = %v", err)
	}
	if !strings.HasPrefix(id, "usg_") {
		t.Errorf("generated id = %q, want usg_ prefix", id)
	}
	if total != 17 {
		t.Errorf("total_tokens = %d, want 17 (input + output + thought)", total)
	}
	if createdAt < before {
		t.Errorf("created_at = %d, want >= %d", createdAt, before)
	}
	if contextUse != 1024 || contextSz != 8192 {
		t.Errorf("context = %d/%d, want 1024/8192", contextUse, contextSz)
	}

	// An explicit total is preserved, and an explicit id/created_at are kept.
	if err := s.RecordUsage(UsageEvent{
		ID: "usg_explicit", ThreadID: "thr_1", Provider: ProviderACP, Model: DefaultACPModel,
		InputTokens: 1, OutputTokens: 1, TotalTokens: 42, CreatedAt: 12345,
	}); err != nil {
		t.Fatalf("RecordUsage(explicit) error = %v", err)
	}
	var explicitTotal, explicitCreated int64
	if err := s.db.QueryRow(`SELECT total_tokens, created_at FROM usage_events WHERE id = ?`,
		"usg_explicit").Scan(&explicitTotal, &explicitCreated); err != nil {
		t.Fatalf("query explicit usage event error = %v", err)
	}
	if explicitTotal != 42 || explicitCreated != 12345 {
		t.Errorf("explicit event = total %d, created %d; want 42, 12345", explicitTotal, explicitCreated)
	}
}

func checkUsageBucket(t *testing.T, label string, got, want UsageBucket) {
	t.Helper()
	g, w := got, want
	g.CostUSD, w.CostUSD = 0, 0
	if g != w {
		t.Errorf("%s bucket = %+v, want %+v", label, got, want)
	}
	if diff := got.CostUSD - want.CostUSD; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("%s cost = %v, want %v", label, got.CostUSD, want.CostUSD)
	}
}

func TestRecordUsageSanitizesInvalidValues(t *testing.T) {
	s := newTestStore(t)

	for _, ev := range []UsageEvent{
		{
			ThreadID: "thr_1", Provider: ProviderOpenCode, Model: DefaultOpenCodeModel,
			InputTokens: -5, OutputTokens: -1, ThoughtTokens: -2, TotalTokens: -9,
			CachedReadTokens: -3, CachedWriteTokens: -4, ContextUsed: -10,
			ContextSize: -20, CostUSD: math.Inf(1),
		},
		{
			ThreadID: "thr_1", Provider: ProviderOpenCode, Model: DefaultOpenCodeModel,
			InputTokens: 4, CostUSD: math.NaN(),
		},
	} {
		if err := s.RecordUsage(ev); err != nil {
			t.Fatalf("RecordUsage() error = %v", err)
		}
	}

	var (
		negativeInput, negativeTotal, negativeContext int64
		negativeCost                                  float64
	)
	if err := s.db.QueryRow(`SELECT input_tokens, total_tokens, context_size, cost_usd
		FROM usage_events WHERE input_tokens = 0`).Scan(
		&negativeInput, &negativeTotal, &negativeContext, &negativeCost); err != nil {
		t.Fatalf("query sanitized event: %v", err)
	}
	if negativeInput != 0 || negativeTotal != 0 || negativeContext != 0 || negativeCost != 0 {
		t.Errorf("sanitized event = input %d total %d context %d cost %v; want all zero",
			negativeInput, negativeTotal, negativeContext, negativeCost)
	}

	summary, err := s.UsageSummary()
	if err != nil {
		t.Fatalf("UsageSummary() error = %v", err)
	}
	if _, err := json.Marshal(summary); err != nil {
		t.Fatalf("UsageSummary() is not JSON-encodable after bad cost readings: %v", err)
	}
}

func TestRecordUsageAndUsageSummary(t *testing.T) {
	s := newTestStore(t)

	now := nowMillis()
	const dayMillis = 24 * 60 * 60 * 1000
	todayAt := now
	weekAt := now - 3*dayMillis
	oldAt := now - 30*dayMillis

	for _, ev := range []UsageEvent{
		{
			ThreadID: "thr_1", Provider: ProviderOpenCode, Model: DefaultOpenCodeModel,
			InputTokens: 100, OutputTokens: 20, ThoughtTokens: 5,
			CachedReadTokens: 7, CachedWriteTokens: 3, CostUSD: 0.01, CreatedAt: todayAt,
		},
		{
			ThreadID: "thr_1", Provider: ProviderOpenCode, Model: DefaultOpenCodeModel,
			InputTokens: 50, OutputTokens: 10, TotalTokens: 999, CostUSD: 0.25, CreatedAt: weekAt,
		},
		{
			ThreadID: "thr_2", Provider: ProviderACP, Model: DefaultACPModel,
			InputTokens: 1000, OutputTokens: 200, CostUSD: 1.5, CreatedAt: oldAt,
		},
		{
			ThreadID: "thr_2", Provider: ProviderACP, Model: DefaultACPModel,
			InputTokens: 3, OutputTokens: 4, CreatedAt: todayAt,
		},
	} {
		if err := s.RecordUsage(ev); err != nil {
			t.Fatalf("RecordUsage() error = %v", err)
		}
	}

	summary, err := s.UsageSummary()
	if err != nil {
		t.Fatalf("UsageSummary() error = %v", err)
	}
	if len(summary) != 2 {
		t.Fatalf("UsageSummary() providers = %d, want 2", len(summary))
	}

	oc, ok := summary[ProviderOpenCode]
	if !ok {
		t.Fatalf("UsageSummary() missing %q", ProviderOpenCode)
	}
	checkUsageBucket(t, "opencode today", oc.Today, UsageBucket{
		Turns: 1, InputTokens: 100, OutputTokens: 20, CachedReadTokens: 7,
		CachedWriteTokens: 3, ThoughtTokens: 5, TotalTokens: 125, CostUSD: 0.01,
	})
	checkUsageBucket(t, "opencode week", oc.Week, UsageBucket{
		Turns: 2, InputTokens: 150, OutputTokens: 30, CachedReadTokens: 7,
		CachedWriteTokens: 3, ThoughtTokens: 5, TotalTokens: 1124, CostUSD: 0.26,
	})
	checkUsageBucket(t, "opencode allTime", oc.AllTime, UsageBucket{
		Turns: 2, InputTokens: 150, OutputTokens: 30, CachedReadTokens: 7,
		CachedWriteTokens: 3, ThoughtTokens: 5, TotalTokens: 1124, CostUSD: 0.26,
	})

	acp, ok := summary[ProviderACP]
	if !ok {
		t.Fatalf("UsageSummary() missing %q", ProviderACP)
	}
	checkUsageBucket(t, "acp today", acp.Today, UsageBucket{
		Turns: 1, InputTokens: 3, OutputTokens: 4, TotalTokens: 7,
	})
	checkUsageBucket(t, "acp week", acp.Week, UsageBucket{
		Turns: 1, InputTokens: 3, OutputTokens: 4, TotalTokens: 7,
	})
	checkUsageBucket(t, "acp allTime", acp.AllTime, UsageBucket{
		Turns: 2, InputTokens: 1003, OutputTokens: 204, TotalTokens: 1207, CostUSD: 1.5,
	})
}

func TestUsageSummaryEmpty(t *testing.T) {
	s := newTestStore(t)
	summary, err := s.UsageSummary()
	if err != nil {
		t.Fatalf("UsageSummary() error = %v", err)
	}
	if len(summary) != 0 {
		t.Fatalf("UsageSummary() = %+v, want empty map", summary)
	}
}

func TestSettings(t *testing.T) {
	s := newTestStore(t)

	got, err := s.GetSetting("usage.goal.daily")
	if err != nil {
		t.Fatalf("GetSetting(missing) error = %v", err)
	}
	if got != "" {
		t.Errorf("GetSetting(missing) = %q, want empty", got)
	}

	if err := s.SetSetting("usage.goal.daily", "5.00"); err != nil {
		t.Fatalf("SetSetting() error = %v", err)
	}
	if got, err = s.GetSetting("usage.goal.daily"); err != nil {
		t.Fatalf("GetSetting() error = %v", err)
	}
	if got != "5.00" {
		t.Errorf("GetSetting() = %q, want %q", got, "5.00")
	}

	var updatedAt int64
	if err := s.db.QueryRow(`SELECT updated_at FROM settings WHERE key = ?`,
		"usage.goal.daily").Scan(&updatedAt); err != nil {
		t.Fatalf("query setting updated_at error = %v", err)
	}
	if updatedAt <= 0 {
		t.Errorf("updated_at = %d, want > 0", updatedAt)
	}

	if err := s.SetSetting("usage.goal.daily", "10.00"); err != nil {
		t.Fatalf("SetSetting(upsert) error = %v", err)
	}
	if got, err = s.GetSetting("usage.goal.daily"); err != nil {
		t.Fatalf("GetSetting() error = %v", err)
	}
	if got != "10.00" {
		t.Errorf("GetSetting() after upsert = %q, want %q", got, "10.00")
	}

	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM settings`).Scan(&rows); err != nil {
		t.Fatalf("count settings error = %v", err)
	}
	if rows != 1 {
		t.Errorf("settings rows = %d, want 1 (upsert must not duplicate)", rows)
	}

	if err := s.SetSetting("usage.goal.monthly", ""); err != nil {
		t.Fatalf("SetSetting(empty value) error = %v", err)
	}
	if got, err = s.GetSetting("usage.goal.monthly"); err != nil {
		t.Fatalf("GetSetting(empty value) error = %v", err)
	}
	if got != "" {
		t.Errorf("GetSetting(empty value) = %q, want empty", got)
	}
}

func TestUsageJSONUsesCamelCase(t *testing.T) {
	data, err := json.Marshal(UsageEvent{
		ID: "usg_1", ThreadID: "thr_1", Provider: ProviderOpenCode, Model: DefaultOpenCodeModel,
		InputTokens: 1, OutputTokens: 2, CachedReadTokens: 3, CachedWriteTokens: 4,
		ThoughtTokens: 5, TotalTokens: 8, ContextUsed: 6, ContextSize: 7,
		CostUSD: 0.25, CreatedAt: 9,
	})
	if err != nil {
		t.Fatalf("json.Marshal(UsageEvent) error = %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal(UsageEvent) error = %v", err)
	}
	for _, key := range []string{
		"id", "threadId", "provider", "model", "inputTokens", "outputTokens",
		"cachedReadTokens", "cachedWriteTokens", "thoughtTokens", "totalTokens",
		"contextUsed", "contextSize", "costUsd", "createdAt",
	} {
		if _, ok := raw[key]; !ok {
			t.Errorf("usage event JSON missing key %q: %s", key, data)
		}
	}

	summaryData, err := json.Marshal(map[string]ProviderUsageSummary{
		ProviderOpenCode: {Today: UsageBucket{Turns: 1, InputTokens: 2, CostUSD: 0.5}},
	})
	if err != nil {
		t.Fatalf("json.Marshal(ProviderUsageSummary) error = %v", err)
	}
	var summaryRaw map[string]map[string]map[string]any
	if err := json.Unmarshal(summaryData, &summaryRaw); err != nil {
		t.Fatalf("json.Unmarshal(ProviderUsageSummary) error = %v", err)
	}
	for _, key := range []string{"today", "week", "allTime"} {
		if _, ok := summaryRaw[ProviderOpenCode][key]; !ok {
			t.Errorf("summary JSON missing key %q: %s", key, summaryData)
		}
	}
	for _, key := range []string{
		"turns", "inputTokens", "outputTokens", "cachedReadTokens",
		"cachedWriteTokens", "thoughtTokens", "totalTokens", "costUsd",
	} {
		if _, ok := summaryRaw[ProviderOpenCode]["today"][key]; !ok {
			t.Errorf("bucket JSON missing key %q: %s", key, summaryData)
		}
	}
}

func TestGetThreadByProviderSession(t *testing.T) {
	s := newTestStore(t)
	parent := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	child := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", ParentThreadID: parent.ID})
	if err := s.SetProviderSession(child.ID, ProviderOpenCode, "ses_child"); err != nil {
		t.Fatalf("SetProviderSession() error = %v", err)
	}

	got, err := s.GetThreadByProviderSession(ProviderOpenCode, "ses_child")
	if err != nil {
		t.Fatalf("GetThreadByProviderSession() error = %v", err)
	}
	if got.ID != child.ID || got.ParentThreadID == nil || *got.ParentThreadID != parent.ID {
		t.Errorf("thread = %+v, want child %s under %s", got, child.ID, parent.ID)
	}

	if _, err := s.GetThreadByProviderSession(ProviderOpenCode, "ses_missing"); err != sql.ErrNoRows {
		t.Errorf("missing session error = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.GetThreadByProviderSession("bad provider", "ses_child"); err == nil {
		t.Error("invalid provider error = nil, want error")
	}
}

func TestCodexHandoff(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", ActiveProvider: ProviderCodex})
	seedTranscript(t, s, th.ID)
	if err := s.SetProviderSession(th.ID, ProviderCodex, "codex-thread"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSyncedSeq(th.ID, ProviderCodex, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearACPSessions(); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetThread(th.ID)
	if err != nil || got.CodexSessionID == nil || *got.CodexSessionID != "codex-thread" || got.CodexSyncedSeq != 2 {
		t.Fatalf("thread %+v, error %v", got, err)
	}
	delta, err := s.BuildDeltaHandoff(th.ID, ProviderCodex, 0)
	if err != nil || strings.Contains(delta, "first answer") || !strings.Contains(delta, "second question") {
		t.Fatalf("delta %q, error %v", delta, err)
	}
	full, err := s.BuildDeltaHandoff(th.ID, ProviderOpenCode, 0)
	if err != nil || !strings.Contains(full, "first answer") {
		t.Fatalf("handoff %q, error %v", full, err)
	}
}

func TestOpenRestrictsDatabaseFileModes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
	}{
		{"new database", false},
		{"existing world-readable database", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.db")
			if tc.existing {
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			st, err := Open(path)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if _, err := st.CreateThread(CreateThreadParams{Title: "x", CWD: t.TempDir()}); err != nil {
				t.Fatalf("CreateThread: %v", err)
			}

			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Fatalf("database mode = %o, want 600", got)
			}
			for _, suffix := range []string{"-wal", "-shm"} {
				info, err := os.Stat(path + suffix)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode().Perm(); got&0o077 != 0 {
					t.Fatalf("%s mode = %o, want owner-only", suffix, got)
				}
			}
		})
	}
}

func TestIsOnDiskPath(t *testing.T) {
	for path, want := range map[string]bool{
		"/tmp/state.db":              true,
		"state.db":                   true,
		":memory:":                   false,
		"file::memory:?cache=shared": false,
		"file:/tmp/state.db?mode=ro": false,
	} {
		if got := isOnDiskPath(path); got != want {
			t.Errorf("isOnDiskPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestClearProviderSessionIDsLeavesNewerSessions(t *testing.T) {
	s := newTestStore(t)

	dead := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	if err := s.SetProviderSession(dead.ID, ProviderACP, "acp-dead"); err != nil {
		t.Fatalf("SetProviderSession() error = %v", err)
	}
	if err := s.SetSyncedSeq(dead.ID, ProviderACP, 3); err != nil {
		t.Fatalf("SetSyncedSeq() error = %v", err)
	}
	fresh := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	if err := s.SetProviderSession(fresh.ID, ProviderACP, "acp-fresh"); err != nil {
		t.Fatalf("SetProviderSession() error = %v", err)
	}

	if err := s.ClearProviderSessionIDs(ProviderACP, nil); err != nil {
		t.Fatalf("ClearProviderSessionIDs(nil) error = %v", err)
	}
	if err := s.ClearProviderSessionIDs(ProviderACP, []string{"acp-dead", "acp-gone"}); err != nil {
		t.Fatalf("ClearProviderSessionIDs() error = %v", err)
	}

	d, err := s.GetThread(dead.ID)
	if err != nil {
		t.Fatalf("GetThread(dead) error = %v", err)
	}
	if d.ACPSessionID != nil {
		t.Errorf("dead ACPSessionID = %v, want nil", *d.ACPSessionID)
	}
	if d.ACPSyncedSeq != 3 {
		t.Errorf("dead ACPSyncedSeq = %d, want 3 (cursor kept)", d.ACPSyncedSeq)
	}
	f, err := s.GetThread(fresh.ID)
	if err != nil {
		t.Fatalf("GetThread(fresh) error = %v", err)
	}
	if f.ACPSessionID == nil || *f.ACPSessionID != "acp-fresh" {
		t.Errorf("fresh ACPSessionID = %v, want acp-fresh", f.ACPSessionID)
	}
}
