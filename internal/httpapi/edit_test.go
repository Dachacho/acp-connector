package httpapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

type editMessageResponse struct {
	Message store.Message `json:"message"`
	Status  string        `json:"status"`
	Title   string        `json:"title"`
}

func TestEditAndResendTruncatesAndSeedsFreshSession(t *testing.T) {
	env := newTestEnv(t, "")

	editSent := make(chan provider.SendParams, 1)
	var mu sync.Mutex
	turn := 0
	env.opencode.setSend(func(_ context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		mu.Lock()
		turn++
		n := turn
		mu.Unlock()
		switch n {
		case 1:
			emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "first reply"})
			return "session-1", "first reply", []string{"first tool"}, nil
		case 2:
			emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "second reply"})
			return "session-2", "second reply", []string{"second tool"}, nil
		default:
			editSent <- p
			emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "edited reply"})
			return "session-3", "edited reply", []string{"edited tool"}, nil
		}
	})

	thread := env.createThread(t, map[string]any{
		"title":    "Edit test",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	for _, content := range []string{"first question", "obsolete question"} {
		resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
			"content": content,
		}, "")
		if resp.StatusCode != http.StatusAccepted {
			payload, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("send %q status = %d: %s", content, resp.StatusCode, payload)
		}
		resp.Body.Close()
		readUntil(t, scanner, isDone)
	}

	messages, err := env.store.ListMessages(thread.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var target *store.Message
	for i := range messages {
		if messages[i].Role == store.RoleUser && messages[i].Content == "obsolete question" {
			target = &messages[i]
		}
	}
	if target == nil {
		t.Fatalf("second user message missing from %+v", messages)
	}

	respOld := env.do(t, "POST", "/api/threads/"+thread.ID+"/messages/"+messages[0].ID+"/edit", map[string]any{"content": "old"}, "")
	respOld.Body.Close()
	if respOld.StatusCode != 409 {
		t.Fatalf("earlier edit: %d", respOld.StatusCode)
	}

	// Seed other provider sessions so the edit must clear every provider, not
	// just the one handling the new turn.
	if err := env.store.SetProviderSession(thread.ID, store.ProviderACP, "acp-old"); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetSyncedSeq(thread.ID, store.ProviderACP, 3); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetProviderSession(thread.ID, store.ProviderCodex, "codex-old"); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetSyncedSeq(thread.ID, store.ProviderCodex, 3); err != nil {
		t.Fatal(err)
	}

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages/"+target.ID+"/edit", map[string]any{
		"content": "edited second question",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("edit status = %d: %s", resp.StatusCode, payload)
	}
	out := decodeResponse[editMessageResponse](t, resp)
	if out.Status != "running" || out.Message.ID == "" {
		t.Fatalf("edit response = %+v", out)
	}
	if out.Message.Content != "edited second question" || out.Message.Role != store.RoleUser {
		t.Errorf("edit response message = %+v", out.Message)
	}
	if out.Message.Seq != target.Seq {
		t.Errorf("edited message seq = %d, want %d after truncating from target", out.Message.Seq, target.Seq)
	}

	events := readUntil(t, scanner, isDone)
	var sawSnapshot, sawUserMessage bool
	for _, event := range events {
		switch event.Type {
		case provider.EventSnapshotRequired:
			sawSnapshot = true
		case provider.EventUserMessage:
			if event.ToolID == out.Message.ID && event.Text == "edited second question" {
				sawUserMessage = true
			}
		}
	}
	if !sawSnapshot {
		t.Errorf("edit SSE stream missing snapshot_required: %+v", events)
	}
	if !sawUserMessage {
		t.Errorf("edit SSE stream missing new user_message: %+v", events)
	}

	var call provider.SendParams
	select {
	case call = <-editSent:
	case <-time.After(5 * time.Second):
		t.Fatal("edited provider Send was never called")
	}
	if call.SessionID != "" {
		t.Errorf("edited turn SessionID = %q, want empty for a fresh session", call.SessionID)
	}
	if !strings.HasPrefix(call.Prompt, "<context_handoff>") {
		t.Fatalf("edited prompt missing context handoff:\n%s", call.Prompt)
	}
	for _, want := range []string{"first question", "first reply", "first tool"} {
		if !strings.Contains(call.Prompt, want) {
			t.Errorf("edited handoff missing prior context %q:\n%s", want, call.Prompt)
		}
	}
	if strings.Contains(call.Prompt, "obsolete question") || strings.Contains(call.Prompt, "second reply") || strings.Contains(call.Prompt, "second tool") {
		t.Errorf("edited handoff leaked truncated context:\n%s", call.Prompt)
	}
	if !strings.HasSuffix(call.Prompt, "edited second question") {
		t.Errorf("edited prompt does not end with the edited text:\n%s", call.Prompt)
	}

	after, err := env.store.ListMessages(thread.ID)
	if err != nil {
		t.Fatalf("ListMessages after edit: %v", err)
	}
	contents := make([]string, 0, len(after))
	for _, msg := range after {
		contents = append(contents, msg.Role+":"+msg.Content)
	}
	wantContents := []string{
		"user:first question",
		"assistant:first reply",
		"tool_summary:first tool",
		"user:edited second question",
		"assistant:edited reply",
		"tool_summary:edited tool",
	}
	if strings.Join(contents, "|") != strings.Join(wantContents, "|") {
		t.Fatalf("transcript after edit = %v, want %v", contents, wantContents)
	}

	for _, providerName := range []string{store.ProviderACP, store.ProviderCodex} {
		sess, seq, err := env.store.GetProviderSession(thread.ID, providerName)
		if err != nil || sess != "" || seq != 0 {
			t.Errorf("GetProviderSession(%s) after edit = %q/%d/%v, want empty/0/nil", providerName, sess, seq, err)
		}
	}
	if sess, _, err := env.store.GetProviderSession(thread.ID, store.ProviderOpenCode); err != nil || sess != "session-3" {
		t.Errorf("opencode session after edit = %q/%v, want session-3/nil", sess, err)
	}
}

func TestEditRejectsRunningTurnWithConflict(t *testing.T) {
	env := newTestEnv(t, "")
	started := make(chan struct{})
	release := make(chan struct{})
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		return p.ThreadID, "done", nil, nil
	})
	t.Cleanup(func() { releaseOnce(t, release) })

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "running prompt",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send status = %d, want 202", resp.StatusCode)
	}
	out := decodeResponse[sendMessageResponse](t, resp)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("turn never started")
	}

	editResp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages/"+out.Message.ID+"/edit", map[string]any{
		"content": "edited while running",
	}, "")
	body, _ := io.ReadAll(editResp.Body)
	editResp.Body.Close()
	if editResp.StatusCode != http.StatusConflict {
		t.Fatalf("edit while running status = %d, want 409: %s", editResp.StatusCode, body)
	}
	messages, err := env.store.ListMessages(thread.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages) != 1 || messages[0].Content != "running prompt" {
		t.Fatalf("transcript changed on rejected edit: %+v", messages)
	}
}

func TestEditRejectsNonUserMissingAndEmptyContent(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	userMsg, err := env.store.AppendMessage(store.AppendMessageParams{
		ThreadID: thread.ID, Role: store.RoleUser, Content: "keep this",
	})
	if err != nil {
		t.Fatal(err)
	}
	assistantMsg, err := env.store.AppendMessage(store.AppendMessageParams{
		ThreadID: thread.ID, Role: store.RoleAssistant, Content: "assistant reply",
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		path   string
		body   map[string]any
		status int
	}{
		{
			name:   "assistant message",
			path:   "/api/threads/" + thread.ID + "/messages/" + assistantMsg.ID + "/edit",
			body:   map[string]any{"content": "cannot edit"},
			status: http.StatusBadRequest,
		},
		{
			name:   "missing message",
			path:   "/api/threads/" + thread.ID + "/messages/msg_missing/edit",
			body:   map[string]any{"content": "nope"},
			status: http.StatusNotFound,
		},
		{
			name:   "missing thread",
			path:   "/api/threads/thr_missing/messages/" + userMsg.ID + "/edit",
			body:   map[string]any{"content": "nope"},
			status: http.StatusNotFound,
		},
		{
			name:   "empty content without attachments",
			path:   "/api/threads/" + thread.ID + "/messages/" + userMsg.ID + "/edit",
			body:   map[string]any{"content": "   "},
			status: http.StatusBadRequest,
		},
		{
			name:   "unknown provider",
			path:   "/api/threads/" + thread.ID + "/messages/" + userMsg.ID + "/edit",
			body:   map[string]any{"content": "valid", "provider": "bogus"},
			status: http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := env.do(t, http.MethodPost, tc.path, tc.body, "")
			payload, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, tc.status, payload)
			}
		})
	}

	messages, err := env.store.ListMessages(thread.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages) != 2 || messages[0].ID != userMsg.ID || messages[1].ID != assistantMsg.ID {
		t.Fatalf("transcript changed after rejected edits: %+v", messages)
	}
	if len(env.opencode.calls) != 0 {
		t.Errorf("provider was called %d times, want 0", len(env.opencode.calls))
	}
}

func TestEditCleansRemovedAttachmentFilesAndPreservesTarget(t *testing.T) {
	env := newTestEnv(t, "")
	env.opencode.setSend(func(_ context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		return p.ThreadID + "-session", "ok", nil, nil
	})
	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})

	// Seed three user messages directly so each attachment's fate is explicit:
	// att_before survives, att_target is preserved on the edited message, and
	// att_later is deleted with its truncated message.
	makeFile := func(id string) store.Attachment {
		att := store.Attachment{
			ID:        id,
			Name:      "screenshot.png",
			MimeType:  "image/png",
			SizeBytes: 128,
			RelPath:   filepath.Join(thread.ID, id+".png"),
		}
		full := filepath.Join(env.server.attachmentsDir, att.RelPath)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, pngData(16), 0o600); err != nil {
			t.Fatal(err)
		}
		return att
	}

	beforeAtt := makeFile("att_before")
	if _, err := env.store.AppendMessage(store.AppendMessageParams{
		ThreadID: thread.ID, Role: store.RoleUser, Content: "first", Attachments: []store.Attachment{beforeAtt},
	}); err != nil {
		t.Fatal(err)
	}
	targetAtt := makeFile("att_target")
	targetMsg, err := env.store.AppendMessage(store.AppendMessageParams{
		ThreadID: thread.ID, Role: store.RoleUser, Content: "second", Attachments: []store.Attachment{targetAtt},
	})
	if err != nil {
		t.Fatal(err)
	}
	laterAtt := makeFile("att_later")
	if _, err := env.store.AppendMessage(store.AppendMessageParams{
		ThreadID: thread.ID, Role: store.RoleAssistant, Content: "third", Attachments: []store.Attachment{laterAtt},
	}); err != nil {
		t.Fatal(err)
	}

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages/"+targetMsg.ID+"/edit", map[string]any{
		"content": "second edited",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("edit status = %d: %s", resp.StatusCode, payload)
	}
	out := decodeResponse[editMessageResponse](t, resp)
	if len(out.Message.Attachments) != 1 || out.Message.Attachments[0].ID != "att_target" {
		t.Fatalf("edited attachments = %+v, want preserved att_target", out.Message.Attachments)
	}

	exists := func(att store.Attachment) bool {
		_, err := os.Stat(filepath.Join(env.server.attachmentsDir, att.RelPath))
		return err == nil
	}
	if !exists(beforeAtt) {
		t.Error("earlier attachment file was deleted")
	}
	if !exists(targetAtt) {
		t.Error("preserved target attachment file was deleted")
	}
	if exists(laterAtt) {
		t.Error("truncated message attachment file was not deleted")
	}
	if _, err := env.store.GetAttachment(thread.ID, "att_target"); err != nil {
		t.Errorf("preserved target attachment row missing: %v", err)
	}
	if _, err := env.store.GetAttachment(thread.ID, "att_later"); err == nil {
		t.Error("truncated attachment row still exists")
	}
}

func TestEditReplacesAttachmentsAndRemovesOldFiles(t *testing.T) {
	env := newTestEnv(t, "")
	env.opencode.setSend(func(_ context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		return p.ThreadID + "-session", "ok", nil, nil
	})
	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	initial := pngData(24)
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":     "look at this",
		"attachments": []map[string]any{attachmentBody("old.png", "image/png", initial)},
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	sent := decodeResponse[sendMessageResponse](t, resp)
	readUntil(t, scanner, isDone)
	oldAtt := sent.Message.Attachments[0]
	oldPath := filepath.Join(env.server.attachmentsDir, fmt.Sprintf("%s/%s.png", thread.ID, oldAtt.ID))
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("old attachment file missing: %v", err)
	}

	replacement := pngData(32)
	editResp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages/"+sent.Message.ID+"/edit", map[string]any{
		"content":     "new image instead",
		"attachments": []map[string]any{attachmentBody("new.png", "image/png", replacement)},
	}, "")
	if editResp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(editResp.Body)
		editResp.Body.Close()
		t.Fatalf("edit status = %d: %s", editResp.StatusCode, payload)
	}
	out := decodeResponse[editMessageResponse](t, editResp)
	if len(out.Message.Attachments) != 1 || out.Message.Attachments[0].ID == oldAtt.ID {
		t.Fatalf("edited attachments = %+v, want a fresh attachment", out.Message.Attachments)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("old target attachment file still exists after replacement: %v", err)
	}
	newAtt := out.Message.Attachments[0]
	newPath := filepath.Join(env.server.attachmentsDir, fmt.Sprintf("%s/%s.png", thread.ID, newAtt.ID))
	if _, err := os.Stat(newPath); err != nil {
		t.Errorf("new attachment file missing: %v", err)
	}
	if _, err := env.store.GetAttachment(thread.ID, oldAtt.ID); err == nil {
		t.Error("old attachment row still exists after replacement")
	}
	if _, err := env.store.GetAttachment(thread.ID, newAtt.ID); err != nil {
		t.Errorf("new attachment row missing: %v", err)
	}
}

func TestEditWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		revert bool
		status int
		want   string
	}{
		{"restore", true, 202, "before"}, {"keep", false, 202, "agent"}, {"dirty", true, 409, "manual"}, {"expired", true, 409, "agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newTestGitRepo(t)
			e := newTestEnv(t, "")
			th := checkpointThread(t, e, repo)
			writeCheckpointFile(t, repo, "README.md", "before")
			e.opencode.setSend(func(context.Context, provider.SendParams, func(provider.StreamEvent)) (string, string, []string, error) {
				return "first", "reply", nil, os.WriteFile(filepath.Join(repo, "README.md"), []byte("agent"), 0644)
			})
			c := checkpointSend(t, e, th)
			before, err := e.store.ListMessages(th.ID)
			if err != nil || len(before) < 2 {
				t.Fatalf("initial messages: %v %v", before, err)
			}
			if tc.name == "dirty" {
				writeCheckpointFile(t, repo, "README.md", "manual")
			}
			if tc.name == "expired" {
				c.ID = "expired"
			}
			e.opencode.setSend(func(context.Context, provider.SendParams, func(provider.StreamEvent)) (string, string, []string, error) {
				return "next", "edited reply", nil, nil
			})
			resp := e.do(t, "POST", "/api/threads/"+th.ID+"/messages/"+before[0].ID+"/edit", map[string]any{"content": "edited", "revert": tc.revert, "checkpoint_id": c.ID}, "")
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			checkFile(t, repo, "README.md", tc.want)
			after, err := e.store.ListMessages(th.ID)
			if err != nil || len(after) == 0 {
				t.Fatalf("messages: %v %v", after, err)
			}
			if tc.status == 409 {
				if !reflect.DeepEqual(before, after) {
					t.Fatalf("changed transcript: %v", after)
				}
			} else if after[0].Content != "edited" {
				t.Fatalf("unexpected transcript: %v", after)
			}
		})
	}
}
