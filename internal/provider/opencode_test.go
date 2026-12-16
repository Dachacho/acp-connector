package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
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

func TestOpenCodeWatchSessionMirrorsChildSession(t *testing.T) {
	const (
		password     = "pw"
		childID      = "ses_child"
		grandchildID = "ses_grand"
	)
	connected := make(chan struct{})
	eventCh := make(chan string, 16)
	var connectOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+childID+"/message":
			ocWriteJSON(w, map[string]any{"data": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("response writer is not a flusher")
				return
			}
			flusher.Flush()
			connectOnce.Do(func() { close(connected) })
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

	var events []StreamEvent
	var eventsMu sync.Mutex
	emit := func(ev StreamEvent) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	type watchResult struct {
		text      string
		summaries []string
		err       error
	}
	done := make(chan watchResult, 1)
	go func() {
		text, summaries, err := p.WatchSession(context.Background(), childID, "thr_child", "prov/model", emit)
		done <- watchResult{text, summaries, err}
	}()

	<-connected
	for _, ev := range []string{
		ocSSE("session.created", grandchildID, map[string]any{"parentID": childID, "title": "nested"}),
		ocSSE("session.text.delta", childID, map[string]any{"assistantMessageID": "msg_a", "ordinal": 0, "delta": "wor"}),
		ocSSE("session.text.delta", childID, map[string]any{"assistantMessageID": "msg_a", "ordinal": 0, "delta": "king"}),
		ocSSE("session.tool.called", childID, map[string]any{"id": "call_1", "input": map[string]any{"pattern": "TODO"}}),
		ocSSE("session.tool.success", childID, map[string]any{
			"id": "call_1", "content": []map[string]any{{"type": "text", "text": "found"}},
		}),
		ocSSE("session.execution.succeeded", childID, nil),
	} {
		eventCh <- ev
	}

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("WatchSession: %v", got.err)
		}
		if got.text != "working" {
			t.Errorf("text = %q, want %q", got.text, "working")
		}
		if len(got.summaries) != 1 || !strings.Contains(got.summaries[0], "grep") {
			t.Errorf("summaries = %#v, want one grep summary", got.summaries)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WatchSession did not return after the terminal event")
	}

	eventsMu.Lock()
	defer eventsMu.Unlock()
	for _, ev := range events {
		if ev.Type == EventChildSession && ev.ChildSessionID == grandchildID && ev.ToolName == "nested" {
			return
		}
	}
	t.Fatalf("no child_session event for %s in %#v", grandchildID, events)
}

func TestOpenCodeDispatchRoutesChildSessionToParent(t *testing.T) {
	p := NewOpenCode(OpenCodeConfig{BaseURL: "http://127.0.0.1:1"})
	defer p.Close()

	parentEvents, unsubscribeParent := p.subscribe("ses_parent")
	defer unsubscribeParent()

	p.dispatch(openCodeEvent{
		Type: "session.created",
		Data: json.RawMessage(`{"sessionID":"ses_child","parentID":"ses_parent","title":"explore"}`),
	})

	select {
	case ev := <-parentEvents:
		if ev.Type != "session.created" {
			t.Fatalf("parent received %q, want session.created", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("session.created was not routed to the parent subscriber")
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
	events := make(chan string, 8)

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
			interruptOnce.Do(func() {
				close(interrupted)
				// The real server publishes the terminal event after the
				// interrupt is accepted; Send drains it before returning.
				events <- ocSSE("session.execution.interrupted", "ses_ctx", nil)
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

func TestOpenCodeDrainUntilTerminal(t *testing.T) {
	t.Run("stops on terminal event", func(t *testing.T) {
		p := &OpenCodeProvider{closedCh: make(chan struct{})}
		events := make(chan openCodeEvent, 3)
		events <- openCodeEvent{Type: "session.text.delta"}
		events <- openCodeEvent{Type: "session.execution.interrupted"}
		events <- openCodeEvent{Type: "session.text.delta"}

		p.drainUntilTerminal(events, time.Minute)

		if got := len(events); got != 1 {
			t.Fatalf("events left after drain = %d, want 1", got)
		}
	})

	t.Run("ignores non-terminal events until the bound", func(t *testing.T) {
		p := &OpenCodeProvider{closedCh: make(chan struct{})}
		events := make(chan openCodeEvent, 2)
		events <- openCodeEvent{Type: "session.text.delta"}
		events <- openCodeEvent{Type: "session.tool.called"}

		p.drainUntilTerminal(events, 20*time.Millisecond)

		if got := len(events); got != 0 {
			t.Fatalf("events left after drain = %d, want 0", got)
		}
	})

	t.Run("returns when the provider closes", func(t *testing.T) {
		closed := make(chan struct{})
		p := &OpenCodeProvider{closedCh: closed}
		close(closed)

		p.drainUntilTerminal(make(chan openCodeEvent), time.Minute)
	})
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

// The catalog is location-scoped: a cached list for one directory must not be
// served for another.
func TestOpenCodeModelsCacheIsPerDirectory(t *testing.T) {
	const password = "pw"
	dirA, dirB := t.TempDir(), t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch r.URL.Path {
		case "/api/provider":
			ocWriteJSON(w, map[string]any{"data": []map[string]any{{"id": "opencode-go", "name": "OpenCode Go"}}})
		case "/api/model":
			id := "model-a"
			if r.URL.Query().Get("location[directory]") == dirB {
				id = "model-b"
			}
			ocWriteJSON(w, map[string]any{"data": []map[string]any{
				{"id": id, "modelID": id, "providerID": "opencode-go", "type": "chat", "name": id},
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

	for _, tc := range []struct{ dir, want string }{
		{dirA, "opencode-go/model-a"},
		{dirB, "opencode-go/model-b"},
		{dirA, "opencode-go/model-a"},
	} {
		models, err := p.Models(context.Background(), tc.dir)
		if err != nil {
			t.Fatalf("Models(%s): %v", tc.dir, err)
		}
		if len(models) != 1 || models[0].ID != tc.want {
			t.Fatalf("Models(%s) = %#v, want only %s", tc.dir, models, tc.want)
		}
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
	if !errors.Is(err, ErrNoModels) {
		t.Fatalf("fallback Models error = %v, want ErrNoModels", err)
	}
	if len(models) != 0 {
		t.Fatalf("fallback models = %#v, want none", models)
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
	for i := 0; i < 1024; i++ {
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
	if received != 1024 {
		t.Fatalf("received %d events, want a bounded queue of 1024", received)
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
	// This server never reports a terminal event; don't wait the full drain.
	p.cancelDrain = time.Millisecond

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

// An idle abort must consume the interrupted run's terminal frame before
// returning, so the next turn on the session cannot mistake it for its own.
func TestOpenCodeIdleTimeoutDrainsTerminal(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_idle_drain"
	)
	var interruptOnce sync.Once
	events := make(chan string, 1)
	terminalSent := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/interrupt":
			ocWriteJSON(w, map[string]any{"interrupted": true})
			interruptOnce.Do(func() {
				events <- ocSSE("session.execution.interrupted", sessionID, nil)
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
					// Signal before writing: once the bytes are flushed the
					// client may drain them and return from Send before this
					// goroutine runs again, so closing afterwards races.
					close(terminalSent)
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
		TurnIdleTimeout: 50 * time.Millisecond,
	})
	defer p.Close()
	p.cancelDrain = 10 * time.Second

	_, _, _, err := p.Send(context.Background(), SendParams{
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "hang",
	}, func(StreamEvent) {})
	if err == nil || !strings.Contains(err.Error(), "idle") {
		t.Fatalf("Send error = %v, want an idle timeout", err)
	}
	select {
	case <-terminalSent:
	default:
		t.Fatal("Send returned before the interrupted run's terminal event was delivered")
	}
}

func TestOpenCodeIdleTimeoutWaitsForRunningTool(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_idle_tool"
	)

	var mu sync.Mutex
	messageCalls := 0
	interrupted := make(chan struct{}, 1)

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
			// Call 1 is the baseline lookup. Calls 2 and 3 are idle reconciles
			// that still see a running tool, so the turn must survive them.
			// Call 4 reports the terminal record.
			if call >= 4 {
				ocWriteJSON(w, map[string]any{"data": []map[string]any{{
					"id": "msg_idle", "type": "idle", "outcome": "succeeded",
					"time": map[string]any{"created": time.Now().UnixMilli()},
				}}})
				return
			}
			ocWriteJSON(w, map[string]any{"data": []map[string]any{{
				"id":   "msg_assistant",
				"type": "assistant",
				"time": map[string]any{"created": time.Now().UnixMilli()},
				"content": []map[string]any{{
					"type":  "tool",
					"id":    "call_sleep",
					"name":  "shell",
					"state": map[string]any{"status": "running"},
				}},
			}}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/interrupt":
			select {
			case interrupted <- struct{}{}:
			default:
			}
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
		TurnIdleTimeout: 50 * time.Millisecond,
	})
	defer p.Close()

	_, _, _, err := p.Send(context.Background(), SendParams{
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "run a long build",
	}, func(StreamEvent) {})

	if err != nil {
		t.Fatalf("Send error = %v, want a silent turn with a running tool to keep waiting", err)
	}
	select {
	case <-interrupted:
		t.Fatal("interrupted a turn whose tool was still running")
	default:
	}

	mu.Lock()
	calls := messageCalls
	mu.Unlock()
	if calls < 4 {
		t.Fatalf("message calls = %d, want at least 4 reconciles", calls)
	}
}

func TestOpenCodeIdleTimeoutWaitsForBusySession(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_idle_busy"
	)

	var mu sync.Mutex
	messageCalls := 0
	interrupted := make(chan struct{}, 1)

	done := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return messageCalls >= 4
	}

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
			if call >= 4 {
				ocWriteJSON(w, map[string]any{"data": []map[string]any{{
					"id": "msg_idle", "type": "idle", "outcome": "succeeded",
					"time": map[string]any{"created": time.Now().UnixMilli()},
				}}})
				return
			}
			// No tool part: the model is still reasoning, not executing.
			ocWriteJSON(w, map[string]any{"data": []map[string]any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+sessionID:
			busy := time.Now().UnixMilli()
			times := map[string]any{"busy": busy}
			if done() {
				times["idle"] = busy
			}
			ocWriteJSON(w, map[string]any{"data": map[string]any{"time": times}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/interrupt":
			select {
			case interrupted <- struct{}{}:
			default:
			}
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
		TurnIdleTimeout: 50 * time.Millisecond,
	})
	defer p.Close()

	_, _, _, err := p.Send(context.Background(), SendParams{
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "think hard",
	}, func(StreamEvent) {})

	if err != nil {
		t.Fatalf("Send error = %v, want a busy session to keep waiting", err)
	}
	select {
	case <-interrupted:
		t.Fatal("interrupted a session the server still reports as busy")
	default:
	}
}

// ocCollect returns a thread-safe emitter and the events it saw after Send.
func ocCollect() (func(StreamEvent), func() []StreamEvent) {
	var mu sync.Mutex
	var events []StreamEvent
	emit := func(ev StreamEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	return emit, func() []StreamEvent {
		mu.Lock()
		defer mu.Unlock()
		return append([]StreamEvent(nil), events...)
	}
}

func ocQuestionForm(sessionID string) map[string]any {
	return map[string]any{
		"id":        "frm_1",
		"sessionID": sessionID,
		"title":     "Deploy",
		"fields": []map[string]any{
			{"key": "branch", "title": "Which branch?", "type": "string", "options": []map[string]any{
				{"value": "main", "label": "Main"},
				{"value": "release", "label": "Release", "description": "ship it"},
			}},
			{"key": "targets", "title": "Targets", "description": "pick hosts", "type": "multiselect", "options": []map[string]any{
				{"value": "a", "label": "Alpha"},
				{"value": "b", "label": "Beta"},
			}},
			{"key": "proceed", "title": "Proceed?", "type": "boolean"},
			{"key": "secret", "title": "Hidden", "type": "string", "hidden": true},
			{"key": "ext", "title": "External", "type": "external"},
		},
	}
}

// TestOpenCodeFormCreatedEmitsQuestion verifies the form.created dispatch path,
// including the nested data.form.sessionID and label/description rendering.
func TestOpenCodeFormCreatedEmitsQuestion(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_form"
	)
	events := make(chan string, 8)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+sessionID+"/message":
			ocWriteJSON(w, map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
			// The top-level sessionID is empty on purpose: form.created nests it.
			events <- ocSSE("form.created", "", map[string]any{"form": ocQuestionForm(sessionID)})
			events <- ocSSE("form.replied", "", map[string]any{
				"id": "frm_1", "answer": map[string]any{"branch": "release"},
			})
			events <- ocSSE("session.execution.succeeded", sessionID, nil)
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

	emit, collected := ocCollect()
	if _, _, _, err := p.Send(context.Background(), SendParams{
		ThreadID:  "thr_form",
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "deploy",
	}, emit); err != nil {
		t.Fatalf("Send: %v", err)
	}

	var question *PendingQuestion
	var resolved []string
	for _, ev := range collected() {
		switch ev.Type {
		case EventQuestion:
			question = ev.Question
		case EventQuestionResolved:
			resolved = append(resolved, ev.ToolID)
		}
	}
	if question == nil {
		t.Fatal("form.created produced no question event")
	}
	if question.ID != "frm_1" || question.ThreadID != "thr_form" {
		t.Errorf("question = %+v", question)
	}
	if len(question.Questions) != 3 {
		t.Fatalf("questions = %+v, want 3 visible fields", question.Questions)
	}
	if got := question.Questions[0]; got.Question != "Which branch?" ||
		!reflect.DeepEqual(got.Options, []string{"Main", "Release — ship it"}) || got.IsMultiSelect {
		t.Errorf("branch question = %+v", got)
	}
	if got := question.Questions[1]; got.Question != "Targets — pick hosts" ||
		!reflect.DeepEqual(got.Options, []string{"Alpha", "Beta"}) || !got.IsMultiSelect {
		t.Errorf("targets question = %+v", got)
	}
	if got := question.Questions[2]; got.Question != "Proceed?" ||
		!reflect.DeepEqual(got.Options, []string{"Yes", "No"}) {
		t.Errorf("proceed question = %+v", got)
	}
	if len(resolved) != 1 || resolved[0] != "frm_1" {
		t.Errorf("resolved ids = %v, want [frm_1]", resolved)
	}
	p.mu.Lock()
	pending := len(p.pendingForms)
	p.mu.Unlock()
	if pending != 0 {
		t.Errorf("pendingForms = %d after reply, want 0", pending)
	}
}

// TestOpenCodeFormCancelledEmitsResolved verifies a cancelled form also clears
// the prompt on the stream.
func TestOpenCodeFormCancelledEmitsResolved(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_form_cancel"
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
			events <- ocSSE("form.created", "", map[string]any{"form": map[string]any{
				"id": "frm_cancel", "sessionID": sessionID, "title": "Cancel me",
				"fields": []map[string]any{{"key": "x", "title": "X", "type": "string"}},
			}})
			events <- ocSSE("form.cancelled", "", map[string]any{"id": "frm_cancel"})
			events <- ocSSE("session.execution.succeeded", sessionID, nil)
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

	emit, collected := ocCollect()
	if _, _, _, err := p.Send(context.Background(), SendParams{
		ThreadID:  "thr_cancel",
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "cancel",
	}, emit); err != nil {
		t.Fatalf("Send: %v", err)
	}

	var sawQuestion, sawResolved bool
	for _, ev := range collected() {
		switch {
		case ev.Type == EventQuestion && ev.Question != nil && ev.Question.ID == "frm_cancel":
			sawQuestion = true
		case ev.Type == EventQuestionResolved && ev.ToolID == "frm_cancel":
			sawResolved = true
		}
	}
	if !sawQuestion || !sawResolved {
		t.Fatalf("question=%v resolved=%v, want both", sawQuestion, sawResolved)
	}
}

// TestOpenCodeAnswerQuestionMapsLabelsToValues covers every Form.Value type and
// proves the stored session id is used when the caller has none yet.
func TestOpenCodeAnswerQuestionMapsLabelsToValues(t *testing.T) {
	const password = "pw"
	var mu sync.Mutex
	var posted map[string]any
	deleteCalled := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_answer/form/frm_map/reply":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode reply body: %v", err)
			}
			mu.Lock()
			posted = body
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/session/ses_answer/form/frm_cancel":
			mu.Lock()
			deleteCalled = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	defer p.Close()

	form := &openCodeForm{
		ID: "frm_map", SessionID: "ses_answer", Title: "Map",
		Fields: []openCodeFormField{
			{Key: "branch", Title: "Branch", Type: "string", Options: []openCodeFormOption{
				{Value: "main", Label: "Main"},
				{Value: "release", Label: "Release", Description: "ship it"},
			}},
			{Key: "features", Title: "Features", Type: "multiselect", Options: []openCodeFormOption{
				{Value: "a", Label: "Alpha"},
				{Value: "b", Label: "Beta"},
			}},
			{Key: "confirm", Title: "Confirm", Type: "boolean"},
			{Key: "count", Title: "Count", Type: "integer"},
			{Key: "ratio", Title: "Ratio", Type: "number"},
			{Key: "note", Title: "Note", Type: "string"},
			{Key: "hidden", Title: "Hidden", Type: "string", Hidden: true},
		},
	}
	pending := newOpenCodePendingForm(form)
	p.mu.Lock()
	p.pendingForms[form.ID] = pending
	p.mu.Unlock()

	reply := QuestionReply{Answers: []QuestionAnswer{
		{Question: "Branch", Selected: []string{"Release — ship it"}},
		{Question: "Features", Selected: []string{"Alpha", "Beta"}},
		{Question: "Confirm", Selected: []string{"Yes"}},
		{Question: "Count", Other: "42"},
		{Question: "Ratio", Other: "0.5"},
		{Question: "Note", Other: "hello"},
	}}
	// An empty caller session id forces the stored form's session to be used.
	if err := p.AnswerQuestion(context.Background(), "", form.ID, reply); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	mu.Lock()
	got := posted
	mu.Unlock()
	if got == nil {
		t.Fatal("reply endpoint was not called")
	}
	answer, _ := got["answer"].(map[string]any)
	want := map[string]any{
		"branch":   "release",
		"features": []any{"a", "b"},
		"confirm":  true,
		"count":    float64(42),
		"ratio":    0.5,
		"note":     "hello",
	}
	if !reflect.DeepEqual(answer, want) {
		t.Fatalf("answer = %#v, want %#v", answer, want)
	}
	p.mu.Lock()
	_, stillPending := p.pendingForms[form.ID]
	p.mu.Unlock()
	if stillPending {
		t.Error("answered form stayed in pendingForms")
	}

	// Cancellation issues DELETE and forgets the form.
	p.mu.Lock()
	p.pendingForms["frm_cancel"] = openCodePendingForm{SessionID: "ses_answer"}
	p.mu.Unlock()
	if err := p.AnswerQuestion(context.Background(), "ses_answer", "frm_cancel", QuestionReply{Cancelled: true}); err != nil {
		t.Fatalf("AnswerQuestion(cancel): %v", err)
	}
	mu.Lock()
	gotDelete := deleteCalled
	mu.Unlock()
	if !gotDelete {
		t.Error("cancel did not DELETE the form")
	}
	p.mu.Lock()
	_, stillPending = p.pendingForms["frm_cancel"]
	p.mu.Unlock()
	if stillPending {
		t.Error("cancelled form stayed in pendingForms")
	}
}

// TestOpenCodeIdleTimerWaitsForPendingForm proves a turn blocked on user input
// is not falsely aborted by the idle timeout.
func TestOpenCodeIdleTimerWaitsForPendingForm(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_idle_form"
	)
	events := make(chan string, 8)
	var mu sync.Mutex
	messageCalls := 0
	var triggerOnce sync.Once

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
			ocWriteJSON(w, map[string]any{"data": []any{}})
			if call == 2 {
				// The idle timer fired and reconciled; answer now.
				triggerOnce.Do(func() {
					events <- ocSSE("form.replied", "", map[string]any{"id": "frm_idle"})
					events <- ocSSE("session.execution.succeeded", sessionID, nil)
				})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
			events <- ocSSE("form.created", "", map[string]any{"form": map[string]any{
				"id": "frm_idle", "sessionID": sessionID, "title": "Waiting",
				"fields": []map[string]any{{"key": "name", "title": "Name", "type": "string"}},
			}})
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
		TurnIdleTimeout: 80 * time.Millisecond,
	})
	defer p.Close()

	emit, collected := ocCollect()
	if _, _, _, err := p.Send(context.Background(), SendParams{
		ThreadID:  "thr_idle_form",
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "wait for me",
	}, emit); err != nil {
		t.Fatalf("Send aborted a turn waiting on a form: %v", err)
	}

	var sawQuestion, sawResolved bool
	for _, ev := range collected() {
		switch {
		case ev.Type == EventQuestion && ev.Question != nil && ev.Question.ID == "frm_idle":
			sawQuestion = true
		case ev.Type == EventQuestionResolved && ev.ToolID == "frm_idle":
			sawResolved = true
		}
	}
	if !sawQuestion || !sawResolved {
		t.Fatalf("question=%v resolved=%v, want both", sawQuestion, sawResolved)
	}
}

// TestOpenCodeReconnectRecoversPendingForm proves a form created while the SSE
// stream was down is fetched and emitted after reconnect.
func TestOpenCodeReconnectRecoversPendingForm(t *testing.T) {
	const (
		password  = "pw"
		sessionID = "ses_reconnect_form"
	)
	var mu sync.Mutex
	connections := 0
	formServed := make(chan struct{})
	var formOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+sessionID+"/message":
			ocWriteJSON(w, map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+sessionID+"/form":
			ocWriteJSON(w, map[string]any{"data": []map[string]any{{
				"id": "frm_recover", "sessionID": sessionID, "title": "Recover",
				"fields": []map[string]any{{"key": "name", "title": "Name", "type": "string"}},
			}}})
			formOnce.Do(func() { close(formServed) })
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			mu.Lock()
			connections++
			n := connections
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("response writer is not a flusher")
				return
			}
			flusher.Flush()
			if n == 1 {
				// Drop the first connection so the provider must reconnect.
				return
			}
			select {
			case <-formServed:
			case <-r.Context().Done():
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", ocSSE("session.execution.succeeded", sessionID, nil)); err != nil {
				return
			}
			flusher.Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	defer p.Close()

	emit, collected := ocCollect()
	if _, _, _, err := p.Send(context.Background(), SendParams{
		ThreadID:  "thr_recover",
		SessionID: sessionID,
		CWD:       t.TempDir(),
		Prompt:    "reconnect",
	}, emit); err != nil {
		t.Fatalf("Send: %v", err)
	}

	var question *PendingQuestion
	for _, ev := range collected() {
		if ev.Type == EventQuestion {
			question = ev.Question
		}
	}
	if question == nil {
		t.Fatal("reconnect did not recover the pending form")
	}
	if question.ID != "frm_recover" || len(question.Questions) != 1 ||
		question.Questions[0].Question != "Name" {
		t.Fatalf("recovered question = %+v", question)
	}
}

// TestOpenCodeDispatchKeepsFormEventOnFullQueue proves form.* events use the
// critical-event path and are never dropped by a full subscriber queue.
func TestOpenCodeDispatchKeepsFormEventOnFullQueue(t *testing.T) {
	p := NewOpenCode(OpenCodeConfig{BaseURL: "http://127.0.0.1:1"})
	defer p.Close()

	events, unsubscribe := p.subscribe("ses_full_form")
	defer unsubscribe()

	data, _ := json.Marshal(map[string]any{"sessionID": "ses_full_form"})
	for i := 0; i < 1024; i++ {
		p.dispatch(openCodeEvent{Type: "session.text.delta", Data: data})
	}
	formData, _ := json.Marshal(map[string]any{
		"form": map[string]any{"id": "frm_full", "sessionID": "ses_full_form"},
	})
	p.dispatch(openCodeEvent{Type: "form.created", Data: formData})

	received := 0
	last := ""
	for len(events) > 0 {
		ev := <-events
		received++
		last = ev.Type
	}
	if received != 1024 {
		t.Fatalf("received %d events, want a bounded queue of 1024", received)
	}
	if last != "form.created" {
		t.Errorf("last event = %q, want form.created", last)
	}
}

func TestOpenCodeQuotaParsesWindowsBudgetsAndCaches(t *testing.T) {
	const (
		rollingReset = int64(1797085000000)
		budgetReset  = int64(1799000000000)
	)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/experimental/usage/limits" {
			t.Errorf("unexpected quota request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		ocWriteJSON(w, map[string]any{
			"location": map[string]any{"directory": "/abs/workdir"},
			"data": map[string]any{
				"workspace": map[string]any{
					"id":       "wrk_1",
					"name":     "Acme",
					"usageURL": "https://console.test/usage",
				},
				"go": map[string]any{
					"rolling": map[string]any{"percent": 25, "limited": false, "resetsAt": rollingReset},
					"weekly":  map[string]any{"percent": 140, "limited": false, "resetsAt": rollingReset},
					"monthly": map[string]any{"percent": -5, "limited": true, "resetsAt": rollingReset},
				},
				"budgets": []map[string]any{
					{"id": "bud_1", "limit": 50, "spent": 12.5, "resetsAt": budgetReset},
				},
			},
		})
	}))
	defer srv.Close()

	fixed := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	now := fixed
	provider := NewOpenCode(OpenCodeConfig{
		BaseURL: srv.URL,
		Now:     func() time.Time { return now },
	})

	quota, err := provider.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if quota == nil {
		t.Fatal("Quota returned nil for a live payload")
	}
	if quota.Provider != "opencode" || quota.Plan != "OpenCode Go" || quota.Source != "live" {
		t.Errorf("identity = %q / %q / %q", quota.Provider, quota.Plan, quota.Source)
	}
	if quota.UsageURL != "https://console.test/usage" {
		t.Errorf("usageURL = %q", quota.UsageURL)
	}
	if quota.FetchedAt != fixed.UnixMilli() {
		t.Errorf("fetchedAt = %d, want %d", quota.FetchedAt, fixed.UnixMilli())
	}
	if len(quota.Windows) != 3 {
		t.Fatalf("windows = %+v, want 3", quota.Windows)
	}
	wantWindows := []QuotaWindow{
		{Label: "Rolling", UsedPercent: 25, RemainingPercent: 75, ResetsAt: rollingReset},
		{Label: "Weekly", UsedPercent: 100, RemainingPercent: 0, ResetsAt: rollingReset},
		{Label: "Monthly", UsedPercent: 0, RemainingPercent: 100, Limited: true, ResetsAt: rollingReset},
	}
	for i, want := range wantWindows {
		got := quota.Windows[i]
		if got.Label != want.Label || got.UsedPercent != want.UsedPercent ||
			got.RemainingPercent != want.RemainingPercent || got.Limited != want.Limited ||
			got.ResetsAt != want.ResetsAt {
			t.Errorf("window[%d] = %+v, want %+v", i, got, want)
		}
	}
	if len(quota.Budgets) != 1 {
		t.Fatalf("budgets = %+v, want 1", quota.Budgets)
	}
	if b := quota.Budgets[0]; b.ID != "bud_1" || b.LimitUSD != 50 || b.SpentUSD != 12.5 || b.ResetsAt != budgetReset {
		t.Errorf("budget = %+v", b)
	}

	// A second call inside the TTL is served from the cache.
	if _, err := provider.Quota(context.Background()); err != nil {
		t.Fatalf("cached Quota: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("upstream requests = %d after cached call, want 1", got)
	}

	// The snapshot handed out must not share slices with the cache.
	quota.Windows[0].Label = "mutated"
	cached, _ := provider.Quota(context.Background())
	if cached.Windows[0].Label != "Rolling" {
		t.Errorf("cache leaked mutable slices: %q", cached.Windows[0].Label)
	}

	now = fixed.Add(61 * time.Second)
	if _, err := provider.Quota(context.Background()); err != nil {
		t.Fatalf("expired Quota: %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("upstream requests = %d after TTL expiry, want 2", got)
	}
}

func TestOpenCodeQuotaNullDataIsGraceful(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		ocWriteJSON(w, map[string]any{"data": nil})
	}))
	defer srv.Close()

	provider := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL})
	quota, err := provider.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if quota != nil {
		t.Fatalf("quota = %+v, want nil for data:null", quota)
	}

	// The empty answer is negatively cached: no hammering the endpoint.
	if _, err := provider.Quota(context.Background()); err != nil {
		t.Fatalf("cached Quota: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("upstream requests = %d, want 1 (negative cache)", got)
	}
}

func TestOpenCodeQuotaServiceUnavailableDegrades(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, `{"message":"upstream unavailable"}`, http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	fixed := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	now := fixed
	provider := NewOpenCode(OpenCodeConfig{
		BaseURL:       srv.URL,
		Now:           func() time.Time { return now },
		QuotaErrorTTL: 30 * time.Second,
	})

	quota, err := provider.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota on 503 returned error: %v", err)
	}
	if quota != nil {
		t.Fatalf("quota = %+v, want nil on 503", quota)
	}

	// Still inside the negative TTL.
	if _, err := provider.Quota(context.Background()); err != nil {
		t.Fatalf("cached Quota: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("upstream requests = %d inside negative TTL, want 1", got)
	}

	now = fixed.Add(31 * time.Second)
	if _, err := provider.Quota(context.Background()); err != nil {
		t.Fatalf("Quota after negative TTL: %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("upstream requests = %d after negative TTL, want 2", got)
	}
}

func TestOpenCodeCapabilities(t *testing.T) {
	p := NewOpenCode(OpenCodeConfig{})
	defer p.Close()

	want := Capabilities{
		SupportsMCP:        false,
		PersistentSessions: true,
		SupportsImages:     true,
	}
	if got := p.Capabilities(); got != want {
		t.Fatalf("Capabilities() = %+v, want %+v", got, want)
	}
	if got := CapabilitiesOf(p); got != want {
		t.Fatalf("CapabilitiesOf(p) = %+v, want %+v", got, want)
	}
}

func TestOpenCodeSendRecoversLostSession(t *testing.T) {
	const (
		password        = "pw"
		oldSessionID    = "ses_lost"
		newSessionID    = "ses_recovered"
		recoveredPrefix = "Prior transcript:\n"
		originalPrompt  = "continue"
		wantFinalText   = "recovered reply"
	)

	for _, stage := range []string{"model", "prompt"} {
		t.Run(stage, func(t *testing.T) {
			eventCh := make(chan string, 16)
			var mu sync.Mutex
			var promptText string
			promptAttempts := 0
			var recoverCalls atomic.Int32
			var createCalls atomic.Int32
			modelCalls := map[string]int{}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !ocRequireAuth(t, w, r, password) {
					return
				}
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/session":
					createCalls.Add(1)
					ocWriteJSON(w, map[string]any{"data": map[string]any{"id": newSessionID}})
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/model"):
					mu.Lock()
					modelCalls[r.URL.Path]++
					mu.Unlock()
					if stage == "model" && r.URL.Path == "/api/session/"+oldSessionID+"/model" {
						http.Error(w, `{"message":"session not found"}`, http.StatusNotFound)
						return
					}
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+oldSessionID+"/message":
					ocWriteJSON(w, map[string]any{"data": []any{}})
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompt"):
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode prompt body: %v", err)
					}
					mu.Lock()
					promptAttempts++
					mu.Unlock()
					if stage == "prompt" && r.URL.Path == "/api/session/"+oldSessionID+"/prompt" {
						http.Error(w, `{"message":"session not found"}`, http.StatusNotFound)
						return
					}
					if r.URL.Path != "/api/session/"+newSessionID+"/prompt" {
						t.Errorf("prompt posted to unexpected path %s", r.URL.Path)
						http.NotFound(w, r)
						return
					}
					text, _ := body["text"].(string)
					mu.Lock()
					promptText = text
					mu.Unlock()
					ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
					eventCh <- ocSSE("session.text.delta", newSessionID, map[string]any{
						"assistantMessageID": "msg_a", "ordinal": 0, "delta": wantFinalText,
					})
					eventCh <- ocSSE("session.execution.succeeded", newSessionID, nil)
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

			sessionID, finalText, _, err := p.Send(context.Background(), SendParams{
				ThreadID:  "thr_lost",
				SessionID: oldSessionID,
				CWD:       t.TempDir(),
				Model:     "opencode-go/deepseek-v4.1-flash",
				Prompt:    originalPrompt,
				RecoverContext: func() (string, error) {
					recoverCalls.Add(1)
					return recoveredPrefix, nil
				},
			}, func(StreamEvent) {})
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			if sessionID != newSessionID {
				t.Fatalf("sessionID = %q, want %q", sessionID, newSessionID)
			}
			if finalText != wantFinalText {
				t.Fatalf("finalText = %q, want %q", finalText, wantFinalText)
			}
			if got := recoverCalls.Load(); got != 1 {
				t.Errorf("RecoverContext calls = %d, want 1", got)
			}
			if got := createCalls.Load(); got != 1 {
				t.Errorf("session creates = %d, want 1", got)
			}

			mu.Lock()
			gotPrompt := promptText
			attempts := promptAttempts
			gotModelCalls := make(map[string]int, len(modelCalls))
			for path, n := range modelCalls {
				gotModelCalls[path] = n
			}
			mu.Unlock()

			wantPrompt := recoveredPrefix + originalPrompt
			if gotPrompt != wantPrompt {
				t.Errorf("prompt text = %q, want %q", gotPrompt, wantPrompt)
			}
			if gotModelCalls["/api/session/"+oldSessionID+"/model"] != 1 ||
				gotModelCalls["/api/session/"+newSessionID+"/model"] != 1 {
				t.Errorf("model calls = %#v, want one on old and one on new", gotModelCalls)
			}
			if stage == "prompt" && attempts != 2 {
				t.Errorf("prompt attempts = %d, want 2 (initial 404 + retry)", attempts)
			}
			if stage == "model" && attempts != 1 {
				t.Errorf("prompt attempts = %d, want 1", attempts)
			}
		})
	}
}

func TestOpenCodeWatchSessionReconcilesFinishedChild(t *testing.T) {
	const (
		password = "pw"
		childID  = "ses_child_done"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/"+childID+"/message":
			// Newest first, matching the server's default ordering.
			ocWriteJSON(w, map[string]any{"data": []map[string]any{
				{
					"id": "msg_idle", "type": "idle", "outcome": "succeeded",
					"time": map[string]any{"created": time.Now().UnixMilli()},
				},
				{
					"id": "msg_asst_2", "type": "assistant",
					"time":    map[string]any{"created": time.Now().UnixMilli()},
					"content": []map[string]any{{"type": "text", "text": "done"}},
				},
				{
					"id": "msg_asst_1", "type": "assistant",
					"time": map[string]any{"created": time.Now().UnixMilli()},
					"content": []map[string]any{
						{"type": "text", "text": "working "},
						{
							"type": "tool", "id": "call_1", "name": "bash",
							"input": map[string]any{"command": "echo hi"},
							"state": map[string]any{"status": "completed", "output": "hi"},
						},
					},
				},
			}})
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

	text, summaries, err := p.WatchSession(context.Background(), childID, "thr_child_done", "prov/model", func(StreamEvent) {})
	if err != nil {
		t.Fatalf("WatchSession: %v", err)
	}
	if text != "working done" {
		t.Fatalf("text = %q, want %q", text, "working done")
	}
	if len(summaries) != 1 || !strings.Contains(summaries[0], "bash") || !strings.Contains(summaries[0], "echo hi") {
		t.Fatalf("summaries = %#v, want a bash summary with echo hi", summaries)
	}
}
