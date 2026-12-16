package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A turn whose event stream never connects must fail fast with a clear error
// instead of prompting blind and waiting for the idle reconcile.
func TestOpenCodeSendFailsWhenEventStreamIsDown(t *testing.T) {
	const password, sessionID = "pw", "ses_down"
	var prompted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": sessionID}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			prompted.Store(true)
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
		case r.URL.Path == "/api/event":
			http.Error(w, "down", http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password, ConnectWait: 20 * time.Millisecond})
	defer p.Close()
	_, _, _, err := p.Send(context.Background(), SendParams{ThreadID: "thr", CWD: t.TempDir(), Prompt: "hi"}, func(StreamEvent) {})
	if !errors.Is(err, errOpenCodeStreamDown) {
		t.Fatalf("Send error = %v, want errOpenCodeStreamDown", err)
	}
	if prompted.Load() {
		t.Fatal("prompt was posted with no event stream")
	}
}

// Closing the provider mid-turn must interrupt the run on the server rather
// than leave it executing after the daemon exits.
func TestOpenCodeCloseInterruptsRunningTurn(t *testing.T) {
	const password, sessionID = "pw", "ses_close"
	prompted := make(chan struct{})
	interrupted := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ocRequireAuth(t, w, r, password) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": sessionID}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/prompt":
			ocWriteJSON(w, map[string]any{"data": map[string]any{"id": "msg_user"}})
			close(prompted)
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/"+sessionID+"/interrupt":
			select {
			case interrupted <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			_, _ = fmt.Fprint(w, ": connected\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	p := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL, Password: password})
	done := make(chan error, 1)
	go func() {
		_, _, _, err := p.Send(context.Background(), SendParams{ThreadID: "thr", CWD: t.TempDir(), Prompt: "hi"}, func(StreamEvent) {})
		done <- err
	}()
	select {
	case <-prompted:
	case err := <-done:
		t.Fatalf("Send returned before prompting: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("turn never prompted")
	}
	_ = p.Close()
	select {
	case err := <-done:
		if !errors.Is(err, errProviderClosed) {
			t.Fatalf("Send error = %v, want errProviderClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Send did not return after Close")
	}
	select {
	case <-interrupted:
	default:
		t.Fatal("Close left the run executing on the server")
	}
}
