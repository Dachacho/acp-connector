package httpapi

import (
	"context"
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

// securityRequest drives ServeHTTP directly with an explicit remote address.
func securityRequest(s *Server, method, target, remote string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1:7337"+target, nil)
	req.RemoteAddr = remote
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	env := newTestEnv(t, "supersecret-token")
	cases := []struct {
		name, method, target, host string
		headers                    map[string]string
		want                       int
	}{
		{name: "static", method: http.MethodGet, target: "/", want: http.StatusOK},
		{name: "api ok", method: http.MethodGet, target: "/api/health", headers: map[string]string{"Authorization": "Bearer supersecret-token"}, want: http.StatusOK},
		{name: "api unauthorized", method: http.MethodGet, target: "/api/health", want: http.StatusUnauthorized},
		{name: "rebound host", method: http.MethodGet, target: "/", host: "evil.example", want: http.StatusMisdirectedRequest},
		{name: "cross site", method: http.MethodPost, target: "/api/threads", headers: map[string]string{"Origin": "http://evil.example"}, want: http.StatusForbidden},
		{name: "mcp unauthorized", method: http.MethodPost, target: "/mcp", want: http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1:7337"+tc.target, nil)
			if tc.host != "" {
				req.Host = tc.host
			}
			req.RemoteAddr = "127.0.0.1:5555"
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}
			rec := httptest.NewRecorder()
			env.server.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			for header, want := range map[string]string{
				"X-Frame-Options":         "DENY",
				"Content-Security-Policy": "frame-ancestors 'none'",
				"X-Content-Type-Options":  "nosniff",
			} {
				if got := rec.Header().Get(header); got != want {
					t.Errorf("%s = %q, want %q", header, got, want)
				}
			}
		})
	}
}

func TestQueryTokenOnlyForStreamsAndAttachments(t *testing.T) {
	const token = "supersecret-token"
	env := newTestEnv(t, token)
	thread := env.createThread(t, map[string]any{"title": "q", "cwd": t.TempDir()})

	cases := []struct {
		name, method, target string
		want                 int
	}{
		{"list threads via query", http.MethodGet, "/api/threads?token=" + token, http.StatusUnauthorized},
		{"health via query", http.MethodGet, "/api/health?token=" + token, http.StatusUnauthorized},
		{"cancel via query", http.MethodPost, "/api/threads/" + thread.ID + "/cancel?token=" + token, http.StatusUnauthorized},
		{"events via POST", http.MethodPost, "/api/threads/" + thread.ID + "/events?token=" + token, http.StatusUnauthorized},
		{"attachment via query", http.MethodGet, "/api/threads/" + thread.ID + "/attachments/missing?token=" + token, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := securityRequest(env.server, tc.method, tc.target, "127.0.0.1:5555", nil)
			if rec.Code != tc.want {
				t.Fatalf("%s %s = %d, want %d", tc.method, tc.target, rec.Code, tc.want)
			}
		})
	}

	// The SSE stream accepts the query token (EventSource cannot set headers).
	sse := env.openSSEFrom(t, thread.ID, 0)
	sse.closer()

	// The header keeps working everywhere.
	rec := securityRequest(env.server, http.MethodGet, "/api/threads", "127.0.0.1:5555",
		map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != http.StatusOK {
		t.Fatalf("list threads via bearer = %d, want 200", rec.Code)
	}
}

func TestQueryTokenAllowedPaths(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/api/threads/t1/events", true},
		{http.MethodGet, "/api/threads/t1/attachments/a1", true},
		{http.MethodHead, "/api/threads/t1/events", false},
		{http.MethodPost, "/api/threads/t1/attachments/a1", false},
		{http.MethodGet, "/api/threads", false},
		{http.MethodGet, "/api/threads/t1", false},
		{http.MethodGet, "/api/threads/t1/events/extra", false},
		{http.MethodGet, "/api/threads//events", false},
		{http.MethodGet, "/api/threads/../events", false},
		{http.MethodGet, "/api/threads/t1/attachments/", false},
		{http.MethodGet, "/api/file", false},
		{http.MethodGet, "/api/image", true},
		{http.MethodPost, "/api/image", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, "http://127.0.0.1:7337/", nil)
		req.URL.Path = tc.path
		if got := queryTokenAllowed(req); got != tc.want {
			t.Errorf("queryTokenAllowed(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

func TestBearerBruteForceThrottled(t *testing.T) {
	const token = "supersecret-token"
	env := newTestEnv(t, token)
	now := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	env.server.authFailures.mu.Lock()
	env.server.authFailures.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	env.server.authFailures.mu.Unlock()
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	const attacker = "192.0.2.7:4000"
	bearer := func(value string) map[string]string { return map[string]string{"Authorization": "Bearer " + value} }

	for i := 0; i < authFailureLimit; i++ {
		rec := securityRequest(env.server, http.MethodGet, "/api/health", attacker, bearer(fmt.Sprintf("guess-%d", i)))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("guess %d = %d, want 401", i, rec.Code)
		}
	}
	rec := securityRequest(env.server, http.MethodGet, "/api/health", attacker, bearer("guess-final"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after %d failures = %d, want 429", authFailureLimit, rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %q, want 60", got)
	}
	// Even the right token is refused while blocked.
	if rec := securityRequest(env.server, http.MethodGet, "/api/health", attacker, bearer(token)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("correct token while blocked = %d, want 429", rec.Code)
	}
	// Other clients are unaffected.
	if rec := securityRequest(env.server, http.MethodGet, "/api/health", "192.0.2.8:4000", bearer(token)); rec.Code != http.StatusOK {
		t.Fatalf("other client = %d, want 200", rec.Code)
	}

	advance(authBlockDuration)
	if rec := securityRequest(env.server, http.MethodGet, "/api/health", attacker, bearer(token)); rec.Code != http.StatusOK {
		t.Fatalf("after block expires = %d, want 200", rec.Code)
	}
}

func TestBearerThrottleIgnoresMissingAndRepeatedTokens(t *testing.T) {
	env := newTestEnv(t, "supersecret-token")
	const client = "192.0.2.9:4000"
	for i := 0; i < 3*authFailureLimit; i++ {
		// A fresh browser with no token, and one replaying the same stale
		// token across its boot requests, are not guessing.
		if rec := securityRequest(env.server, http.MethodGet, "/api/health", client, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("no token #%d = %d, want 401", i, rec.Code)
		}
		if rec := securityRequest(env.server, http.MethodGet, "/api/health", client,
			map[string]string{"Authorization": "Bearer stale-token"}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("stale token #%d = %d, want 401", i, rec.Code)
		}
	}
	if rec := securityRequest(env.server, http.MethodGet, "/api/health", client,
		map[string]string{"Authorization": "Bearer supersecret-token"}); rec.Code != http.StatusOK {
		t.Fatalf("correct token = %d, want 200", rec.Code)
	}
}

func TestAuthLimiterBounded(t *testing.T) {
	l := newAuthLimiter()
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	for i := 0; i < 4*authMaxClients; i++ {
		l.fail(fmt.Sprintf("10.%d.%d.%d", i>>16&0xff, i>>8&0xff, i&0xff), "x")
	}
	l.mu.Lock()
	size := len(l.clients)
	l.mu.Unlock()
	if size > authMaxClients+1 {
		t.Fatalf("limiter tracks %d clients, want <= %d", size, authMaxClients+1)
	}
	// Overflowing clients share a bucket that still throttles.
	for i := 0; i < authFailureLimit; i++ {
		l.fail("203.0.113.1", fmt.Sprintf("guess-%d", i))
	}
	if _, blocked := l.blocked("203.0.113.1"); !blocked {
		t.Fatal("overflow client not throttled")
	}
	// Once windows lapse, stale entries are pruned to make room.
	now = now.Add(2 * authFailureWindow)
	l.fail("198.51.100.1", "x")
	l.mu.Lock()
	_, tracked := l.clients["198.51.100.1"]
	l.mu.Unlock()
	if !tracked {
		t.Fatal("expired entries were not pruned for a new client")
	}
}

func TestAuthClientKey(t *testing.T) {
	cases := map[string]string{
		"192.0.2.1:1234":              "192.0.2.1",
		"[2001:db8:1:2:3:4:5:6]:1234": "2001:db8:1:2::/64",
		"[2001:db8:1:2:ff::1]:99":     "2001:db8:1:2::/64",
		"[fe80::1%en0]:1":             "fe80::/64",
	}
	for in, want := range cases {
		if got := authClientKey(in); got != want {
			t.Errorf("authClientKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestCancelParentCancelsDelegatedTasks covers F14: Stop on a parent halts the
// delegated children it started, but not another thread's tasks.
func TestCancelParentCancelsDelegatedTasks(t *testing.T) {
	env := newTestEnv(t, "")
	started, _ := blockingSend(t, env)
	newParent := func(title string) store.Thread {
		return env.createThread(t, map[string]any{
			"title":    title,
			"cwd":      t.TempDir(),
			"provider": store.ProviderOpenCode,
			"model":    store.DefaultOpenCodeModel,
		})
	}
	parent := newParent("parent")
	other := newParent("other")

	first := delegateDirect(t, env, parent.ID, "first")
	second := delegateDirect(t, env, parent.ID, "second")
	unrelated := delegateDirect(t, env, other.ID, "unrelated")
	for range 3 {
		waitDelegateStarted(t, started)
	}

	resp := env.do(t, http.MethodPost, "/api/threads/"+parent.ID+"/cancel", nil, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel = %d, want 202", resp.StatusCode)
	}

	for _, id := range []string{first.TaskID, second.TaskID} {
		waitDelegateDone(t, env, id)
		status, err := env.server.TaskResult(context.Background(), id)
		if err != nil {
			t.Fatalf("TaskResult(%s): %v", id, err)
		}
		if status.Status != "cancelled" {
			t.Fatalf("child %s status = %q, want cancelled", id, status.Status)
		}
	}
	env.server.mu.Lock()
	otherTask := env.server.tasks[unrelated.TaskID]
	env.server.mu.Unlock()
	if otherTask == nil || !otherTask.active() {
		t.Fatal("unrelated thread's delegated task was cancelled")
	}
}

// TestNativeMirrorsScopedPerParent: providers only make subagent ids unique
// per session, so two parents reusing an id must get separate mirrors, and
// concurrent updates to one mirror must not race (run with -race).
func TestNativeMirrorsScopedPerParent(t *testing.T) {
	env := newTestEnv(t, "")
	newParent := func(title string) *store.Thread {
		thread := env.createThread(t, map[string]any{"title": title, "cwd": t.TempDir(), "provider": store.ProviderACP})
		return &thread
	}
	a, b := newParent("a"), newParent("b")
	event := func(title, toolID string) provider.StreamEvent {
		return provider.StreamEvent{
			Type:         provider.EventSubagent,
			ToolID:       "subagent-1",
			ToolName:     title,
			SubagentTool: &provider.SubagentToolUpdate{ID: toolID, Name: "read", Status: "completed"},
		}
	}

	childA, _ := env.server.mirrorNativeSubagent(a, store.ProviderACP, event("Researcher", "seed-a"))
	childB, _ := env.server.mirrorNativeSubagent(b, store.ProviderACP, event("Researcher", "seed-b"))
	if childA == "" || childB == "" {
		t.Fatalf("mirror thread ids = %q, %q; want both set", childA, childB)
	}
	if childA == childB {
		t.Fatalf("parents %s and %s share mirror thread %s", a.ID, b.ID, childA)
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			title := fmt.Sprintf("Researcher %d", i%2)
			got, _ := env.server.mirrorNativeSubagent(a, store.ProviderACP, event(title, fmt.Sprintf("tool-%d", i)))
			if got != childA {
				t.Errorf("update %d landed on %q, want %q", i, got, childA)
			}
		}()
	}
	wg.Wait()

	env.server.finishNativeMirrors(a.ID)
	env.server.mu.Lock()
	remaining := len(env.server.nativeMirrors)
	_, bLive := env.server.nativeMirrors[nativeMirrorKey(b.ID, "subagent-1")]
	env.server.mu.Unlock()
	if remaining != 1 || !bLive {
		t.Fatalf("after finishing parent a: %d mirrors (b live=%v), want only b's", remaining, bLive)
	}
	env.server.finishNativeMirrors(b.ID)

	for _, id := range []string{childA, childB} {
		thread, err := env.store.GetThread(id)
		if err != nil {
			t.Fatalf("GetThread(%s): %v", id, err)
		}
		if thread.Status == store.StatusRunning {
			t.Fatalf("mirror thread %s still running", id)
		}
		if !strings.HasPrefix(thread.Title, "Researcher") {
			t.Fatalf("mirror thread %s title = %q", id, thread.Title)
		}
	}
}
