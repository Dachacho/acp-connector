package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOpenCodeSendForwardsImageFiles(t *testing.T) {
	const sessionID = "ses_img"
	eventCh := make(chan string, 8)

	var mu sync.Mutex
	var promptBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": sessionID}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+sessionID+"/message":
			ocWriteJSON(w, map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode prompt body: %v", err)
			}
			mu.Lock()
			promptBody = body
			mu.Unlock()
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
			eventCh <- ocSSE("session.execution.succeeded", sessionID, nil)
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("response writer is not a flusher")
				return
			}
			flusher.Flush()
			for {
				select {
				case ev := <-eventCh:
					if _, err := w.Write([]byte("data: " + ev + "\n\n")); err != nil {
						return
					}
					flusher.Flush()
				case <-r.Context().Done():
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL})
	defer p.Close()

	imageBytes := []byte("not-a-real-png-but-provider-does-not-decode")
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, imageBytes, 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}

	_, finalText, _, err := p.Send(context.Background(), SendParams{
		ThreadID: "thr_img",
		CWD:      t.TempDir(),
		Prompt:   "what is this?",
		Attachments: []ImageAttachment{{
			ID:       "att_1",
			Name:     "screenshot.png",
			MimeType: "image/png",
			Path:     path,
		}},
	}, func(StreamEvent) {})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if finalText != "" {
		t.Errorf("finalText = %q, want empty", finalText)
	}

	mu.Lock()
	got := promptBody
	mu.Unlock()
	if got["text"] != "what is this?" {
		t.Errorf("prompt text = %#v", got["text"])
	}
	files, ok := got["files"].([]any)
	if !ok || len(files) != 1 {
		t.Fatalf("prompt files = %#v, want one entry", got["files"])
	}
	file, _ := files[0].(map[string]any)
	wantURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imageBytes)
	if file["uri"] != wantURI {
		t.Errorf("file uri = %q, want %q", file["uri"], wantURI)
	}
	if file["name"] != "screenshot.png" {
		t.Errorf("file name = %#v", file["name"])
	}
}

func TestOpenCodeSendOmitsEmptyFiles(t *testing.T) {
	var mu sync.Mutex
	var promptBody map[string]any
	eventCh := make(chan string, 4)

	const sessionID = "ses_text"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": sessionID}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+sessionID+"/message":
			ocWriteJSON(w, map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode prompt body: %v", err)
			}
			mu.Lock()
			promptBody = body
			mu.Unlock()
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
			eventCh <- ocSSE("session.execution.succeeded", sessionID, nil)
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			for {
				select {
				case ev := <-eventCh:
					if _, err := w.Write([]byte("data: " + ev + "\n\n")); err != nil {
						return
					}
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				case <-r.Context().Done():
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL})
	defer p.Close()

	if _, _, _, err := p.Send(context.Background(), SendParams{
		ThreadID: "thr_text",
		CWD:      t.TempDir(),
		Prompt:   "hello",
	}, func(StreamEvent) {}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	mu.Lock()
	_, present := promptBody["files"]
	mu.Unlock()
	if present {
		t.Errorf("prompt body unexpectedly carried files: %#v", promptBody)
	}
}

func TestACPSendForwardsImageBlocks(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	imageBytes := []byte("acp-image-bytes")
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, imageBytes, 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}

	_, resultCh := startACPSend(prov, SendParams{
		ThreadID: "thr_img",
		CWD:      "/tmp/work",
		Prompt:   "look at this",
		Attachments: []ImageAttachment{{
			ID:       "att_1",
			Name:     "screenshot.png",
			MimeType: "image/png",
			Path:     path,
		}},
	})

	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/work", "")

	promptMsg := conn.next(t)
	if promptMsg.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", promptMsg.Method)
	}
	var promptParams struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
		} `json:"prompt"`
	}
	if err := json.Unmarshal(promptMsg.Params, &promptParams); err != nil {
		t.Fatalf("decode session/prompt params: %v", err)
	}
	if promptParams.SessionID != "sess-1" {
		t.Errorf("sessionId = %q", promptParams.SessionID)
	}
	if len(promptParams.Prompt) != 2 {
		t.Fatalf("prompt blocks = %#v, want text + image", promptParams.Prompt)
	}
	if promptParams.Prompt[0].Type != "text" || promptParams.Prompt[0].Text != "look at this" {
		t.Errorf("text block = %#v", promptParams.Prompt[0])
	}
	image := promptParams.Prompt[1]
	if image.Type != "image" || image.MimeType != "image/png" {
		t.Errorf("image block = %#v", image)
	}
	if image.Data != base64.StdEncoding.EncodeToString(imageBytes) {
		t.Errorf("image data = %q, want base64 of file bytes", image.Data)
	}

	conn.reply(promptMsg.ID, map[string]any{"stopReason": "end_turn"})
	res := waitACPResult(t, resultCh)
	if res.err != nil {
		t.Fatalf("Send: %v", res.err)
	}
	if strings.TrimSpace(res.text) != "" {
		t.Errorf("final text = %q, want empty", res.text)
	}
}
