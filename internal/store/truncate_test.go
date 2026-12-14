package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func TestTruncateMessagesFrom(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "Edit & resend"})
	other := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "Other"})

	before := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID:    th.ID,
		Role:        RoleUser,
		Content:     "first question",
		Attachments: []Attachment{attachmentRow(th.ID, "att_before")},
	})
	firstAnswer := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID: th.ID,
		Role:     RoleAssistant,
		Content:  "first answer",
	})
	target := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID:    th.ID,
		Role:        RoleUser,
		Content:     "edit me",
		Attachments: []Attachment{attachmentRow(th.ID, "att_keep")},
	})
	mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleAssistant, Content: "stale answer"})
	later := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID:    th.ID,
		Role:        RoleAssistant,
		Content:     "later question",
		Attachments: []Attachment{attachmentRow(th.ID, "att_later")},
	})
	mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleAssistant, Content: "later answer"})
	otherMsg := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID:    other.ID,
		Role:        RoleUser,
		Content:     "other thread question",
		Attachments: []Attachment{attachmentRow(other.ID, "att_other")},
	})

	if got, err := s.GetMessage(th.ID, target.ID); err != nil || got.ID != target.ID || len(got.Attachments) != 1 {
		t.Fatalf("GetMessage(target) = %+v/%v, want target with one attachment", got, err)
	}
	if _, err := s.GetMessage(other.ID, target.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetMessage(wrong thread) error = %v, want sql.ErrNoRows", err)
	}

	// Populate every session store and legacy cursor so truncation has to clear
	// both the provider table and the old columns on threads.
	if err := s.SetProviderSession(th.ID, ProviderOpenCode, "oc-session"); err != nil {
		t.Fatalf("SetProviderSession(opencode): %v", err)
	}
	if err := s.SetSyncedSeq(th.ID, ProviderOpenCode, 4); err != nil {
		t.Fatalf("SetSyncedSeq(opencode): %v", err)
	}
	if err := s.SetProviderSession(th.ID, ProviderACP, "acp-session"); err != nil {
		t.Fatalf("SetProviderSession(acp): %v", err)
	}
	if err := s.SetSyncedSeq(th.ID, ProviderACP, 3); err != nil {
		t.Fatalf("SetSyncedSeq(acp): %v", err)
	}
	if err := s.SetProviderSession(th.ID, ProviderCodex, "codex-session"); err != nil {
		t.Fatalf("SetProviderSession(codex): %v", err)
	}
	if err := s.SetSyncedSeq(th.ID, ProviderCodex, 2); err != nil {
		t.Fatalf("SetSyncedSeq(codex): %v", err)
	}
	if err := s.SetProviderSession(th.ID, "acp-claude", "claude-session"); err != nil {
		t.Fatalf("SetProviderSession(acp-claude): %v", err)
	}
	if err := s.SetSyncedSeq(th.ID, "acp-claude", 1); err != nil {
		t.Fatalf("SetSyncedSeq(acp-claude): %v", err)
	}
	if err := s.SetProviderSession(other.ID, ProviderOpenCode, "other-session"); err != nil {
		t.Fatalf("SetProviderSession(other): %v", err)
	}
	if _, err := s.db.Exec(`UPDATE threads SET updated_at = 1 WHERE id = ?`, th.ID); err != nil {
		t.Fatalf("reset updated_at: %v", err)
	}

	if _, _, err := s.TruncateMessagesFrom(th.ID, before.ID); !errors.Is(err, ErrNotLatestUser) {
		t.Fatalf("earlier edit: %v", err)
	}
	deleted, kept, err := s.TruncateMessagesFrom(th.ID, target.ID)
	if err != nil {
		t.Fatalf("TruncateMessagesFrom() error = %v", err)
	}
	if len(kept) != 1 || kept[0].ID != "att_keep" || kept[0].MessageID != target.ID {
		t.Fatalf("kept attachments = %+v, want only att_keep on target", kept)
	}
	if len(deleted) != 2 {
		t.Fatalf("deleted attachments = %+v, want att_keep and att_later", deleted)
	}
	deletedIDs := map[string]bool{}
	for _, att := range deleted {
		deletedIDs[att.ID] = true
	}
	if !deletedIDs["att_keep"] || !deletedIDs["att_later"] || deletedIDs["att_before"] {
		t.Errorf("deleted attachment ids = %v, want att_keep and att_later", deletedIDs)
	}

	messages, err := s.ListMessages(th.ID)
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	if len(messages) != 2 || messages[0].ID != before.ID || messages[1].ID != firstAnswer.ID {
		t.Fatalf("surviving messages = %+v, want only before/first answer", messages)
	}
	if len(messages[0].Attachments) != 1 || messages[0].Attachments[0].ID != "att_before" {
		t.Errorf("before message attachments = %+v, want att_before preserved", messages[0].Attachments)
	}
	if messages[1].Seq <= messages[0].Seq {
		t.Errorf("surviving seqs out of order: %d, %d", messages[0].Seq, messages[1].Seq)
	}

	if _, err := s.GetAttachment(th.ID, "att_keep"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetAttachment(att_keep) error = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.GetAttachment(th.ID, "att_later"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetAttachment(att_later) error = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.GetAttachment(th.ID, "att_before"); err != nil {
		t.Errorf("GetAttachment(att_before) error = %v, want preserved row", err)
	}

	otherMessages, err := s.ListMessages(other.ID)
	if err != nil {
		t.Fatalf("ListMessages(other) error = %v", err)
	}
	if len(otherMessages) != 1 || otherMessages[0].ID != otherMsg.ID || len(otherMessages[0].Attachments) != 1 {
		t.Fatalf("other thread transcript changed: %+v", otherMessages)
	}
	if sess, seq, err := s.GetProviderSession(other.ID, ProviderOpenCode); err != nil || sess != "other-session" || seq != 0 {
		t.Errorf("other thread session = %q/%d/%v, want other-session/0/nil", sess, seq, err)
	}

	for _, provider := range []string{ProviderOpenCode, ProviderACP, ProviderCodex, "acp-claude"} {
		sess, seq, err := s.GetProviderSession(th.ID, provider)
		if err != nil || sess != "" || seq != 0 {
			t.Errorf("GetProviderSession(%s) after truncate = %q/%d/%v, want empty/0/nil", provider, sess, seq, err)
		}
	}
	var dirtySessions int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM thread_sessions
		WHERE thread_id = ? AND (session_id IS NOT NULL OR synced_seq <> 0)`, th.ID).Scan(&dirtySessions); err != nil {
		t.Fatalf("count thread_sessions: %v", err)
	}
	if dirtySessions != 0 {
		t.Errorf("dirty thread_sessions rows = %d, want 0", dirtySessions)
	}
	var (
		ocSess    sql.NullString
		acpSess   sql.NullString
		codexSess sql.NullString
		ocSeq     int
		acpSeq    int
		codexSeq  int
		updatedAt int64
	)
	if err := s.db.QueryRow(`SELECT opencode_session_id, acp_session_id, codex_session_id,
		opencode_synced_seq, acp_synced_seq, codex_synced_seq, updated_at
		FROM threads WHERE id = ?`, th.ID).Scan(
		&ocSess, &acpSess, &codexSess, &ocSeq, &acpSeq, &codexSeq, &updatedAt); err != nil {
		t.Fatalf("query thread sessions: %v", err)
	}
	if ocSess.Valid || acpSess.Valid || codexSess.Valid {
		t.Errorf("legacy session columns = %+v/%+v/%+v, want NULL", ocSess, acpSess, codexSess)
	}
	if ocSeq != 0 || acpSeq != 0 || codexSeq != 0 {
		t.Errorf("legacy synced seqs = %d/%d/%d, want 0/0/0", ocSeq, acpSeq, codexSeq)
	}
	if updatedAt <= 1 {
		t.Errorf("updated_at = %d, want > 1", updatedAt)
	}

	handoff, err := s.BuildDeltaHandoff(th.ID, ProviderOpenCode, 0)
	if err != nil {
		t.Fatalf("BuildDeltaHandoff() error = %v", err)
	}
	for _, want := range []string{"first question", "first answer"} {
		if !strings.Contains(handoff, want) {
			t.Errorf("handoff missing %q: %q", want, handoff)
		}
	}
	for _, unwanted := range []string{"edit me", "stale answer", "later question"} {
		if strings.Contains(handoff, unwanted) {
			t.Errorf("handoff unexpectedly contains %q: %q", unwanted, handoff)
		}
	}
	if later.Seq <= target.Seq {
		t.Fatalf("test setup: later seq %d should exceed target seq %d", later.Seq, target.Seq)
	}
}

func TestTruncateMessagesFromRejectsNonUserAndMissing(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "Guards"})
	other := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "Other"})

	userMsg := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID:    th.ID,
		Role:        RoleUser,
		Content:     "keep me",
		Attachments: []Attachment{attachmentRow(th.ID, "att_guard")},
	})
	assistantMsg := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID: th.ID,
		Role:     RoleAssistant,
		Content:  "cannot edit me",
	})
	otherMsg := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID: other.ID,
		Role:     RoleUser,
		Content:  "other thread",
	})
	if err := s.SetProviderSession(th.ID, ProviderOpenCode, "keep-session"); err != nil {
		t.Fatalf("SetProviderSession: %v", err)
	}
	if err := s.SetSyncedSeq(th.ID, ProviderOpenCode, 2); err != nil {
		t.Fatalf("SetSyncedSeq: %v", err)
	}

	cases := []struct {
		name      string
		threadID  string
		messageID string
		want      error
	}{
		{name: "missing thread", threadID: "thr_missing", messageID: userMsg.ID, want: sql.ErrNoRows},
		{name: "missing message", threadID: th.ID, messageID: "msg_missing", want: sql.ErrNoRows},
		{name: "wrong thread", threadID: th.ID, messageID: otherMsg.ID, want: sql.ErrNoRows},
		{name: "assistant message", threadID: th.ID, messageID: assistantMsg.ID, want: ErrNotUserMessage},
		{name: "blank ids", threadID: "", messageID: "", want: sql.ErrNoRows},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deleted, kept, err := s.TruncateMessagesFrom(tc.threadID, tc.messageID)
			if !errors.Is(err, tc.want) {
				t.Fatalf("TruncateMessagesFrom() error = %v, want %v", err, tc.want)
			}
			if deleted != nil || kept != nil {
				t.Errorf("attachments on failure = %v/%v, want nil", deleted, kept)
			}
		})
	}

	messages, err := s.ListMessages(th.ID)
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	if len(messages) != 2 || messages[0].ID != userMsg.ID || messages[1].ID != assistantMsg.ID {
		t.Fatalf("transcript mutated by rejected edits: %+v", messages)
	}
	if sess, seq, err := s.GetProviderSession(th.ID, ProviderOpenCode); err != nil || sess != "keep-session" || seq != 2 {
		t.Errorf("session mutated by rejected edits: %q/%d/%v", sess, seq, err)
	}
	if _, err := s.GetAttachment(th.ID, "att_guard"); err != nil {
		t.Errorf("attachment mutated by rejected edits: %v", err)
	}
}

func TestTruncateMessagesFromFirstMessageLeavesEmptyTranscript(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "First"})
	first := mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: "first"})
	mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleAssistant, Content: "answer"})

	deleted, kept, err := s.TruncateMessagesFrom(th.ID, first.ID)
	if err != nil {
		t.Fatalf("TruncateMessagesFrom() error = %v", err)
	}
	if len(deleted) != 0 || len(kept) != 0 {
		t.Errorf("attachments = %v/%v, want empty", deleted, kept)
	}
	messages, err := s.ListMessages(th.ID)
	if err != nil || len(messages) != 0 {
		t.Fatalf("messages = %+v/%v, want empty", messages, err)
	}
	handoff, err := s.BuildDeltaHandoff(th.ID, ProviderOpenCode, 0)
	if err != nil || handoff != "" {
		t.Fatalf("BuildDeltaHandoff() = %q/%v, want empty/nil", handoff, err)
	}
}
