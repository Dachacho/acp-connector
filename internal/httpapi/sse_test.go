package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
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

func TestSSEHeartbeatFrameFormat(t *testing.T) {
	const want = "event: ping\ndata: {}\n\n"
	if got := string(sseHeartbeatFrame); got != want {
		t.Fatalf("heartbeat frame = %q, want %q", got, want)
	}
}

// sseFlushWriter is a concurrency-safe ResponseWriter that signals each Flush,
// so tests can observe streamed output without polling with sleeps.
type sseFlushWriter struct {
	mu      sync.Mutex
	header  http.Header
	body    bytes.Buffer
	flushed chan struct{}
}

func newSSEFlushWriter() *sseFlushWriter {
	return &sseFlushWriter{header: make(http.Header), flushed: make(chan struct{}, 256)}
}

func (w *sseFlushWriter) Header() http.Header { return w.header }
func (w *sseFlushWriter) WriteHeader(int)     {}

func (w *sseFlushWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}

func (w *sseFlushWriter) Flush() {
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func (w *sseFlushWriter) snapshot() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}

func openSSEWriterStream(t *testing.T, srv *Server, baseURL, threadID string) (*sseFlushWriter, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, baseURL+"/api/threads/"+threadID+"/events", nil)
	req.Host = "localhost"
	req = req.WithContext(ctx)
	writer := newSSEFlushWriter()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.ServeHTTP(writer, req)
	}()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-writer.flushed:
			if strings.HasPrefix(writer.snapshot(), ": connected") {
				return writer, cancel, done
			}
		case <-done:
			cancel()
			t.Fatal("SSE handler returned before connecting")
		case <-deadline:
			cancel()
			t.Fatal("SSE handler never flushed the connected frame")
		}
	}
}

func TestSSEBurstDrainDeliversFramesInOrder(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	writer, cancel, done := openSSEWriterStream(t, env.server, env.ts.URL, thread.ID)
	defer func() {
		cancel()
		<-done
	}()

	const total = 64
	h := env.server.hubFor(thread.ID)
	for i := 0; i < total; i++ {
		h.publish(provider.StreamEvent{
			Type:     provider.EventTextDelta,
			ThreadID: thread.ID,
			Text:     fmt.Sprintf("burst-%02d", i),
		})
	}
	lastText := fmt.Sprintf(`"text":"burst-%02d"`, total-1)
	deadline := time.After(5 * time.Second)
	for !strings.Contains(writer.snapshot(), lastText) {
		select {
		case <-writer.flushed:
		case <-done:
			t.Fatal("SSE handler returned before draining the burst")
		case <-deadline:
			t.Fatalf("timed out waiting for the burst; got %q", writer.snapshot())
		}
	}

	var got []string
	for _, line := range strings.Split(writer.snapshot(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event provider.StreamEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatalf("decode SSE data %q: %v", line, err)
		}
		if event.Type == provider.EventTextDelta && event.Text != "" {
			got = append(got, event.Text)
		}
	}
	if len(got) != total {
		t.Fatalf("delivered %d text deltas, want %d: %v", len(got), total, got)
	}
	for i, text := range got {
		if want := fmt.Sprintf("burst-%02d", i); text != want {
			t.Fatalf("frame %d = %q, want %q", i, text, want)
		}
	}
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
