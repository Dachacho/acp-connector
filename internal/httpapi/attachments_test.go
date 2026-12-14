package httpapi

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

var pngHeader = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

func pngData(extra int) []byte {
	data := make([]byte, len(pngHeader)+extra)
	copy(data, pngHeader)
	return data
}

func attachmentBody(name, mimeType string, data []byte) map[string]any {
	return map[string]any{
		"name":     name,
		"mimeType": mimeType,
		"data":     base64.StdEncoding.EncodeToString(data),
	}
}

type sendMessageResponse struct {
	Message store.Message         `json:"message"`
	Status  string                `json:"status"`
	Queued  bool                  `json:"queued"`
	Item    provider.QueuedPrompt `json:"item"`
}

func TestAttachmentUploadServeAndReload(t *testing.T) {
	env := newTestEnv(t, "")
	sent := make(chan provider.SendParams, 1)
	env.opencode.setSend(func(_ context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		sent <- p
		return p.ThreadID, "ok", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	data := pngData(64)
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":     "",
		"attachments": []map[string]any{attachmentBody("screenshot.png", "image/png", data)},
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	out := decodeResponse[sendMessageResponse](t, resp)
	if len(out.Message.Attachments) != 1 {
		t.Fatalf("message attachments = %#v, want one", out.Message.Attachments)
	}
	att := out.Message.Attachments[0]
	if att.ID == "" || att.Name != "screenshot.png" || att.MimeType != "image/png" {
		t.Errorf("attachment = %#v", att)
	}
	wantURL := "/api/threads/" + thread.ID + "/attachments/" + att.ID
	if att.URL != wantURL {
		t.Errorf("attachment URL = %q, want %q", att.URL, wantURL)
	}

	// The provider receives a disk path and the image-only fallback prompt.
	var call provider.SendParams
	select {
	case call = <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("provider Send was never called")
	}
	if len(call.Attachments) != 1 {
		t.Fatalf("provider attachments = %#v, want one", call.Attachments)
	}
	if call.Prompt != attachmentPromptFallback {
		t.Errorf("provider prompt = %q, want %q", call.Prompt, attachmentPromptFallback)
	}
	onDisk, err := os.ReadFile(call.Attachments[0].Path)
	if err != nil {
		t.Fatalf("read stored attachment: %v", err)
	}
	if string(onDisk) != string(data) {
		t.Error("stored attachment bytes differ from upload")
	}

	// Serve the file with safe headers.
	getResp, err := http.Get(env.ts.URL + att.URL)
	if err != nil {
		t.Fatalf("GET attachment: %v", err)
	}
	body, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET attachment status = %d", getResp.StatusCode)
	}
	if string(body) != string(data) {
		t.Error("served attachment bytes differ from upload")
	}
	if got := getResp.Header.Get("Content-Type"); got != "image/png" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := getResp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
	if got := getResp.Header.Get("Cache-Control"); got != "private, max-age=3600" {
		t.Errorf("Cache-Control = %q", got)
	}

	// Reloading the thread hydrates the thumbnails and their URL.
	detailResp := env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, "")
	detail := decodeResponse[struct {
		Messages []store.Message `json:"messages"`
	}](t, detailResp)
	var userMsg *store.Message
	for i := range detail.Messages {
		if detail.Messages[i].Role == store.RoleUser {
			userMsg = &detail.Messages[i]
		}
	}
	if userMsg == nil || len(userMsg.Attachments) != 1 {
		t.Fatalf("reloaded messages = %#v", detail.Messages)
	}
	if userMsg.Attachments[0].URL != wantURL {
		t.Errorf("reloaded attachment URL = %q, want %q", userMsg.Attachments[0].URL, wantURL)
	}
}

func TestAttachmentUploadRejectsInvalidPayloads(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})

	five := make([]map[string]any, 5)
	for i := range five {
		five[i] = attachmentBody("image.png", "image/png", pngData(8))
	}
	oversized := append(pngHeader, make([]byte, maxAttachmentBytes)...)

	tests := []struct {
		name        string
		attachments []map[string]any
	}{
		{"non-image bytes", []map[string]any{attachmentBody("a.png", "image/png", []byte("hello world"))}},
		{"spoofed mime", []map[string]any{attachmentBody("a.jpg", "image/jpeg", pngData(8))}},
		{"unsupported mime", []map[string]any{attachmentBody("a.bmp", "image/bmp", pngData(8))}},
		{"too many", five},
		{"oversized", []map[string]any{attachmentBody("big.png", "image/png", oversized)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
				"content":     "hello",
				"attachments": tc.attachments,
			}, "")
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", resp.StatusCode, body)
			}
		})
	}

	// No rejected upload may leave bytes behind.
	messages, err := env.store.ListMessages(thread.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages) != 0 {
		t.Errorf("messages after rejected uploads = %d, want 0", len(messages))
	}
}

func TestDeleteThreadRemovesAttachmentFiles(t *testing.T) {
	env := newTestEnv(t, "")
	sendDone := make(chan struct{})
	env.opencode.setSend(func(_ context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		close(sendDone)
		return p.ThreadID, "", nil, nil
	})
	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":     "look",
		"attachments": []map[string]any{attachmentBody("shot.png", "image/png", pngData(32))},
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	out := decodeResponse[sendMessageResponse](t, resp)
	url := out.Message.Attachments[0].URL
	select {
	case <-sendDone:
	case <-time.After(5 * time.Second):
		t.Fatal("turn never finished")
	}

	dir, err := env.server.attachmentsPath(thread.ID)
	if err != nil {
		t.Fatalf("attachmentsPath: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("attachment directory missing before delete: %v", err)
	}

	delResp := env.do(t, http.MethodDelete, "/api/threads/"+thread.ID, nil, "")
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", delResp.StatusCode)
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("attachment directory still exists after delete: %v", err)
	}
	getResp, err := http.Get(env.ts.URL + url)
	if err != nil {
		t.Fatalf("GET deleted attachment: %v", err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusNotFound {
		t.Errorf("GET deleted attachment status = %d, want 404", getResp.StatusCode)
	}
}

func TestQueuedMessageWithAttachmentDispatches(t *testing.T) {
	env := newTestEnv(t, "")
	started := make(chan struct{})
	release := make(chan struct{})
	second := make(chan provider.SendParams, 1)

	var mu sync.Mutex
	calls := 0
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return p.ThreadID, "", nil, ctx.Err()
			}
		} else {
			second <- p
		}
		return p.ThreadID, "ok", nil, nil
	})
	t.Cleanup(func() { releaseOnce(t, release) })

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first send = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first turn never started")
	}

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":     "",
		"attachments": []map[string]any{attachmentBody("queued.png", "image/png", pngData(16))},
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("queued send = %d: %s", resp.StatusCode, payload)
	}
	out := decodeResponse[sendMessageResponse](t, resp)
	if !out.Queued || len(out.Item.Attachments) != 1 {
		t.Fatalf("queued response = %#v", out)
	}
	if out.Item.Attachments[0].URL == "" {
		t.Error("queued attachment has no URL")
	}
	// Queued thumbnails are serveable before the message is persisted.
	attResp, err := http.Get(env.ts.URL + out.Item.Attachments[0].URL)
	if err != nil {
		t.Fatalf("GET queued attachment: %v", err)
	}
	attResp.Body.Close()
	if attResp.StatusCode != http.StatusOK {
		t.Errorf("GET queued attachment status = %d, want 200", attResp.StatusCode)
	}

	releaseOnce(t, release)
	select {
	case call := <-second:
		if len(call.Attachments) != 1 {
			t.Fatalf("dispatched attachments = %#v, want one", call.Attachments)
		}
		if call.Prompt != attachmentPromptFallback {
			t.Errorf("dispatched prompt = %q, want %q", call.Prompt, attachmentPromptFallback)
		}
		if _, err := os.Stat(call.Attachments[0].Path); err != nil {
			t.Errorf("dispatched attachment file missing: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued attachment was never dispatched")
	}
}

func TestRemovingQueuedItemDeletesAttachmentFiles(t *testing.T) {
	env := newTestEnv(t, "")
	started := make(chan struct{})
	release := make(chan struct{})

	var mu sync.Mutex
	calls := 0
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return p.ThreadID, "", nil, ctx.Err()
			}
		}
		return p.ThreadID, "ok", nil, nil
	})
	t.Cleanup(func() { releaseOnce(t, release) })

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "first"}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first send = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first turn never started")
	}

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":     "queued",
		"attachments": []map[string]any{attachmentBody("dropme.png", "image/png", pngData(16))},
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("queued send = %d, want 202", resp.StatusCode)
	}
	out := decodeResponse[sendMessageResponse](t, resp)
	if !out.Queued {
		t.Fatalf("expected queued response, got %#v", out)
	}

	state, err := env.server.queueState(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Items) != 1 || len(state.Items[0].Attachments) != 1 {
		t.Fatalf("queue state = %#v", state)
	}
	relPath := state.Items[0].Attachments[0].RelPath
	fullPath := filepath.Join(env.server.attachmentsDir, relPath)
	if _, err := os.Stat(fullPath); err != nil {
		t.Fatalf("queued attachment file missing before removal: %v", err)
	}

	delResp := env.do(t, http.MethodDelete, "/api/threads/"+thread.ID+"/queue/"+state.Items[0].ID, nil, "")
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("delete queue item status = %d, want 200", delResp.StatusCode)
	}
	if _, err := os.Stat(fullPath); !os.IsNotExist(err) {
		t.Errorf("queued attachment file still exists after removal: %v", err)
	}
}

func releaseOnce(t *testing.T, ch chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func TestPartialUploadCleanup(t *testing.T) {
	s := &Server{attachmentsDir: t.TempDir()}
	_, err := s.persistAttachments("thread1", []attachmentInput{{Name: "a.png", MimeType: "image/png", Data: base64.StdEncoding.EncodeToString(pngData(8))}, {Name: "bad.png"}})
	if err == nil {
		t.Fatal("expected rejection")
	}
	files, e := os.ReadDir(filepath.Join(s.attachmentsDir, "thread1"))
	if e != nil {
		t.Fatal(e)
	}
	if len(files) > 0 {
		t.Fatalf("%d orphan files", len(files))
	}
}
