package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func attachmentRow(threadID, id string) Attachment {
	return Attachment{
		ID:        id,
		Name:      "screenshot.png",
		MimeType:  "image/png",
		SizeBytes: 128,
		RelPath:   filepath.Join(threadID, id+".png"),
	}
}

func TestMessageAttachmentsMigrationAndHydration(t *testing.T) {
	s := newTestStore(t)

	var name string
	if err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'message_attachments'`).Scan(&name); err != nil {
		t.Fatalf("message_attachments table missing: %v", err)
	}

	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "attachments"})
	msg := mustAppendMessage(t, s, AppendMessageParams{
		ThreadID:    th.ID,
		Role:        RoleUser,
		Provider:    ProviderOpenCode,
		Model:       DefaultOpenCodeModel,
		Content:     "what is this?",
		Attachments: []Attachment{attachmentRow(th.ID, "att_1")},
	})
	if len(msg.Attachments) != 1 {
		t.Fatalf("AppendMessage attachments = %#v, want one", msg.Attachments)
	}
	if msg.Attachments[0].MessageID != msg.ID || msg.Attachments[0].ThreadID != th.ID {
		t.Errorf("attachment linkage = %#v", msg.Attachments[0])
	}
	if msg.Attachments[0].CreatedAt == 0 {
		t.Error("attachment CreatedAt was not populated")
	}

	messages, err := s.ListMessages(th.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages) != 1 || len(messages[0].Attachments) != 1 {
		t.Fatalf("hydrated messages = %#v", messages)
	}
	got := messages[0].Attachments[0]
	if got.ID != "att_1" || got.Name != "screenshot.png" || got.MimeType != "image/png" || got.RelPath == "" {
		t.Errorf("hydrated attachment = %#v", got)
	}

	one, err := s.GetAttachment(th.ID, "att_1")
	if err != nil {
		t.Fatalf("GetAttachment: %v", err)
	}
	if one.ID != got.ID || one.RelPath != got.RelPath {
		t.Errorf("GetAttachment = %#v, want %#v", one, got)
	}

	if _, err := s.GetAttachment("thr_other", "att_1"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetAttachment wrong thread error = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.GetAttachment(th.ID, "att_missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetAttachment missing error = %v, want sql.ErrNoRows", err)
	}
}

func TestDeleteThreadCascadesAttachments(t *testing.T) {
	s := newTestStore(t)

	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work", Title: "cascade"})
	mustAppendMessage(t, s, AppendMessageParams{
		ThreadID:    th.ID,
		Role:        RoleUser,
		Content:     "image only",
		Attachments: []Attachment{attachmentRow(th.ID, "att_cascade")},
	})

	if _, err := s.DeleteThreadTree(th.ID); err != nil {
		t.Fatalf("DeleteThreadTree: %v", err)
	}

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM message_attachments`).Scan(&count); err != nil {
		t.Fatalf("count attachments: %v", err)
	}
	if count != 0 {
		t.Errorf("message_attachments rows after delete = %d, want 0", count)
	}
	if _, err := s.GetAttachment(th.ID, "att_cascade"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetAttachment after delete error = %v, want sql.ErrNoRows", err)
	}
}
