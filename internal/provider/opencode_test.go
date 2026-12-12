package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

func TestOpenCodeModelsDiscoversEveryApiModel(t *testing.T) {
	const password = "pw"
	cwd := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch r.URL.Path {
		case "/api/provider":
			// The live v2 server lists providers without an embedded models map.
			ocWriteJSON(w, map[string]any{
				"data": []map[string]any{
					{"id": "opencode-go", "name": "OpenCode Go", "activation": "enabled"},
					{"id": "opencode", "name": "OpenCode API", "activation": "enabled"},
				},
			})
		case "/api/model":
			if got := r.URL.Query().Get("location[directory]"); got != cwd {
				t.Errorf("location[directory] = %q, want %q", got, cwd)
			}
			ocWriteJSON(w, map[string]any{
				"data": []map[string]any{
					{"id": "muse-ember-1.1-free", "modelID": "muse-ember-1.1-free", "providerID": "opencode", "type": "chat", "name": "Muse Ember 1.1 Free", "enabled": true},
					{"id": "deepseek-v4.1-flash", "modelID": "deepseek-v4.1-flash", "providerID": "opencode-go", "type": "chat", "name": "DeepSeek V4.1 Flash 1017", "enabled": true},
					{"id": "muse-ember-1.1-free", "modelID": "muse-ember-1.1-free", "providerID": "opencode-go", "type": "chat", "name": "Muse Ember 1.1 Free", "enabled": true},
					{"id": "deepseek-v4-pro", "modelID": "deepseek-v4-pro", "providerID": "opencode-go", "type": "chat", "name": "DeepSeek V4 Pro", "enabled": true},
					{"id": "flint-v1.1-free", "modelID": "flint-v1.1-free", "providerID": "opencode", "type": "chat", "name": "Flint 1.1 Free", "enabled": true},
					{"id": "gemini-embedding-2", "modelID": "gemini-embedding-2", "providerID": "opencode-go", "type": "embedding", "name": "Gemini Embedding 2", "enabled": true},
					{"id": "retired-model", "modelID": "retired-model", "providerID": "opencode-go", "type": "chat", "name": "Retired", "enabled": false},
				},
			})
		case "/api/model/default":
			ocWriteJSON(w, map[string]any{
				"data": map[string]any{"providerID": "opencode-go", "id": "deepseek-v4.1-flash"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	defer p.Close()

	models, err := p.Models(context.Background(), cwd)
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 5 {
		t.Fatalf("Models len = %d (%#v), want 5 chat models", len(models), models)
	}

	// opencode-go first, then opencode; each group alphabetical by label.
	gotIDs := make([]string, 0, len(models))
	for _, model := range models {
		gotIDs = append(gotIDs, model.ID)
		if model.Provider != "opencode" {
			t.Errorf("model %q provider = %q, want opencode", model.ID, model.Provider)
		}
	}
	// Five models: the duplicate "Muse Ember 1.1 Free" exists in both upstreams,
	// so both rows get a provider prefix while unique labels stay short.
	wantOrder := strings.Join([]string{
		"opencode-go/deepseek-v4.1-flash",
		"opencode-go/deepseek-v4-pro",
		"opencode-go/muse-ember-1.1-free",
		"opencode/flint-v1.1-free",
		"opencode/muse-ember-1.1-free",
	}, ",")
	if got := strings.Join(gotIDs, ","); got != wantOrder {
		t.Fatalf("model order = %s, want %s", got, wantOrder)
	}

	if models[0].Label != "DeepSeek V4.1 Flash 1017" {
		t.Errorf("default label = %q, want the API display name", models[0].Label)
	}
	if models[2].Label != "OpenCode Go · Muse Ember 1.1 Free" {
		t.Errorf("duplicate go label = %q", models[2].Label)
	}
	if models[3].Label != "Flint 1.1 Free" {
		t.Errorf("unique label = %q, want unprefixed", models[3].Label)
	}
	if models[4].Label != "OpenCode API · Muse Ember 1.1 Free" {
		t.Errorf("duplicate api label = %q", models[4].Label)
	}
	for _, model := range models {
		if strings.Contains(model.ID, "embedding") || strings.Contains(model.ID, "retired") {
			t.Errorf("non-chat/disabled model leaked into list: %+v", model)
		}
	}
}

func TestOpenCodeModelsRetriesWithoutLocation(t *testing.T) {
	const password = "pw"
	cwd := t.TempDir()
	var scoped, global bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch r.URL.Path {
		case "/api/provider":
			ocWriteJSON(w, map[string]any{"data": []map[string]any{
				{"id": "opencode-go", "name": "OpenCode Go"},
			}})
		case "/api/model":
			// A directory the server has not indexed answers with data: [].
			if r.URL.Query().Get("location[directory]") != "" {
				scoped = true
				ocWriteJSON(w, map[string]any{"data": []map[string]any{}})
				return
			}
			global = true
			ocWriteJSON(w, map[string]any{"data": []map[string]any{
				{"id": "deepseek-v4.1-flash", "modelID": "deepseek-v4.1-flash", "providerID": "opencode-go", "type": "chat", "name": "DeepSeek V4.1 Flash 1017"},
				{"id": "glm-5.4", "modelID": "glm-5.4", "providerID": "opencode-go", "type": "chat", "name": "GLM-5.4"},
			}})
		case "/api/model/default":
			ocWriteJSON(w, map[string]any{"data": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	defer p.Close()

	models, err := p.Models(context.Background(), cwd)
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if !scoped || !global {
		t.Fatalf("scoped=%v global=%v, want both requests attempted", scoped, global)
	}
	if len(models) != 2 {
		t.Fatalf("models = %#v, want the global catalog", models)
	}
}

func TestOpenCodeTurnsStreamConcurrently(t *testing.T) {
	const (
		password = "pw"
		sessA    = "ses_concurrent_a"
		sessB    = "ses_concurrent_b"
	)

	events := make(chan string, 32)
	prompted := make(chan string, 2)
	bothPrompts := make(chan struct{})
	barrierTimedOut := make(chan struct{})
	var timeoutOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessA+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_a"}})
			prompted <- sessA
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessB+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_b"}})
			prompted <- sessB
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
				case ev := <-events:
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

	// Emit terminal events only after both prompts are in flight. A shared
	// mutex around Send would delay the second prompt until the first turn
	// finished, so this barrier would never release.
	go func() {
		for i := 0; i < 2; i++ {
			select {
			case <-prompted:
			case <-time.After(5 * time.Second):
				timeoutOnce.Do(func() { close(barrierTimedOut) })
				return
			}
		}
		close(bothPrompts)
		events <- ocSSE("session.text.delta", sessA, map[string]any{
			"assistantMessageID": "msg_a", "ordinal": 0, "delta": "alpha",
		})
		events <- ocSSE("session.execution.succeeded", sessA, nil)
		events <- ocSSE("session.text.delta", sessB, map[string]any{
			"assistantMessageID": "msg_b", "ordinal": 0, "delta": "beta",
		})
		events <- ocSSE("session.execution.succeeded", sessB, nil)
	}()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	defer p.Close()

	cwd := t.TempDir()
	type sendResult struct {
		sessionID string
		text      string
		err       error
	}
	results := make(chan sendResult, 2)
	for _, sessionID := range []string{sessA, sessB} {
		sessionID := sessionID
		go func() {
			session, text, _, err := p.Send(context.Background(), SendParams{
				ThreadID:  sessionID,
				SessionID: sessionID,
				CWD:       cwd,
				Prompt:    "say hi",
			}, func(StreamEvent) {})
			results <- sendResult{sessionID: session, text: text, err: err}
		}()
	}

	select {
	case <-bothPrompts:
	case <-barrierTimedOut:
		t.Fatal("second prompt was not posted before the first turn completed (turns are serialized)")
	}

	texts := make(map[string]string, 2)
	for i := 0; i < 2; i++ {
		select {
		case res := <-results:
			if res.err != nil {
				t.Fatalf("Send %s: %v", res.sessionID, res.err)
			}
			texts[res.sessionID] = res.text
		case <-time.After(5 * time.Second):
			t.Fatal("Send did not return")
		}
	}
	if texts[sessA] != "alpha" || texts[sessB] != "beta" {
		t.Fatalf("texts = %#v, want alpha/beta", texts)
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

func TestOpenCodeInterruptedReturnsContextCanceled(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_interrupted"
	)
	events := make(chan string, 8)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
			events <- ocSSE("session.text.delta", sessionID, map[string]any{
				"assistantMessageID": "msg_a", "ordinal": 0, "delta": "half",
			})
			events <- ocSSE("session.execution.interrupted", sessionID, nil)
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
				case ev := <-events:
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

	_, finalText, _, err := p.Send(context.Background(), SendParams{
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "cut it short",
	}, func(StreamEvent) {})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Send error = %v, want context.Canceled", err)
	}
	if finalText != "half" {
		t.Errorf("partial text = %q, want half", finalText)
	}
}

func TestOpenCodeSSEMultilineData(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_multiline"
	)
	frames := make(chan string, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+sessionID+"/message":
			ocWriteJSON(w, map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
			frames <- "data: {\"type\":\"session.text.delta\",\n" +
				"data: \"data\":{\"sessionID\":\"" + sessionID + "\",\"assistantMessageID\":\"msg_a\",\"ordinal\":0,\"delta\":\"multi\"}}\n\n"
			frames <- "data: " + ocSSE("session.execution.succeeded", sessionID, nil) + "\n\n"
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
				case frame := <-frames:
					if _, err := io.WriteString(w, frame); err != nil {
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

	_, finalText, _, err := p.Send(context.Background(), SendParams{
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "multi",
	}, func(StreamEvent) {})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if finalText != "multi" {
		t.Errorf("finalText = %q, want %q (multi-line data frame was dropped)", finalText, "multi")
	}
}

func TestOpenCodeObjectShapedExecutionError(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_objerr"
	)
	events := make(chan string, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+sessionID+"/message":
			ocWriteJSON(w, map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
			events <- ocSSE("session.execution.failed", sessionID, map[string]any{
				"error": map[string]any{"name": "APIError", "message": "boom"},
			})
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
				case ev := <-events:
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

	p := NewOpenCode(OpenCodeConfig{
		BaseURL:         srv.URL,
		Password:        password,
		TurnIdleTimeout: 200 * time.Millisecond,
	})
	defer p.Close()

	_, _, _, err := p.Send(context.Background(), SendParams{
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "fail",
	}, func(StreamEvent) {})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Send error = %v, want an execution error mentioning boom", err)
	}
}

func TestOpenCodeIdleTimeoutReconcilesCompletedTurn(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_reconcile"
	)

	var mu sync.Mutex
	messageCalls := 0
	interrupted := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+sessionID+"/message":
			mu.Lock()
			messageCalls++
			call := messageCalls
			mu.Unlock()
			if call == 1 {
				ocWriteJSON(w, map[string]any{"data": []any{}}) // baseline: nothing finished yet
				return
			}
			ocWriteJSON(w, map[string]any{"data": []map[string]any{{
				"id": "msg_idle", "type": "idle", "outcome": "succeeded",
				"time": map[string]any{"created": time.Now().UnixMilli()},
			}}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/interrupt":
			mu.Lock()
			interrupted = true
			mu.Unlock()
			ocWriteJSON(w, map[string]any{"interrupted": true})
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

	p := NewOpenCode(OpenCodeConfig{
		BaseURL:         srv.URL,
		Password:        password,
		TurnIdleTimeout: 100 * time.Millisecond,
	})
	defer p.Close()

	_, _, _, err := p.Send(context.Background(), SendParams{
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "finish silently",
	}, func(StreamEvent) {})
	if err != nil {
		t.Fatalf("Send error = %v, want a reconciled success", err)
	}
	mu.Lock()
	gotInterrupt := interrupted
	mu.Unlock()
	if gotInterrupt {
		t.Error("reconciled completed turn was interrupted")
	}
}

func TestOpenCodeDispatchKeepsTerminalEventOnFullQueue(t *testing.T) {
	p := NewOpenCode(OpenCodeConfig{BaseURL: "http://127.0.0.1:1"})
	defer p.Close()

	events, unsubscribe := p.subscribe("ses_full")
	defer unsubscribe()

	data, _ := json.Marshal(map[string]any{"sessionID": "ses_full"})
	for i := 0; i < 256; i++ {
		p.dispatch(openCodeEvent{Type: "session.text.delta", Data: data})
	}
	p.dispatch(openCodeEvent{Type: "session.execution.succeeded", Data: data})

	received := 0
	last := ""
	for len(events) > 0 {
		ev := <-events
		received++
		last = ev.Type
	}
	if received != 256 {
		t.Fatalf("received %d events, want a bounded queue of 256", received)
	}
	if last != "session.execution.succeeded" {
		t.Errorf("last event = %q, want the terminal event", last)
	}
}

func TestOpenCodeToolNameInference(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "explicit", input: `{}`, want: "explicit"},
		{name: "bash", input: `{"command":"echo hi"}`, want: "bash"},
		{name: "file", input: `{"filePath":"/tmp/x"}`, want: "file"},
		{name: "grep", input: `{"pattern":"TODO"}`, want: "grep"},
		{name: "unknown", input: `{"other":1}`, want: "tool"},
	}
	for _, tt := range tests {
		explicit := ""
		if tt.name == "explicit" {
			explicit = "explicit"
		}
		if got := openCodeToolName(explicit, json.RawMessage(tt.input)); got != tt.want {
			t.Errorf("openCodeToolName(%s) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestOpenCodeTurnIdleTimeoutAborts(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_idle"
	)
	interrupted := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/interrupt":
			select {
			case interrupted <- struct{}{}:
			default:
			}
			ocWriteJSON(w, map[string]any{"interrupted": true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			// Accept the stream but never emit a terminal event: the idle
			// timeout is the only thing that can end the turn.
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

	p := NewOpenCode(OpenCodeConfig{
		BaseURL:         srv.URL,
		Password:        password,
		TurnIdleTimeout: 50 * time.Millisecond,
	})
	defer p.Close()

	_, _, _, err := p.Send(context.Background(), SendParams{
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "hang forever",
	}, func(StreamEvent) {})

	if err == nil || !strings.Contains(err.Error(), "idle") {
		t.Fatalf("Send error = %v, want an idle timeout", err)
	}

	select {
	case <-interrupted:
	default:
		t.Fatal("idle timeout did not interrupt the orphaned run")
	}
}
