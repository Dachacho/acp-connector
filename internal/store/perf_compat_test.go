package store

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func openCompatStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "compat.db"))
	if err != nil {
		t.Fatalf("Open error = %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// CreateThread builds its result in memory; it must match a fresh read.
func TestCreateThreadMatchesGetThread(t *testing.T) {
	s := openCompatStore(t)
	cases := []CreateThreadParams{
		{CWD: "/tmp/a"},
		{CWD: "  /tmp/b  ", Title: "  Titled  ", ActiveProvider: ProviderACP, Status: StatusRunning},
		{CWD: "/tmp/c", WorktreeBranch: "feat/x", WorktreeRepo: "/repo", WorktreeBase: "main",
			ParentThreadID: "thr_parent", ActiveProvider: "custom-agent", ActiveModel: "m1"},
		{CWD: "/tmp/d", WorktreeBranch: "   ", WorktreeRepo: " ", WorktreeBase: "\t", ParentThreadID: " "},
		{CWD: "/tmp/e", WorktreeBranch: " padded "},
	}
	for i, p := range cases {
		created, err := s.CreateThread(p)
		if err != nil {
			t.Fatalf("case %d: CreateThread error = %v", i, err)
		}
		got, err := s.GetThread(created.ID)
		if err != nil {
			t.Fatalf("case %d: GetThread error = %v", i, err)
		}
		if !reflect.DeepEqual(created, got) {
			t.Errorf("case %d: CreateThread = %+v\nGetThread = %+v", i, *created, *got)
		}
	}
}

func TestAppendMessageSeqAndAttachments(t *testing.T) {
	s := openCompatStore(t)
	th, err := s.CreateThread(CreateThreadParams{CWD: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateThread(CreateThreadParams{CWD: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	for want := 1; want <= 3; want++ {
		msg, err := s.AppendMessage(AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "x"})
		if err != nil {
			t.Fatal(err)
		}
		if msg.Seq != want {
			t.Fatalf("seq = %d, want %d", msg.Seq, want)
		}
	}
	// Seq is per thread.
	msg, err := s.AppendMessage(AppendMessageParams{ThreadID: other.ID, Role: RoleUser, Content: "y",
		Attachments: []Attachment{{Name: " a.png ", MimeType: " image/png ", RelPath: "a", SizeBytes: 3}}})
	if err != nil {
		t.Fatal(err)
	}
	if msg.Seq != 1 || len(msg.Attachments) != 1 || msg.Attachments[0].Name != "a.png" ||
		msg.Attachments[0].MessageID != msg.ID || msg.Attachments[0].CreatedAt != msg.CreatedAt {
		t.Fatalf("appended = %+v", *msg)
	}
	got, err := s.GetMessage(other.ID, msg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, msg) {
		t.Errorf("GetMessage = %+v\nAppendMessage = %+v", *got, *msg)
	}
	if _, err := s.AppendMessage(AppendMessageParams{ThreadID: "missing", Role: RoleUser}); err == nil {
		t.Fatal("append to missing thread succeeded")
	}
	msgs, err := s.ListMessages(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3", len(msgs))
	}
}

// The thread-scoped transcript queries decode roles from integers; they must
// agree with the generic scanner for every role, including legacy text.
func TestThreadMessageQueriesMatchGetMessage(t *testing.T) {
	s := openCompatStore(t)
	th, err := s.CreateThread(CreateThreadParams{CWD: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{RoleUser, RoleAssistant, RoleToolSummary, RoleSystem} {
		if _, err := s.AppendMessage(AppendMessageParams{ThreadID: th.ID, Role: role,
			Provider: ProviderOpenCode, Model: "m", Content: role}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO messages (id, thread_id, seq, role, content, created_at)
		VALUES ('legacy', ?, 5, 'legacy_role', 'old', 1)`, th.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "img",
		Attachments: []Attachment{{Name: "b.png", MimeType: "image/png", RelPath: "b"}}}); err != nil {
		t.Fatal(err)
	}

	full, err := s.ListMessages(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	page, more, err := s.MessagePage(th.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if more || !reflect.DeepEqual(full, page) {
		t.Fatalf("MessagePage = %+v (more=%v)\nListMessages = %+v", page, more, full)
	}
	if len(full) != 6 || full[4].Role != "legacy_role" || full[4].Provider != "" || len(full[5].Attachments) != 1 {
		t.Fatalf("ListMessages = %+v", full)
	}
	for _, m := range full {
		got, err := s.GetMessage(th.ID, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(*got, m) {
			t.Errorf("GetMessage = %+v\nListMessages row = %+v", *got, m)
		}
	}
	before, _, err := s.MessagePage(th.ID, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, full[:2]) {
		t.Errorf("MessagePage(before=3) = %+v, want %+v", before, full[:2])
	}
}

func TestNewIDFormat(t *testing.T) {
	id := newID("msg")
	if len(id) != len("msg_")+24 || !strings.HasPrefix(id, "msg_") {
		t.Fatalf("newID = %q", id)
	}
	if strings.Trim(id[4:], "0123456789abcdef") != "" {
		t.Fatalf("newID suffix not lowercase hex: %q", id)
	}
	if a, b := newID("x"), newID("x"); a == b {
		t.Fatal("newID repeated")
	}
}
