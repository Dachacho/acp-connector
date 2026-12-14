package store

import "testing"

func TestConsumeQueueWithMessage(t *testing.T) {
	s := newTestStore(t)
	id := mustCreateThread(t, s, CreateThreadParams{CWD: t.TempDir()}).ID
	if err := s.Enqueue(id, QueuedPrompt{ID: "q", Content: "test"}); err != nil {
		t.Fatal(err)
	}
	p := AppendMessageParams{ThreadID: id, Role: RoleUser, Content: "test", QueueID: "q", Attachments: []Attachment{{ID: "duplicate"}, {ID: "duplicate"}}}
	if _, err := s.AppendMessage(p); err == nil {
		t.Fatal("expected attachment constraint error")
	}
	if items, err := s.ListQueue(id); err != nil || len(items) != 1 {
		t.Fatalf("failed append lost prompt: %v %v", items, err)
	}
	p.Attachments = nil
	mustAppendMessage(t, s, p)
	if _, err := s.AppendMessage(p); err == nil {
		t.Fatal("consumed prompt twice")
	}
	if msgs, err := s.ListMessages(id); err != nil || len(msgs) != 1 {
		t.Fatalf("transcript: %v %v", msgs, err)
	}
}
