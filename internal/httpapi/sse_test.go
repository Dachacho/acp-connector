package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Dachacho/acp-connector/internal/store"
)

// sseConnectedRecorder signals when the handler flushes its first SSE frame,
// so the test can tell a live subscription from a pending handler without
// sleeping.
type sseConnectedRecorder struct {
	*httptest.ResponseRecorder
	connected chan struct{}
	once      sync.Once
}

func (w *sseConnectedRecorder) Flush() {
	w.ResponseRecorder.Flush()
	w.once.Do(func() { close(w.connected) })
}

type handlerSSEStream struct {
	cancel context.CancelFunc
	done   chan struct{}
	rec    *sseConnectedRecorder
}

// openHandlerSSE invokes the server handler directly in a goroutine and waits
// until the SSE subscription is connected and streaming.
func openHandlerSSE(t *testing.T, srv *Server, baseURL, threadID string) *handlerSSEStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, baseURL+"/api/threads/"+threadID+"/events", nil)
	req.Host = "localhost"
	req = req.WithContext(ctx)
	rec := &sseConnectedRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		connected:        make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.ServeHTTP(rec, req)
	}()
	select {
	case <-rec.connected:
	case <-done:
		cancel()
		t.Fatalf("SSE handler returned before connecting: status=%d body=%s", rec.Code, rec.Body.String())
	}
	return &handlerSSEStream{cancel: cancel, done: done, rec: rec}
}

func (s *handlerSSEStream) close() {
	s.cancel()
	<-s.done
}

func TestSSEClientCap(t *testing.T) {
	const capLimit = 3
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	env.server.sseMaxClients = capLimit

	streams := make([]*handlerSSEStream, 0, capLimit)
	for i := 0; i < capLimit; i++ {
		streams = append(streams, openHandlerSSE(t, env.server, env.ts.URL, thread.ID))
	}
	defer func() {
		for _, stream := range streams {
			stream.close()
		}
	}()

	// The next subscriber exceeds the cap and is rejected with 503.
	req := httptest.NewRequest(http.MethodGet, env.ts.URL+"/api/threads/"+thread.ID+"/events", nil)
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	env.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("over-cap SSE status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if got := rec.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("over-cap Retry-After = %q, want 5", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload["error"] == nil {
		t.Fatalf("over-cap body = %q (err %v), want JSON error", rec.Body.String(), err)
	}

	// Disconnecting one stream frees its slot for a new subscriber.
	streams[0].close()
	streams = streams[1:]
	replacement := openHandlerSSE(t, env.server, env.ts.URL, thread.ID)
	streams = append(streams, replacement)
	if replacement.rec.Code != http.StatusOK {
		t.Fatalf("replacement SSE status = %d, want %d", replacement.rec.Code, http.StatusOK)
	}
}
