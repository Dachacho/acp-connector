package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func ocWriteJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func ocSSE(typ, sessionID string, data map[string]any) string {
	if data == nil {
		data = map[string]any{}
	}
	data["sessionID"] = sessionID
	raw, _ := json.Marshal(map[string]any{"type": typ, "data": data})
	return string(raw)
}

func ocRequireAuth(t *testing.T, w http.ResponseWriter, r *http.Request, password string) bool {
	t.Helper()
	user, pass, ok := r.BasicAuth()
	if !ok || user != "opencode" || pass != password {
		t.Errorf("request %s %s missing/wrong basic auth", r.Method, r.URL.Path)
		http.Error(w, `{"_tag":"UnauthorizedError","message":"Authentication required"}`, http.StatusUnauthorized)
		return false
	}
	return true
}

func TestOpenCodeSendCreatesSessionStreamsAndCompletes(t *testing.T) {
	const (
		password  = "s3cret"
		sessionID = "ses_test"
	)
	eventCh := make(chan string, 32)

	var mu sync.Mutex
	var sessionBody map[string]any
	var modelBody map[string]any
	var promptBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode session body: %v", err)
			}
			mu.Lock()
			sessionBody = body
			mu.Unlock()
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": sessionID}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/model":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode model body: %v", err)
			}
			mu.Lock()
			modelBody = body
			mu.Unlock()
			w.WriteHeader(http.StatusOK) // empty 200 per protocol
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode prompt body: %v", err)
			}
			mu.Lock()
			promptBody = body
			mu.Unlock()
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
			for _, ev := range []string{
				ocSSE("session.text.delta", sessionID, map[string]any{
					"assistantMessageID": "msg_a", "ordinal": 0, "delta": "PO",
				}),
				ocSSE("session.text.delta", sessionID, map[string]any{
					"assistantMessageID": "msg_a", "ordinal": 0, "delta": "NG",
				}),
				ocSSE("session.tool.called", sessionID, map[string]any{
					"id": "call_1", "input": map[string]any{"command": "echo hi"},
				}),
				ocSSE("session.tool.success", sessionID, map[string]any{
					"id":      "call_1",
					"content": []map[string]any{{"type": "text", "text": "ok"}},
				}),
				ocSSE("session.text.ended", sessionID, map[string]any{
					"assistantMessageID": "msg_a", "ordinal": 0, "text": "PONG",
				}),
				ocSSE("session.execution.succeeded", sessionID, nil),
			} {
				eventCh <- ev
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			if got := r.Header.Get("Accept"); !strings.Contains(got, "text/event-stream") {
				t.Errorf("event stream Accept = %q", got)
			}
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
					if _, err := fmt.Fprintf(w, "data: %s\n\n", ev); err != nil {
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

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	defer p.Close()

	cwd := t.TempDir()
	var events []StreamEvent
	var eventsMu sync.Mutex
	emit := func(ev StreamEvent) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	session, finalText, summaries, err := p.Send(context.Background(), SendParams{
		ThreadID: "thr_1",
		CWD:      cwd,
		Model:    "opencode-go/deepseek-v4.1-flash",
		Prompt:   "Say hi",
	}, emit)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if session != sessionID {
		t.Fatalf("sessionID = %q, want %q", session, sessionID)
	}
	if finalText != "PONG" {
		t.Fatalf("finalText = %q, want %q", finalText, "PONG")
	}
	if len(summaries) != 1 || !strings.Contains(summaries[0], "echo hi") {
		t.Fatalf("toolSummaries = %#v, want one summary containing command", summaries)
	}

	mu.Lock()
	gotSession, gotModel, gotPrompt := sessionBody, modelBody, promptBody
	mu.Unlock()

	if gotSession["title"] != "acp-connector" {
		t.Errorf("session title = %#v", gotSession["title"])
	}
	loc, _ := gotSession["location"].(map[string]any)
	if loc["directory"] != cwd {
		t.Errorf("session location.directory = %#v, want %q", loc["directory"], cwd)
	}

	model, _ := gotModel["model"].(map[string]any)
	if model["providerID"] != "opencode-go" || model["id"] != "deepseek-v4.1-flash" {
		t.Errorf("model body = %#v", gotModel)
	}
	if gotPrompt["text"] != "Say hi" {
		t.Errorf("prompt body = %#v", gotPrompt)
	}

	var sawDelta, sawToolStart, sawToolEnd bool
	for _, ev := range events {
		switch ev.Type {
		case EventTextDelta:
			if ev.Text == "PO" || ev.Text == "NG" {
				sawDelta = true
			}
		case EventToolStart:
			if ev.ToolID == "call_1" {
				sawToolStart = true
			}
		case EventToolEnd:
			if ev.ToolID == "call_1" && ev.Status == "completed" {
				sawToolEnd = true
			}
		}
	}
	if !sawDelta || !sawToolStart || !sawToolEnd {
		t.Fatalf("events missing pieces: delta=%v toolStart=%v toolEnd=%v (%#v)", sawDelta, sawToolStart, sawToolEnd, events)
	}
}

func TestOpenCodeCancelInterruptsSession(t *testing.T) {
	const password = "pw"
	var mu sync.Mutex
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_x/interrupt" {
			mu.Lock()
			called = true
			mu.Unlock()
			ocWriteJSON(w, map[string]any{"interrupted": true})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	defer p.Close()

	if err := p.Cancel(context.Background(), "ses_x"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	mu.Lock()
	got := called
	mu.Unlock()
	if !got {
		t.Fatal("interrupt endpoint was not called")
	}
}

func TestOpenCodeSendCancelsOnContextDone(t *testing.T) {
	const password = "pw"
	var promptOnce, interruptOnce sync.Once
	prompted := make(chan struct{})
	interrupted := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_ctx/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_1"}})
			promptOnce.Do(func() { close(prompted) })
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_ctx/interrupt":
			ocWriteJSON(w, map[string]any{"interrupted": true})
			interruptOnce.Do(func() { close(interrupted) })
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	defer p.Close()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, _, err := p.Send(ctx, SendParams{
			SessionID: "ses_ctx",
			CWD:       t.TempDir(),
			Prompt:    "hang",
		}, func(StreamEvent) {})
		errCh <- err
	}()

	select {
	case <-prompted:
	case <-time.After(5 * time.Second):
		t.Fatal("prompt was never posted")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Send error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send did not return after cancel")
	}

	select {
	case <-interrupted:
	case <-time.After(5 * time.Second):
		t.Fatal("interrupt was not called on context cancellation")
	}
}

func TestOpenCodeModelsFromProviderAndFallback(t *testing.T) {
	const password = "pw"
	cwd := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch r.URL.Path {
		case "/api/provider":
			ocWriteJSON(w, map[string]any{
				"data": []map[string]any{{
					"id":   "opencode-go",
					"name": "OpenCode Go",
					"models": []map[string]any{
						{"id": "deepseek-v4.1-flash", "name": "DeepSeek V4.1 Flash"},
						{"id": "deepseek-v4-pro", "name": "DeepSeek V4 Pro"},
					},
				}},
			})
		case "/api/model/default":
			if got := r.URL.Query().Get("location[directory]"); got != cwd {
				t.Errorf("location[directory] = %q, want %q", got, cwd)
			}
			ocWriteJSON(w, map[string]any{
				"data": map[string]any{"providerID": "opencode-go", "id": "deepseek-v4.1-flash"},
			})
		default:
			http.NotFound(w, r)
		}
	}))

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	models, err := p.Models(context.Background(), cwd)
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("Models len = %d (%#v), want 2", len(models), models)
	}
	if models[0].ID != "opencode-go/deepseek-v4.1-flash" || models[0].Provider != "opencode" {
		t.Fatalf("models[0] = %#v", models[0])
	}
	if models[1].ID != "opencode-go/deepseek-v4-pro" {
		t.Fatalf("models[1] = %#v", models[1])
	}

	srv.Close()

	fallback := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	defer fallback.Close()
	models, err = fallback.Models(context.Background(), cwd)
	if err != nil {
		t.Fatalf("fallback Models: %v", err)
	}
	if len(models) != 2 || models[0].ID != "opencode-go/deepseek-v4.1-flash" {
		t.Fatalf("fallback models = %#v", models)
	}
}
