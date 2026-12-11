package store

import (
	"database/sql"
	"encoding/json"
	"errors"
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
		if version != 1 {
			t.Errorf("schema version = %d, want 1", version)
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
		{name: "unknown provider", params: CreateThreadParams{CWD: "/work", ActiveProvider: "gemini"}, wantErr: true},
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

	badProvider := "gemini"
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

	if err := s.DeleteThread(th.ID); err != nil {
		t.Fatalf("DeleteThread() error = %v", err)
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

	// Child threads are not linked by a foreign key; only their messages cascade.
	if _, err := s.GetThread(child.ID); err != nil {
		t.Errorf("child thread after parent delete error = %v", err)
	}
	childMsgs, err := s.ListMessages(child.ID)
	if err != nil {
		t.Fatalf("ListMessages(child) error = %v", err)
	}
	if len(childMsgs) != 1 {
		t.Errorf("child messages = %d, want 1", len(childMsgs))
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
		{name: "unknown session provider", call: func() error {
			return s.SetProviderSession(th.ID, "gemini", "x")
		}},
		{name: "unknown seq provider", call: func() error {
			return s.SetSyncedSeq(th.ID, "gemini", 1)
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
			name: "unknown provider",
			build: func(t *testing.T, s *Store) (string, string, int) {
				th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
				return th.ID, "gemini", 0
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
