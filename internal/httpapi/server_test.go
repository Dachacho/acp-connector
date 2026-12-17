package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dachacho/ramen/internal/mcp"
	"github.com/Dachacho/ramen/internal/provider"
	"github.com/Dachacho/ramen/internal/store"
)

// --- fake provider ------------------------------------------------------

type fakeProvider struct {
	name         string
	models       []provider.ModelInfo
	capabilities provider.Capabilities

	mu          sync.Mutex
	calls       []provider.SendParams
	cancel      []string
	modelsErr   error
	modelsPanic bool
	commands    []provider.CommandInfo
	tier        *provider.TierInfo
	quota       *provider.QuotaInfo
	quotaErr    error
	send        func(context.Context, provider.SendParams, func(provider.StreamEvent)) (string, string, []string, error)
	watch       func(context.Context, string, string, string, func(provider.StreamEvent)) (string, []string, error)
	answer      func(context.Context, string, string, provider.QuestionReply) error
}

func newFakeProvider(name string, models []provider.ModelInfo) *fakeProvider {
	caps := provider.Capabilities{}
	switch name {
	case store.ProviderACP:
		caps.SupportsMCP = true
	case store.ProviderCodex:
		caps.PersistentSessions = true
		caps.SupportsImages = true
	}
	return &fakeProvider{name: name, models: models, capabilities: caps}
}

func (f *fakeProvider) Name() string { return f.name }

func (f *fakeProvider) Capabilities() provider.Capabilities {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.capabilities
}

func (f *fakeProvider) setCapabilities(caps provider.Capabilities) {
	f.mu.Lock()
	f.capabilities = caps
	f.mu.Unlock()
}

func (f *fakeProvider) Models(context.Context, string) ([]provider.ModelInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.modelsPanic {
		panic("models boom")
	}
	if f.modelsErr != nil {
		return nil, f.modelsErr
	}
	return append([]provider.ModelInfo(nil), f.models...), nil
}

func (f *fakeProvider) setModelsPanic(panics bool) {
	f.mu.Lock()
	f.modelsPanic = panics
	f.mu.Unlock()
}

func (f *fakeProvider) setModels(models []provider.ModelInfo, err error) {
	f.mu.Lock()
	f.models = models
	f.modelsErr = err
	f.mu.Unlock()
}

func (f *fakeProvider) Send(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, p)
	send := f.send
	f.mu.Unlock()

	if send != nil {
		return send(ctx, p, emit)
	}

	emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "hello "})
	emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "world"})
	return f.name + "-session", "hello world", []string{"read: ok"}, nil
}

func (f *fakeProvider) Cancel(_ context.Context, sessionID string) error {
	f.mu.Lock()
	f.cancel = append(f.cancel, sessionID)
	f.mu.Unlock()
	return nil
}

// WatchSession lets tests exercise mirrored child sessions: the orchestrator
// type-asserts the optional provider.SessionWatcher capability.
func (f *fakeProvider) WatchSession(ctx context.Context, sessionID, threadID, model string, emit func(provider.StreamEvent)) (string, []string, error) {
	f.mu.Lock()
	watch := f.watch
	f.mu.Unlock()
	if watch == nil {
		return "", nil, nil
	}
	return watch(ctx, sessionID, threadID, model, emit)
}

func (f *fakeProvider) setWatch(fn func(context.Context, string, string, string, func(provider.StreamEvent)) (string, []string, error)) {
	f.mu.Lock()
	f.watch = fn
	f.mu.Unlock()
}

// AnswerQuestion lets tests exercise provider-originated prompts.
func (f *fakeProvider) AnswerQuestion(ctx context.Context, sessionID, questionID string, reply provider.QuestionReply) error {
	f.mu.Lock()
	answer := f.answer
	f.mu.Unlock()
	if answer == nil {
		return nil
	}
	return answer(ctx, sessionID, questionID, reply)
}

func (f *fakeProvider) setAnswer(fn func(context.Context, string, string, provider.QuestionReply) error) {
	f.mu.Lock()
	f.answer = fn
	f.mu.Unlock()
}

func (f *fakeProvider) Close() error { return nil }

func (f *fakeProvider) Commands() []provider.CommandInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	commands := make([]provider.CommandInfo, len(f.commands))
	copy(commands, f.commands)
	return commands
}

func (f *fakeProvider) Tier() *provider.TierInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tier == nil {
		return nil
	}
	copied := *f.tier
	return &copied
}

func (f *fakeProvider) setCommands(commands []provider.CommandInfo) {
	f.mu.Lock()
	f.commands = append([]provider.CommandInfo(nil), commands...)
	f.mu.Unlock()
}

func (f *fakeProvider) setTier(tier *provider.TierInfo) {
	f.mu.Lock()
	if tier == nil {
		f.tier = nil
	} else {
		copied := *tier
		f.tier = &copied
	}
	f.mu.Unlock()
}

// Quota lets tests exercise the usage API's quota enrichment. A nil quota with
// no error models a provider that has nothing to report (signed out).
func (f *fakeProvider) Quota(context.Context) (*provider.QuotaInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.quotaErr != nil {
		return nil, f.quotaErr
	}
	if f.quota == nil {
		return nil, nil
	}
	copied := *f.quota
	copied.Windows = append([]provider.QuotaWindow(nil), f.quota.Windows...)
	copied.Budgets = append([]provider.QuotaBudget(nil), f.quota.Budgets...)
	return &copied, nil
}

func (f *fakeProvider) setQuota(quota *provider.QuotaInfo, err error) {
	f.mu.Lock()
	f.quotaErr = err
	if quota == nil {
		f.quota = nil
	} else {
		copied := *quota
		copied.Windows = append([]provider.QuotaWindow(nil), quota.Windows...)
		copied.Budgets = append([]provider.QuotaBudget(nil), quota.Budgets...)
		f.quota = &copied
	}
	f.mu.Unlock()
}

func (f *fakeProvider) setSend(fn func(context.Context, provider.SendParams, func(provider.StreamEvent)) (string, string, []string, error)) {
	f.mu.Lock()
	f.send = fn
	f.mu.Unlock()
}

func (f *fakeProvider) lastCall(t *testing.T) provider.SendParams {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("fake provider received no Send calls")
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeProvider) cancelled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancel...)
}

// --- test environment ---------------------------------------------------

type testEnv struct {
	server   *Server
	ts       *httptest.Server
	store    *store.Store
	opencode *fakeProvider
	acp      *fakeProvider
	token    string
}

func newTestEnv(t *testing.T, token string) *testEnv {
	t.Helper()
	return newTestEnvWith(t, token, nil)
}

// newTestEnvWith allows tests to override Config fields (project roots, folder
// picker) before the server starts, keeping handler reads race-free.
func newTestEnvWith(t *testing.T, token string, configure func(*Config)) *testEnv {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	opencode := newFakeProvider(store.ProviderOpenCode, []provider.ModelInfo{
		{Provider: store.ProviderOpenCode, ID: store.DefaultOpenCodeModel, Label: "DeepSeek V4.1 Flash"},
	})
	acp := newFakeProvider(store.ProviderACP, []provider.ModelInfo{
		{Provider: store.ProviderACP, ID: store.DefaultACPModel, Label: "Gemini 4 Neon"},
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	cfg := Config{
		Store: st,
		Providers: map[string]provider.Provider{
			store.ProviderOpenCode: opencode,
			store.ProviderACP:      acp,
		},
		Token:          token,
		MCPBaseURL:     "http://" + listener.Addr().String(),
		WorktreeRoot:   t.TempDir(),
		AttachmentsDir: t.TempDir(),
	}
	if configure != nil {
		configure(&cfg)
	}

	srv := New(cfg)

	ts := httptest.NewUnstartedServer(srv)
	_ = ts.Listener.Close()
	ts.Listener = listener
	ts.Start()

	t.Cleanup(func() {
		srv.Close()
		ts.Close()
		_ = st.Close()
	})

	return &testEnv{server: srv, ts: ts, store: st, opencode: opencode, acp: acp, token: token}
}

func (e *testEnv) do(t *testing.T, method, path string, body any, token string) *http.Response {
	t.Helper()
	return e.doWithHeaders(t, method, path, body, token, nil)
}

// doWithHeaders is do plus extra request headers (Origin, Sec-Fetch-Site, ...).
func (e *testEnv) doWithHeaders(t *testing.T, method, path string, body any, token string, headers map[string]string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// doRaw sends a literal body with an explicit Content-Type (empty = omit).
func (e *testEnv) doRaw(t *testing.T, method, path, contentType, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, e.ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new raw request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// mcpPath returns the authenticated /mcp request path for a thread.
func (e *testEnv) mcpPath(threadID string) string {
	return strings.TrimPrefix(e.server.mcpURL(threadID), e.server.mcpBase)
}

func decodeResponse[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer resp.Body.Close()
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return out
}

func (e *testEnv) createThread(t *testing.T, body map[string]any) store.Thread {
	t.Helper()
	resp := e.do(t, http.MethodPost, "/api/threads", body, e.token)
	if resp.StatusCode != http.StatusCreated {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create thread status = %d: %s", resp.StatusCode, payload)
	}
	out := decodeResponse[struct {
		Thread store.Thread `json:"thread"`
	}](t, resp)
	return out.Thread
}

func (e *testEnv) openSSE(t *testing.T, threadID string) (*bufio.Scanner, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	target := fmt.Sprintf("%s/api/threads/%s/events", e.ts.URL, url.PathEscape(threadID))
	if e.token != "" {
		target += "?token=" + url.QueryEscape(e.token)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		cancel()
		t.Fatalf("new sse request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open sse: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		t.Fatalf("sse status = %d: %s", resp.StatusCode, payload)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), ": connected") {
			return scanner, func() {
				cancel()
				_ = resp.Body.Close()
			}
		}
	}
	err = scanner.Err()
	cancel()
	_ = resp.Body.Close()
	t.Fatalf("sse closed before connected: %v", err)
	return nil, nil
}

func readUntil(t *testing.T, scanner *bufio.Scanner, stop func(provider.StreamEvent) bool) []provider.StreamEvent {
	t.Helper()
	events := make([]provider.StreamEvent, 0, 8)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event provider.StreamEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatalf("decode sse event %q: %v", line, err)
		}
		events = append(events, event)
		if stop(event) {
			return events
		}
	}
	t.Fatalf("sse stream ended before expected event: %v", scanner.Err())
	return nil
}

func isDone(event provider.StreamEvent) bool {
	return event.Type == provider.EventDone || event.Type == provider.EventError
}

// --- tests --------------------------------------------------------------

func TestStaticAssets(t *testing.T) {
	env := newTestEnv(t, "")

	tests := []struct {
		path        string
		contentType string
		want        string
	}{
		{path: "/", contentType: "text/html", want: "<!DOCTYPE html>"},
		{path: "/js/main.js", contentType: "text/javascript", want: "boot"},
		{path: "/style.css", contentType: "text/css", want: ":root"},
		{path: "/fonts/geist.woff2", contentType: "font/woff2", want: "wOF2"},
		{path: "/fonts/jetbrains-mono.woff2", contentType: "font/woff2", want: "wOF2"},
	}
	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			resp := env.do(t, http.MethodGet, tc.path, nil, "")
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Type"); !strings.Contains(got, tc.contentType) {
				t.Errorf("content-type = %q, want %q", got, tc.contentType)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if !strings.Contains(string(body), tc.want) {
				t.Errorf("body missing %q", tc.want)
			}
		})
	}
}

// The mux normalizes dot-segments before the handler runs, so exercise the
// static handler directly with hostile paths to prove traversal is rejected.
func TestStaticPathTraversal(t *testing.T) {
	env := newTestEnv(t, "")

	for _, path := range []string{
		"/js/../index.html",
		"/js/state.js/extra",
		"/js/",
		"/js/nested/state.js",
		"/js/state.css",
		"/app.js",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
		req.URL.Path = path
		rec := httptest.NewRecorder()
		env.server.handleStatic(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestHealthAndModels(t *testing.T) {
	env := newTestEnv(t, "")

	health := decodeResponse[struct {
		OK        bool             `json:"ok"`
		RSSMB     float64          `json:"rssMB"`
		Providers []providerHealth `json:"providers"`
	}](t, env.do(t, http.MethodGet, "/api/health", nil, ""))
	if !health.OK {
		t.Error("health.ok = false, want true")
	}
	if health.RSSMB <= 0 {
		t.Errorf("health.rssMB = %v, want > 0", health.RSSMB)
	}
	if len(health.Providers) != 2 {
		t.Fatalf("providers = %v, want 2", health.Providers)
	}
	if health.Providers[0].Name != store.ProviderACP || !health.Providers[0].OK {
		t.Errorf("first provider = %+v, want acp ok", health.Providers[0])
	}

	models := decodeResponse[struct {
		Models []provider.ModelInfo `json:"models"`
	}](t, env.do(t, http.MethodGet, "/api/models", nil, ""))
	if len(models.Models) != 2 {
		t.Fatalf("models = %+v, want 2", models.Models)
	}
	seen := map[string]bool{}
	for _, model := range models.Models {
		seen[model.Provider] = true
	}
	if !seen[store.ProviderACP] || !seen[store.ProviderOpenCode] {
		t.Errorf("models missing a provider: %+v", models.Models)
	}
}

func TestThreadCRUD(t *testing.T) {
	env := newTestEnv(t, "")
	cwd := t.TempDir()

	thread := env.createThread(t, map[string]any{
		"title":    "First",
		"cwd":      cwd,
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	if thread.Title != "First" || thread.CWD != cwd {
		t.Fatalf("created thread = %+v", thread)
	}

	list := decodeResponse[struct {
		Threads []store.Thread `json:"threads"`
	}](t, env.do(t, http.MethodGet, "/api/threads", nil, ""))
	if len(list.Threads) != 1 || list.Threads[0].ID != thread.ID {
		t.Fatalf("thread list = %+v", list.Threads)
	}

	detail := decodeResponse[struct {
		Thread   store.Thread    `json:"thread"`
		Messages []store.Message `json:"messages"`
		Children []store.Thread  `json:"children"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if detail.Thread.ID != thread.ID || len(detail.Messages) != 0 || len(detail.Children) != 0 {
		t.Fatalf("thread detail = %+v", detail)
	}

	t.Run("patch snake_case", func(t *testing.T) {
		resp := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{
			"title":           "Renamed",
			"active_provider": store.ProviderACP,
			"active_model":    store.DefaultACPModel,
		}, "")
		patched := decodeResponse[struct {
			Thread store.Thread `json:"thread"`
		}](t, resp)
		if patched.Thread.Title != "Renamed" || patched.Thread.ActiveProvider != store.ProviderACP {
			t.Fatalf("patched = %+v", patched.Thread)
		}
	})

	t.Run("patch camelCase", func(t *testing.T) {
		resp := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{
			"activeProvider": store.ProviderOpenCode,
			"activeModel":    "opencode-go/deepseek-v4-pro",
		}, "")
		patched := decodeResponse[struct {
			Thread store.Thread `json:"thread"`
		}](t, resp)
		if patched.Thread.ActiveProvider != store.ProviderOpenCode ||
			patched.Thread.ActiveModel != "opencode-go/deepseek-v4-pro" {
			t.Fatalf("patched = %+v", patched.Thread)
		}
	})

	resp := env.do(t, http.MethodDelete, "/api/threads/"+thread.ID, nil, "")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", resp.StatusCode)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get deleted status = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestMidThreadProviderSwitchAndHandoff(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title":    "Handoff",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	// First turn: OpenCode.
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":  "first question",
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	first := readUntil(t, scanner, isDone)
	if first[len(first)-1].Type != provider.EventDone {
		t.Fatalf("first turn ended with %+v", first[len(first)-1])
	}
	var sawText bool
	for _, event := range first {
		if event.Type == provider.EventTextDelta && event.Text != "" {
			sawText = true
		}
	}
	if !sawText {
		t.Fatal("no text_delta streamed on first turn")
	}
	if got := env.opencode.lastCall(t).Prompt; got != "first question" {
		t.Fatalf("first prompt = %q, want first question", got)
	}

	// Second turn: switch to ACP mid-thread. The transcript crosses providers.
	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":  "second question",
		"provider": store.ProviderACP,
		"model":    store.DefaultACPModel,
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	second := readUntil(t, scanner, isDone)
	if second[len(second)-1].Type != provider.EventDone {
		t.Fatalf("second turn ended with %+v", second[len(second)-1])
	}

	call := env.acp.lastCall(t)
	if !strings.HasPrefix(call.Prompt, "<context_handoff>") {
		t.Fatalf("acp prompt does not start with handoff:\n%s", call.Prompt)
	}
	for _, want := range []string{"first question", "hello world", "read: ok", "second question"} {
		if !strings.Contains(call.Prompt, want) {
			t.Errorf("handoff prompt missing %q:\n%s", want, call.Prompt)
		}
	}
	if call.Prompt[len(call.Prompt)-len("second question"):] != "second question" {
		t.Errorf("handoff prompt does not end with the new user turn:\n%s", call.Prompt)
	}
	if !strings.Contains(call.MCPURL, "/mcp?thread_id="+thread.ID) {
		t.Errorf("acp MCPURL = %q, want thread scoped /mcp", call.MCPURL)
	}
	if !strings.Contains(call.MCPURL, "key="+env.server.threadMCPKey(thread.ID)) {
		t.Errorf("acp MCPURL = %q, want the thread's mcp key", call.MCPURL)
	}

	stored, err := env.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if stored.ActiveProvider != store.ProviderACP {
		t.Errorf("active provider = %q, want acp", stored.ActiveProvider)
	}

	messages, err := env.store.ListMessages(thread.ID)
	if err != nil {
		t.Fatalf("list messages: %v", err)
	}
	roles := make([]string, 0, len(messages))
	for _, message := range messages {
		roles = append(roles, message.Role)
	}
	wantRoles := []string{
		store.RoleUser, store.RoleAssistant, store.RoleToolSummary,
		store.RoleUser, store.RoleAssistant, store.RoleToolSummary,
	}
	if strings.Join(roles, ",") != strings.Join(wantRoles, ",") {
		t.Fatalf("message roles = %v, want %v", roles, wantRoles)
	}
}

func TestSendMessageCamelCaseProviderSelection(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title":    "Camel",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":        "use the camel case selection",
		"activeProvider": store.ProviderACP,
		"activeModel":    store.DefaultACPModel,
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	events := readUntil(t, scanner, isDone)
	if events[len(events)-1].Type != provider.EventDone {
		t.Fatalf("turn ended with %+v", events[len(events)-1])
	}
	stored, err := env.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if stored.ActiveProvider != store.ProviderACP || stored.ActiveModel != store.DefaultACPModel {
		t.Fatalf("stored selection = %s/%s, want acp/%s", stored.ActiveProvider, stored.ActiveModel, store.DefaultACPModel)
	}
	if got := env.acp.lastCall(t).Model; got != store.DefaultACPModel {
		t.Errorf("acp model = %q, want %q", got, store.DefaultACPModel)
	}
}

func TestCancelTurn(t *testing.T) {
	env := newTestEnv(t, "")
	started := make(chan struct{})
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "working"})
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return "oc-cancel", "", nil, ctx.Err()
	})

	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "keep going",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Wait for the provider to actually start before cancelling.
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fake provider never started")
	}

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/cancel", nil, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	events := readUntil(t, scanner, isDone)
	last := events[len(events)-1]
	if last.Status != "cancelled" {
		t.Fatalf("terminal event = %+v, want cancelled", last)
	}

	// The cancel handler waits for the turn to release; the turn goroutine is
	// the only publisher of its terminal event, and it must happen exactly once.
	dones := 0
	for _, event := range events {
		if event.Type == provider.EventDone {
			dones++
		}
	}
	if dones != 1 {
		t.Fatalf("terminal done events = %d, want exactly 1", dones)
	}

	if len(env.opencode.cancelled()) == 0 {
		t.Fatal("provider.Cancel was not called")
	}

	stored, err := env.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if stored.Status != store.StatusIdle {
		t.Errorf("thread status = %q, want idle", stored.Status)
	}
}

func TestConcurrentThreadsRunTurnsInParallel(t *testing.T) {
	env := newTestEnv(t, "")

	const want = 2
	var (
		barrierMu sync.Mutex
		entered   int
		release   = make(chan struct{})
		releaseOn sync.Once
	)
	releaseAll := func() { releaseOn.Do(func() { close(release) }) }
	t.Cleanup(releaseAll) // never leave a turn goroutine stuck on failure

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		barrierMu.Lock()
		entered++
		full := entered == want
		barrierMu.Unlock()
		if full {
			releaseAll()
		}

		// Both turns must reach this point (i.e. be inside Send at the same
		// time) before either one is allowed to finish.
		select {
		case <-release:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}

		emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "parallel"})
		return p.ThreadID + "-session", "parallel " + p.ThreadID, nil, nil
	})

	threads := make([]store.Thread, 0, want)
	scanners := make([]*bufio.Scanner, 0, want)
	closers := make([]func(), 0, want)
	for i := 0; i < want; i++ {
		thread := env.createThread(t, map[string]any{
			"cwd":      t.TempDir(),
			"provider": store.ProviderOpenCode,
			"model":    store.DefaultOpenCodeModel,
		})
		scanner, closeSSE := env.openSSE(t, thread.ID)
		threads = append(threads, thread)
		scanners = append(scanners, scanner)
		closers = append(closers, closeSSE)
	}
	t.Cleanup(func() {
		for _, closeSSE := range closers {
			closeSSE()
		}
	})

	// Kick off both turns without waiting for either to finish.
	for _, thread := range threads {
		resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
			"content": "run in parallel",
		}, "")
		if resp.StatusCode != http.StatusAccepted {
			payload, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
		}
		resp.Body.Close()
	}

	for i, scanner := range scanners {
		events := readUntil(t, scanner, isDone)
		if last := events[len(events)-1]; last.Type != provider.EventDone {
			t.Fatalf("thread %d terminal event = %+v, want done", i, last)
		}
	}

	barrierMu.Lock()
	got := entered
	barrierMu.Unlock()
	if got != want {
		t.Fatalf("Send entered %d times, want %d", got, want)
	}
}

func TestSameThreadQueuesSecondTurn(t *testing.T) {
	env := newTestEnv(t, "")

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOn sync.Once
	releaseAll := func() { releaseOn.Do(func() { close(release) }) }
	t.Cleanup(releaseAll)

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		return p.ThreadID + "-session", "done", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "first",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first send status = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first turn never reached Send")
	}

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "second",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("second send status = %d, want 202", resp.StatusCode)
	}
	queued := decodeResponse[struct {
		Queued bool `json:"queued"`
		Item   struct {
			Content string `json:"content"`
		} `json:"item"`
	}](t, resp)
	if !queued.Queued || queued.Item.Content != "second" {
		t.Fatalf("second send payload = %+v, want queued second", queued)
	}

	releaseAll()
	// Both turns run; read past the first terminal event to the second.
	readUntil(t, scanner, isDone)
}

func TestAuthMiddleware(t *testing.T) {
	env := newTestEnv(t, "supersecret")

	resp := env.do(t, http.MethodGet, "/api/health", nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized health = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodGet, "/api/health", nil, "wrong")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token health = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodGet, "/api/health", nil, "supersecret")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer health = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// ?token= is reserved for SSE streams and attachments; other routes need
	// the Authorization header so the secret stays out of URLs and logs.
	resp = env.do(t, http.MethodGet, "/api/health?token=supersecret", nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("query token health = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	// Static assets stay public.
	resp = env.do(t, http.MethodGet, "/", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("static status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// MCP now requires the per-process secret even when no bearer token is set.
	initialize := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
	}
	resp = env.do(t, http.MethodPost, "/mcp", initialize, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated mcp initialize = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodPost, "/mcp?key=wrong", initialize, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong-key mcp initialize = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodPost, env.mcpPath("thr_auth"), initialize, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated mcp initialize = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// A thread's key does not authorize another thread, and the process
	// secret itself is never a valid key.
	other := strings.Replace(env.mcpPath("thr_auth"), "thread_id=thr_auth", "thread_id=thr_other", 1)
	resp = env.do(t, http.MethodPost, other, initialize, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-thread mcp initialize = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
	resp = env.do(t, http.MethodPost, "/mcp?thread_id=thr_auth&key="+env.server.mcpKey, initialize, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("process-secret mcp initialize = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	// EventSource authenticates with ?token.
	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	_, closeSSE := env.openSSE(t, thread.ID)
	closeSSE()
}

func TestCrossSiteRequestProtection(t *testing.T) {
	env := newTestEnv(t, "")
	body := map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	}

	tests := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{
			name:    "cross origin rejected",
			headers: map[string]string{"Origin": "https://evil.test"},
			want:    http.StatusForbidden,
		},
		{
			name:    "null origin rejected",
			headers: map[string]string{"Origin": "null"},
			want:    http.StatusForbidden,
		},
		{
			name:    "unparsable origin rejected",
			headers: map[string]string{"Origin": "http://[::1"},
			want:    http.StatusForbidden,
		},
		{
			name:    "same origin accepted",
			headers: map[string]string{"Origin": env.ts.URL},
			want:    http.StatusCreated,
		},
		{
			name:    "sec-fetch cross-site rejected",
			headers: map[string]string{"Sec-Fetch-Site": "cross-site"},
			want:    http.StatusForbidden,
		},
		{
			name:    "sec-fetch same-site rejected",
			headers: map[string]string{"Sec-Fetch-Site": "same-site"},
			want:    http.StatusForbidden,
		},
		{
			name:    "sec-fetch same-origin accepted",
			headers: map[string]string{"Sec-Fetch-Site": "same-origin"},
			want:    http.StatusCreated,
		},
		{
			name:    "sec-fetch none accepted",
			headers: map[string]string{"Sec-Fetch-Site": "none"},
			want:    http.StatusCreated,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := env.doWithHeaders(t, http.MethodPost, "/api/threads", body, "", tc.headers)
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				payload, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, tc.want, payload)
			}
		})
	}

	// MCP is state changing too: a cross-site call is rejected before auth.
	initialize := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}
	resp := env.doWithHeaders(t, http.MethodPost, env.mcpPath("thr_csrf"), initialize, "",
		map[string]string{"Origin": "https://evil.test"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site mcp status = %d, want 403", resp.StatusCode)
	}
}

func TestDecodeJSONStrictness(t *testing.T) {
	env := newTestEnv(t, "")
	cwd := t.TempDir()
	valid, err := json.Marshal(map[string]any{
		"cwd":      cwd,
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}

	tests := []struct {
		name        string
		contentType string
		body        string
		want        int
	}{
		{
			name:        "text/plain rejected",
			contentType: "text/plain",
			body:        string(valid),
			want:        http.StatusBadRequest,
		},
		{
			name: "missing content type rejected",
			body: string(valid),
			want: http.StatusBadRequest,
		},
		{
			name:        "charset parameter accepted",
			contentType: "application/json; charset=utf-8",
			body:        string(valid),
			want:        http.StatusCreated,
		},
		{
			name:        "trailing value rejected",
			contentType: "application/json",
			body:        string(valid) + "{}",
			want:        http.StatusBadRequest,
		},
		{
			name:        "null rejected",
			contentType: "application/json",
			body:        "null",
			want:        http.StatusBadRequest,
		},
		{
			name:        "empty body rejected",
			contentType: "application/json",
			body:        "",
			want:        http.StatusBadRequest,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := env.doRaw(t, http.MethodPost, "/api/threads", tc.contentType, tc.body)
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				payload, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, tc.want, payload)
			}
		})
	}
}

func TestCreateThreadValidation(t *testing.T) {
	worktreeRoot := t.TempDir()
	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.WorktreeRoot = worktreeRoot
	})

	tests := []struct {
		name string
		body map[string]any
	}{
		{name: "relative cwd", body: map[string]any{"cwd": "."}},
		{name: "empty cwd", body: map[string]any{"cwd": "   "}},
		{name: "cwd is a file", body: map[string]any{"cwd": writeTempFile(t)}},
		{name: "missing parent", body: map[string]any{"cwd": t.TempDir(), "parentThreadId": "thr_missing"}},
		{name: "snake missing parent", body: map[string]any{"cwd": t.TempDir(), "parent_thread_id": "thr_missing"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := env.do(t, http.MethodPost, "/api/threads", tc.body, "")
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				payload, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want 400: %s", resp.StatusCode, payload)
			}
		})
	}

	t.Run("invalid parent does not create a worktree", func(t *testing.T) {
		resp := env.do(t, http.MethodPost, "/api/threads", map[string]any{
			"cwd":            t.TempDir(),
			"parentThreadId": "thr_missing",
			"createWorktree": true,
			"branch":         "feature/orphan",
		}, "")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			payload, _ := io.ReadAll(resp.Body)
			t.Fatalf("status = %d, want 400: %s", resp.StatusCode, payload)
		}
		entries, err := os.ReadDir(worktreeRoot)
		if err != nil {
			t.Fatalf("read worktree root: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("worktree root has %d entries after a rejected create", len(entries))
		}
	})
}

func writeTempFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(path, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	return path
}

func TestPatchThreadValidation(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	tests := []struct {
		name string
		body map[string]any
	}{
		{name: "unknown provider", body: map[string]any{"active_provider": "bogus"}},
		{name: "unknown camel provider", body: map[string]any{"activeProvider": "bogus"}},
		{name: "blank title", body: map[string]any{"title": "   "}},
		{name: "forced running", body: map[string]any{"status": "running"}},
		{name: "unknown status", body: map[string]any{"status": "paused"}},
		{name: "blank model", body: map[string]any{"activeModel": "  "}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, tc.body, "")
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				payload, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want 400: %s", resp.StatusCode, payload)
			}
		})
	}

	// The resolved toggle still works.
	resp := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": true}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resolve status = %d, want 200", resp.StatusCode)
	}
	resolved := decodeResponse[struct {
		Thread store.Thread `json:"thread"`
	}](t, resp)
	if !resolved.Thread.Resolved {
		t.Fatal("resolved = false, want true")
	}

	// A provider switch during a running turn is refused with 409.
	started := make(chan struct{})
	returned := make(chan struct{})
	var startOnce, returnOnce sync.Once
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		startOnce.Do(func() { close(started) })
		<-ctx.Done()
		returnOnce.Do(func() { close(returned) })
		return p.ThreadID, "", nil, ctx.Err()
	})

	send := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "hold the turn",
	}, "")
	if send.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(send.Body)
		send.Body.Close()
		t.Fatalf("send status = %d: %s", send.StatusCode, payload)
	}
	send.Body.Close()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider never started")
	}

	switchResp := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{
		"active_provider": store.ProviderACP,
		"active_model":    store.DefaultACPModel,
	}, "")
	if switchResp.StatusCode != http.StatusConflict {
		payload, _ := io.ReadAll(switchResp.Body)
		switchResp.Body.Close()
		t.Fatalf("mid-turn provider switch = %d, want 409: %s", switchResp.StatusCode, payload)
	}
	switchResp.Body.Close()

	// Unrelated patches remain allowed while the turn runs.
	titleResp := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"title": "Renamed mid-turn"}, "")
	if titleResp.StatusCode != http.StatusOK {
		t.Fatalf("mid-turn title patch = %d, want 200", titleResp.StatusCode)
	}
	titleResp.Body.Close()

	cancel := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/cancel", nil, "")
	if cancel.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel status = %d, want 202", cancel.StatusCode)
	}
	cancel.Body.Close()

	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled provider never returned")
	}

	stored, err := env.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if stored.ActiveProvider != store.ProviderOpenCode {
		t.Errorf("active provider = %q, want opencode after rejected switch", stored.ActiveProvider)
	}
}

func TestDeleteThreadTreeCleansUpDescendants(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title": "Parent", "cwd": t.TempDir(),
		"provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	child := env.createThread(t, map[string]any{
		"title": "Child", "cwd": t.TempDir(),
		"provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
		"parentThreadId": parent.ID,
	})
	grandchild := env.createThread(t, map[string]any{
		"title": "Grandchild", "cwd": t.TempDir(),
		"provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
		"parentThreadId": child.ID,
	})

	resp := env.do(t, http.MethodDelete, "/api/threads/"+parent.ID, nil, "")
	if resp.StatusCode != http.StatusNoContent {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("delete status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	for _, id := range []string{parent.ID, child.ID, grandchild.ID} {
		resp := env.do(t, http.MethodGet, "/api/threads/"+id, nil, "")
		if resp.StatusCode != http.StatusNotFound {
			resp.Body.Close()
			t.Fatalf("get %s after tree delete = %d, want 404", id, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// A second delete is a clean 404, not a 500.
	resp = env.do(t, http.MethodDelete, "/api/threads/"+parent.ID, nil, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second delete status = %d, want 404", resp.StatusCode)
	}

	list := decodeResponse[struct {
		Threads []store.Thread `json:"threads"`
	}](t, env.do(t, http.MethodGet, "/api/threads", nil, ""))
	if len(list.Threads) != 0 {
		t.Fatalf("threads after tree delete = %+v, want none", list.Threads)
	}

	// hubFor must hand back a closed throwaway hub instead of resurrecting the
	// deleted thread's stream (a late ask_question defer does exactly this).
	env.server.mu.Lock()
	_, stored := env.server.hubs[parent.ID]
	env.server.mu.Unlock()
	if stored {
		t.Fatal("deleted thread still has a live hub")
	}
	sub := env.server.hubFor(parent.ID).subscribeFrom(0)
	select {
	case _, open := <-sub.events:
		if open {
			t.Fatal("deleted thread hub is still live")
		}
	default:
		t.Fatal("deleted thread hub subscription was not closed")
	}
}

func TestMCPDelegateTask(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title":    "Parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	call := func(t *testing.T, arguments map[string]any) map[string]any {
		t.Helper()
		resp := env.do(t, http.MethodPost, env.mcpPath(parent.ID), map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "delegate_task",
				"arguments": arguments,
			},
		}, "")
		return decodeResponse[map[string]any](t, resp)
	}

	body := call(t, map[string]any{
		"title": "Child",
		"task":  "do the work",
		"wait":  true,
	})
	status := toolStatus(t, body)
	if status.Status != "done" {
		t.Fatalf("delegate status = %+v, want done", status)
	}
	if status.Summary != "hello world" {
		t.Errorf("delegate summary = %q, want hello world", status.Summary)
	}
	if status.ChildThreadID == "" || status.TaskID == "" {
		t.Fatalf("delegate ids missing: %+v", status)
	}

	child, err := env.store.GetThread(status.ChildThreadID)
	if err != nil {
		t.Fatalf("get child thread: %v", err)
	}
	if child.ParentThreadID == nil || *child.ParentThreadID != parent.ID {
		t.Fatalf("child parent = %v, want %s", child.ParentThreadID, parent.ID)
	}

	messages, err := env.store.ListMessages(child.ID)
	if err != nil {
		t.Fatalf("child messages: %v", err)
	}
	if len(messages) < 3 || messages[0].Content != "do the work" || messages[1].Role != store.RoleAssistant {
		t.Fatalf("child transcript = %+v", messages)
	}

	// task_result returns the finished task even after wait returned.
	body = decodeResponse[map[string]any](t, env.do(t, http.MethodPost, env.mcpPath(parent.ID), map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "task_result",
			"arguments": map[string]any{"taskId": status.TaskID},
		},
	}, ""))
	if got := toolStatus(t, body); got.Status != "done" || got.Summary != "hello world" {
		t.Fatalf("task_result = %+v", got)
	}

	// A non-waiting task can be cancelled mid-run.
	returned := make(chan struct{})
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "still going"})
		<-ctx.Done()
		close(returned)
		return "oc-slow", "", nil, ctx.Err()
	})

	body = call(t, map[string]any{
		"title": "Slow child",
		"task":  "loop forever",
		"wait":  false,
	})
	running := toolStatus(t, body)
	if running.Status != "running" {
		t.Fatalf("non-waiting delegate = %+v, want running", running)
	}

	body = decodeResponse[map[string]any](t, env.do(t, http.MethodPost, env.mcpPath(parent.ID), map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "cancel_task",
			"arguments": map[string]any{"taskId": running.TaskID},
		},
	}, ""))
	if got := toolStatus(t, body); got.Status != "cancelled" {
		t.Fatalf("cancel_task = %+v, want cancelled", got)
	}

	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled child provider did not return")
	}

	body = decodeResponse[map[string]any](t, env.do(t, http.MethodPost, env.mcpPath(parent.ID), map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "task_result",
			"arguments": map[string]any{"taskId": running.TaskID},
		},
	}, ""))
	if got := toolStatus(t, body); got.Status != "cancelled" {
		t.Fatalf("task_result after cancel = %+v, want cancelled", got)
	}
}

func toolStatus(t *testing.T, body map[string]any) mcp.DelegateStatus {
	t.Helper()
	result, ok := body["result"].(map[string]any)
	if !ok {
		t.Fatalf("mcp response error: %v", body["error"])
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("mcp content = %v", result["content"])
	}
	first, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("mcp content[0] = %v", content[0])
	}
	text, _ := first["text"].(string)
	var status mcp.DelegateStatus
	if err := json.Unmarshal([]byte(text), &status); err != nil {
		t.Fatalf("decode tool status %q: %v", text, err)
	}
	return status
}

func TestCreateThreadWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")

	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title":          "Worktree",
		"cwd":            repo,
		"provider":       store.ProviderOpenCode,
		"model":          store.DefaultOpenCodeModel,
		"createWorktree": true,
		"branch":         "feature/demo",
	})

	if thread.WorktreeBranch == nil || *thread.WorktreeBranch != "feature/demo" {
		t.Fatalf("worktree branch = %v, want feature/demo", thread.WorktreeBranch)
	}
	if thread.WorktreeRepo == nil || *thread.WorktreeRepo != repo {
		t.Fatalf("worktree repo = %v, want %q", thread.WorktreeRepo, repo)
	}
	if thread.CWD == repo {
		t.Fatalf("worktree cwd = %q, want a new worktree", thread.CWD)
	}
	if info, err := os.Stat(thread.CWD); err != nil || !info.IsDir() {
		t.Fatalf("worktree cwd missing: %v", err)
	}

	resp := env.do(t, http.MethodGet, "/api/threads/"+thread.ID+"/diff?view=summary", nil, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		t.Fatalf("diff status = %d: %s", resp.StatusCode, payload)
	}
	diff := decodeResponse[struct {
		Added   int  `json:"added"`
		Deleted int  `json:"deleted"`
		Cut     bool `json:"truncated"`
	}](t, resp)
	if diff.Added != 0 || diff.Deleted != 0 || diff.Cut {
		t.Errorf("fresh worktree diff = %+v, want clean", diff)
	}

	// Deleting the thread removes the git worktree it created.
	deleteResp := env.do(t, http.MethodDelete, "/api/threads/"+thread.ID, nil, "")
	if deleteResp.StatusCode != http.StatusNoContent {
		payload, _ := io.ReadAll(deleteResp.Body)
		deleteResp.Body.Close()
		t.Fatalf("delete worktree thread status = %d: %s", deleteResp.StatusCode, payload)
	}
	deleteResp.Body.Close()
	if info, err := os.Stat(thread.CWD); !os.IsNotExist(err) {
		t.Fatalf("worktree dir still exists after delete: info=%v err=%v", info, err)
	}
}

// samePath compares two paths after resolving symlinks (t.TempDir on macOS
// lives under the /var → /private/var symlink, which git canonicalizes).
func samePath(t *testing.T, a, b string) bool {
	t.Helper()
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

func TestListProjectsGroupsWorktreeUnderRepo(t *testing.T) {
	repo := newTestGitRepo(t)
	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.ProjectRoots = []string{t.TempDir()}
	})
	thread := env.createThread(t, map[string]any{
		"cwd":            repo,
		"provider":       store.ProviderOpenCode,
		"model":          store.DefaultOpenCodeModel,
		"createWorktree": true,
		"branch":         "feature/grouped",
	})

	out := decodeResponse[struct {
		Projects []projectEntry `json:"projects"`
	}](t, env.do(t, http.MethodGet, "/api/projects", nil, ""))

	if len(out.Projects) != 1 {
		t.Fatalf("projects = %+v, want only the source repo", out.Projects)
	}
	if !samePath(t, out.Projects[0].Path, repo) {
		t.Errorf("project path = %q, want %q", out.Projects[0].Path, repo)
	}
	if !out.Projects[0].Recent || !out.Projects[0].IsGit {
		t.Errorf("project = %+v, want recent git repo", out.Projects[0])
	}
	if samePath(t, thread.CWD, out.Projects[0].Path) {
		t.Errorf("projects still list the worktree cwd %q", thread.CWD)
	}
}

func TestListThreadsBackfillsWorktreeRepo(t *testing.T) {
	repo := newTestGitRepo(t)
	dest := filepath.Join(t.TempDir(), "legacy-worktree")
	if err := gitWorktreeAdd(context.Background(), repo, "feature/legacy", dest); err != nil {
		t.Fatalf("gitWorktreeAdd: %v", err)
	}

	env := newTestEnv(t, "")
	thread, err := env.store.CreateThread(store.CreateThreadParams{
		Title:          "Legacy worktree",
		CWD:            dest,
		WorktreeBranch: "feature/legacy",
		ActiveProvider: store.ProviderOpenCode,
		ActiveModel:    store.DefaultOpenCodeModel,
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if thread.WorktreeRepo != nil {
		t.Fatalf("WorktreeRepo = %v before backfill, want nil", thread.WorktreeRepo)
	}

	resp := env.do(t, http.MethodGet, "/api/threads", nil, "")
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("list threads status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	backfilled, err := env.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if backfilled.WorktreeRepo == nil || !samePath(t, *backfilled.WorktreeRepo, repo) {
		t.Fatalf("WorktreeRepo = %v, want %q", backfilled.WorktreeRepo, repo)
	}
	if backfilled.UpdatedAt != thread.UpdatedAt {
		t.Errorf("backfill changed UpdatedAt = %d, want %d", backfilled.UpdatedAt, thread.UpdatedAt)
	}
}

// --- projects, folder picker, auto titles -------------------------------

func writeFakeRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
}

func TestListProjects(t *testing.T) {
	root := t.TempDir()
	recentRepo := filepath.Join(root, "alpha")
	nestedRepo := filepath.Join(root, "group", "beta")
	plainDir := filepath.Join(root, "plain")
	hiddenRepo := filepath.Join(root, ".hidden", "secret")
	moduleRepo := filepath.Join(root, "node_modules", "dep")
	for _, dir := range []string{recentRepo, nestedRepo, plainDir, hiddenRepo, moduleRepo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	for _, dir := range []string{recentRepo, nestedRepo, hiddenRepo, moduleRepo} {
		writeFakeRepo(t, dir)
	}

	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.ProjectRoots = []string{root}
	})
	otherCWD := t.TempDir()
	// Two threads: one inside a discovered repo (deduped, stays recent) and one
	// outside every scan root.
	env.createThread(t, map[string]any{
		"cwd": recentRepo, "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	env.createThread(t, map[string]any{
		"cwd": otherCWD, "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})

	out := decodeResponse[struct {
		Projects []projectEntry `json:"projects"`
	}](t, env.do(t, http.MethodGet, "/api/projects", nil, ""))

	if len(out.Projects) != 3 {
		t.Fatalf("projects = %+v, want 3 entries", out.Projects)
	}

	seen := make(map[string]int, len(out.Projects))
	for _, project := range out.Projects {
		seen[project.Path]++
	}
	if seen[recentRepo] != 1 {
		t.Errorf("recent repo appears %d times, want 1", seen[recentRepo])
	}
	for _, unwanted := range []string{plainDir, hiddenRepo, moduleRepo} {
		if seen[unwanted] != 0 {
			t.Errorf("projects include unwanted path %q", unwanted)
		}
	}

	byPath := make(map[string]projectEntry, len(out.Projects))
	for _, project := range out.Projects {
		byPath[project.Path] = project
	}
	if got := byPath[recentRepo]; !got.Recent || !got.IsGit || got.Name != "alpha" {
		t.Errorf("recent repo = %+v, want recent git alpha", got)
	}
	if got := byPath[otherCWD]; !got.Recent || got.IsGit {
		t.Errorf("thread cwd = %+v, want recent non-git", got)
	}
	if got := byPath[nestedRepo]; got.Recent || !got.IsGit || got.Name != "beta" {
		t.Errorf("nested repo = %+v, want discovered git beta", got)
	}

	// Recent entries are listed before auto-discovered ones.
	for i := 0; i < 2; i++ {
		if !out.Projects[i].Recent {
			t.Errorf("projects[%d] = %+v, want recent entry first", i, out.Projects[i])
		}
	}
}

func TestPickFolder(t *testing.T) {
	t.Run("selected", func(t *testing.T) {
		chosen := t.TempDir()
		env := newTestEnvWith(t, "", func(cfg *Config) {
			cfg.PickFolder = func(context.Context) (string, bool, error) {
				return chosen + "/", false, nil
			}
		})

		resp := env.do(t, http.MethodPost, "/api/pick-folder", map[string]any{}, "")
		if resp.StatusCode != http.StatusOK {
			payload, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("pick-folder status = %d: %s", resp.StatusCode, payload)
		}
		out := decodeResponse[struct {
			Path      string `json:"path"`
			Cancelled bool   `json:"cancelled"`
		}](t, resp)
		if out.Cancelled || out.Path != chosen {
			t.Fatalf("pick-folder = %+v, want path %q", out, chosen)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		env := newTestEnvWith(t, "", func(cfg *Config) {
			cfg.PickFolder = func(context.Context) (string, bool, error) {
				return "", true, nil
			}
		})

		resp := env.do(t, http.MethodPost, "/api/pick-folder", map[string]any{}, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("cancelled pick-folder status = %d, want 200", resp.StatusCode)
		}
		out := decodeResponse[struct {
			Cancelled bool `json:"cancelled"`
		}](t, resp)
		if !out.Cancelled {
			t.Fatal("cancelled = false, want true")
		}
	})

	t.Run("error", func(t *testing.T) {
		env := newTestEnvWith(t, "", func(cfg *Config) {
			cfg.PickFolder = func(context.Context) (string, bool, error) {
				return "", false, fmt.Errorf("osascript exploded")
			}
		})

		resp := env.do(t, http.MethodPost, "/api/pick-folder", map[string]any{}, "")
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("failed pick-folder status = %d, want 500", resp.StatusCode)
		}
		out := decodeResponse[struct {
			Error string `json:"error"`
		}](t, resp)
		if !strings.Contains(out.Error, "osascript exploded") {
			t.Fatalf("error = %q, want osascript exploded", out.Error)
		}
	})
}

func TestCleanProjectPath(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "/Users/me/Project/", want: "/Users/me/Project"},
		{in: "  /Users/me/Project// ", want: "/Users/me/Project"},
		{in: "/", want: "/"},
		{in: "", want: ""},
		{in: "relative/path", want: ""},
	}
	for _, tc := range tests {
		if got := cleanProjectPath(tc.in); got != tc.want {
			t.Errorf("cleanProjectPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDeriveTitle(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("word ", 20))
	tests := []struct {
		name    string
		message string
		want    string
	}{
		{name: "collapses whitespace", message: "  fix   the\tlogin  ", want: "fix the login"},
		{name: "strips leading markdown", message: "## **Heads up**\nbody follows", want: "Heads up"},
		{name: "first meaningful line", message: "\n##\n1. Fix `foo` and **bar**\nbody", want: "Fix foo and bar"},
		{name: "strips bullets", message: "- first task", want: "first task"},
		{name: "empty", message: "   \n\t ", want: ""},
		{
			name:    "truncates at a word boundary",
			message: long,
			want:    strings.TrimSpace(strings.Repeat("word ", 9)) + "…",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := deriveTitle(tc.message)
			if got != tc.want {
				t.Fatalf("deriveTitle(%q) = %q, want %q", tc.message, got, tc.want)
			}
			if len([]rune(got)) > maxAutoTitleRunes+1 {
				t.Errorf("title %q exceeds budget", got)
			}
		})
	}
}

func TestIsPlaceholderTitle(t *testing.T) {
	for _, title := range []string{"", "  ", "New thread", "New Thread", "untitled", "Untitled"} {
		if !isPlaceholderTitle(title) {
			t.Errorf("isPlaceholderTitle(%q) = false, want true", title)
		}
	}
	for _, title := range []string{"Fix login", "Untitled draft", "new thread notes"} {
		if isPlaceholderTitle(title) {
			t.Errorf("isPlaceholderTitle(%q) = true, want false", title)
		}
	}
}

func TestGetThreadReturnsActiveTurnSnapshot(t *testing.T) {
	env := newTestEnv(t, "")
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	releaseTurn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseTurn)

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		emit(provider.StreamEvent{Type: provider.EventThought, ThreadID: p.ThreadID, Text: "pondering"})
		emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "partial "})
		emit(provider.StreamEvent{Type: provider.EventToolStart, ThreadID: p.ThreadID, ToolID: "tool-1", ToolName: "grep"})
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "answer"})
		return "oc-live", "partial answer", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "stream slowly",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider never started streaming")
	}

	detail := decodeResponse[struct {
		Thread     store.Thread        `json:"thread"`
		Messages   []store.Message     `json:"messages"`
		ActiveTurn *ActiveTurnSnapshot `json:"activeTurn"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if detail.ActiveTurn == nil {
		t.Fatal("activeTurn missing while the turn is mid-stream")
	}
	snapshot := detail.ActiveTurn
	if snapshot.Provider != store.ProviderOpenCode || snapshot.Model != store.DefaultOpenCodeModel {
		t.Errorf("snapshot provider/model = %q/%q", snapshot.Provider, snapshot.Model)
	}
	if snapshot.StartedAt == 0 {
		t.Error("snapshot startedAt = 0, want a unix-ms timestamp")
	}
	if !strings.Contains(snapshot.Text, "partial ") {
		t.Errorf("snapshot text = %q, want the in-flight text", snapshot.Text)
	}
	if !strings.Contains(snapshot.Thought, "pondering") {
		t.Errorf("snapshot thought = %q, want the in-flight thought", snapshot.Thought)
	}
	if len(snapshot.Tools) != 1 || snapshot.Tools[0].ID != "tool-1" || snapshot.Tools[0].Name != "grep" {
		t.Errorf("snapshot tools = %+v, want one running grep", snapshot.Tools)
	}
	if snapshot.TurnID == "" || snapshot.Seq == 0 {
		t.Errorf("snapshot turnId/seq = %q/%d, want a stamped turn", snapshot.TurnID, snapshot.Seq)
	}
	// In-flight text must not be persisted early; it only lives in the snapshot.
	if len(detail.Messages) != 1 || detail.Messages[0].Role != store.RoleUser {
		t.Errorf("messages during the turn = %+v, want only the user prompt", detail.Messages)
	}

	releaseTurn()
	events := readUntil(t, scanner, isDone)
	if last := events[len(events)-1]; last.Type != provider.EventDone {
		t.Fatalf("terminal event = %+v, want done", last)
	}

	after := decodeResponse[struct {
		ActiveTurn *ActiveTurnSnapshot `json:"activeTurn"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if after.ActiveTurn != nil {
		t.Fatalf("activeTurn after completion = %+v, want omitted", after.ActiveTurn)
	}
}

func TestDelegatedChildStreamsLiveEvents(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title":    "Parent",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	entered := make(chan struct{}, 1)
	releaseEmit := make(chan struct{})
	finishSend := make(chan struct{})
	var releaseEmitOnce, finishOnce sync.Once
	releaseTurn := func() { releaseEmitOnce.Do(func() { close(releaseEmit) }) }
	finishTurn := func() { finishOnce.Do(func() { close(finishSend) }) }
	t.Cleanup(releaseTurn)
	t.Cleanup(finishTurn)

	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-releaseEmit:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		emit(provider.StreamEvent{Type: provider.EventThought, ThreadID: p.ThreadID, Text: "child thinking"})
		emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "child working"})
		emit(provider.StreamEvent{Type: provider.EventToolStart, ThreadID: p.ThreadID, ToolID: "tool-child", ToolName: "grep"})
		emit(provider.StreamEvent{Type: provider.EventToolEnd, ThreadID: p.ThreadID, ToolID: "tool-child", ToolName: "grep", Status: "done", Summary: "3 matches"})
		select {
		case <-finishSend:
		case <-ctx.Done():
			return p.ThreadID, "", nil, ctx.Err()
		}
		return "oc-child", "child working done", nil, nil
	})

	parentScanner, closeParent := env.openSSE(t, parent.ID)
	defer closeParent()

	resp := env.do(t, http.MethodPost, env.mcpPath(parent.ID), map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "delegate_task",
			"arguments": map[string]any{"title": "Child", "task": "do child work", "wait": false},
		},
	}, "")
	status := toolStatus(t, decodeResponse[map[string]any](t, resp))
	childID := status.ChildThreadID
	if childID == "" {
		t.Fatalf("delegate status missing childThreadId: %+v", status)
	}

	childScanner, closeChild := env.openSSE(t, childID)
	defer closeChild()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("child provider never started")
	}
	releaseTurn()

	// The parent hears about the delegated child with a usable childThreadId.
	parentEvents := readUntil(t, parentScanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventSubagent && event.ChildThreadID == childID
	})
	found := false
	for _, event := range parentEvents {
		if event.Type != provider.EventSubagent {
			continue
		}
		if event.ToolID == "" {
			t.Errorf("subagent_update missing ToolID: %+v", event)
		}
		if event.ChildThreadID == childID {
			found = true
		}
	}
	if !found {
		t.Fatalf("no subagent_update with childThreadId %s: %+v", childID, parentEvents)
	}

	// The child turn streams its own thoughts/text/tools on its own hub.
	childEvents := readUntil(t, childScanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventToolEnd
	})
	var sawThought, sawText bool
	for _, event := range childEvents {
		switch event.Type {
		case provider.EventThought:
			sawThought = sawThought || strings.Contains(event.Text, "child thinking")
		case provider.EventTextDelta:
			sawText = sawText || strings.Contains(event.Text, "child working")
		}
	}
	if !sawThought || !sawText {
		t.Fatalf("child stream missing thought/text: %+v", childEvents)
	}

	// GET the child mid-stream: it is a real thread with a parent + snapshot.
	childDetail := decodeResponse[struct {
		Thread     store.Thread        `json:"thread"`
		Messages   []store.Message     `json:"messages"`
		ActiveTurn *ActiveTurnSnapshot `json:"activeTurn"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+childID, nil, ""))
	if childDetail.Thread.ParentThreadID == nil || *childDetail.Thread.ParentThreadID != parent.ID {
		t.Fatalf("child parentThreadId = %v, want %s", childDetail.Thread.ParentThreadID, parent.ID)
	}
	if childDetail.ActiveTurn == nil {
		t.Fatal("child activeTurn missing while the delegated turn runs")
	}
	if !strings.Contains(childDetail.ActiveTurn.Text, "child working") {
		t.Errorf("child snapshot text = %q", childDetail.ActiveTurn.Text)
	}
	if !strings.Contains(childDetail.ActiveTurn.Thought, "child thinking") {
		t.Errorf("child snapshot thought = %q", childDetail.ActiveTurn.Thought)
	}
	if len(childDetail.ActiveTurn.Tools) != 1 || childDetail.ActiveTurn.Tools[0].Status != "done" {
		t.Errorf("child snapshot tools = %+v", childDetail.ActiveTurn.Tools)
	}

	finishTurn()
	done := readUntil(t, childScanner, isDone)
	if last := done[len(done)-1]; last.Type != provider.EventDone {
		t.Fatalf("child terminal event = %+v, want done", last)
	}

	after := decodeResponse[struct {
		Thread     store.Thread        `json:"thread"`
		Messages   []store.Message     `json:"messages"`
		ActiveTurn *ActiveTurnSnapshot `json:"activeTurn"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+childID, nil, ""))
	if after.ActiveTurn != nil {
		t.Fatalf("child activeTurn after completion = %+v, want omitted", after.ActiveTurn)
	}
	if after.Thread.Status != store.StatusIdle {
		t.Errorf("child status = %q, want idle", after.Thread.Status)
	}
	var assistant string
	for _, message := range after.Messages {
		if message.Role == store.RoleAssistant {
			assistant = message.Content
		}
	}
	if assistant != "child working done" {
		t.Errorf("child assistant message = %q", assistant)
	}
}

func TestAutoThreadTitleOnFirstMessage(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	if thread.Title != placeholderTitle {
		t.Fatalf("empty create title = %q, want %q", thread.Title, placeholderTitle)
	}

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "##   Fix the\n\n  login   bug",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	sent := decodeResponse[struct {
		Message store.Message `json:"message"`
		Title   string        `json:"title"`
	}](t, resp)
	const wantTitle = "Fix the"
	if sent.Title != wantTitle {
		t.Fatalf("response title = %q, want %q", sent.Title, wantTitle)
	}

	events := readUntil(t, scanner, isDone)
	var updated []provider.StreamEvent
	for _, event := range events {
		if string(event.Type) == "thread_updated" {
			updated = append(updated, event)
		}
	}
	if len(updated) != 1 {
		t.Fatalf("thread_updated events = %d, want 1: %+v", len(updated), events)
	}
	if updated[0].Summary != wantTitle || updated[0].ThreadID != thread.ID {
		t.Fatalf("thread_updated = %+v, want %q for %s", updated[0], wantTitle, thread.ID)
	}

	stored, err := env.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if stored.Title != wantTitle {
		t.Fatalf("stored title = %q, want %q", stored.Title, wantTitle)
	}

	// A follow-up message must keep the established title.
	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "a totally different follow-up question",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("second send status = %d: %s", resp.StatusCode, payload)
	}
	second := decodeResponse[struct {
		Title string `json:"title"`
	}](t, resp)
	if second.Title != "" {
		t.Fatalf("second response title = %q, want empty", second.Title)
	}

	for _, event := range readUntil(t, scanner, isDone) {
		if string(event.Type) == "thread_updated" {
			t.Fatalf("unexpected thread_updated on follow-up: %+v", event)
		}
	}
	stored, err = env.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if stored.Title != wantTitle {
		t.Fatalf("title after follow-up = %q, want %q", stored.Title, wantTitle)
	}
}

// --- streaming reliability ----------------------------------------------

// sseStream reads one frame at a time, keeping the SSE `id:` with its payload.
type sseStream struct {
	t       *testing.T
	scanner *bufio.Scanner
	closer  func()
	id      string
}

type sseFrame struct {
	id   string
	data provider.StreamEvent
}

func (s *sseStream) next() sseFrame {
	s.t.Helper()
	for s.scanner.Scan() {
		line := s.scanner.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			s.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			var event provider.StreamEvent
			payload := strings.TrimPrefix(line, "data: ")
			if err := json.Unmarshal([]byte(payload), &event); err != nil {
				s.t.Fatalf("decode sse event %q: %v", payload, err)
			}
			frame := sseFrame{id: s.id, data: event}
			s.id = ""
			return frame
		}
	}
	s.t.Fatalf("sse stream ended before the next frame: %v", s.scanner.Err())
	return sseFrame{}
}

// openSSEFrom opens the thread stream, resuming after the given seq (0 = no
// resume) through the same ?after= parameter browsers use for Last-Event-ID.
func (e *testEnv) openSSEFrom(t *testing.T, threadID string, after int64) *sseStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	target := fmt.Sprintf("%s/api/threads/%s/events", e.ts.URL, url.PathEscape(threadID))
	query := url.Values{}
	if e.token != "" {
		query.Set("token", e.token)
	}
	if after > 0 {
		query.Set("after", strconv.FormatInt(after, 10))
	}
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		cancel()
		t.Fatalf("new sse request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open sse: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		t.Fatalf("sse status = %d: %s", resp.StatusCode, payload)
	}
	closeStream := func() {
		cancel()
		_ = resp.Body.Close()
	}
	t.Cleanup(closeStream)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), ": connected") {
			return &sseStream{t: t, scanner: scanner, closer: closeStream}
		}
	}
	err = scanner.Err()
	closeStream()
	t.Fatalf("sse closed before connected: %v", err)
	return nil
}

func TestSSEStampsSeqAndReplaysAfter(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})

	h := env.server.hubFor(thread.ID)
	for _, text := range []string{"a", "b", "c"} {
		h.publish(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: thread.ID, Text: text})
	}

	stream := env.openSSEFrom(t, thread.ID, 1)
	second := stream.next()
	if second.id != "2" || second.data.Seq != 2 {
		t.Fatalf("first replayed frame id/seq = %q/%d, want 2/2", second.id, second.data.Seq)
	}
	if second.data.Text != "b" {
		t.Errorf("replayed text = %q, want b", second.data.Text)
	}
	third := stream.next()
	if third.data.Seq != 3 || third.data.Text != "c" {
		t.Fatalf("second replayed frame = %+v, want seq 3 text c", third)
	}

	// Live events continue after the replay without skipping a sequence.
	h.publish(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: thread.ID, Text: "d"})
	live := stream.next()
	if live.id != "4" || live.data.Seq != 4 || live.data.Text != "d" {
		t.Fatalf("live frame = %+v (id %q), want seq 4 text d", live, live.id)
	}
}

func TestSSESnapshotRequiredWhenRingEvicted(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})

	h := env.server.hubFor(thread.ID)
	payload := strings.Repeat("x", 256*1024)
	const total = 8
	for i := 0; i < total; i++ {
		h.publish(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: thread.ID, Text: payload})
	}

	// seq 1 is long evicted: the client must be told to re-read the snapshot.
	stream := env.openSSEFrom(t, thread.ID, 1)
	frame := stream.next()
	if frame.data.Type != provider.EventSnapshotRequired {
		t.Fatalf("frame type = %q, want snapshot_required", frame.data.Type)
	}
	if frame.data.TurnID != "" {
		t.Errorf("snapshot_required turnId = %q, want empty", frame.data.TurnID)
	}
	if frame.id != strconv.FormatInt(frame.data.Seq, 10) {
		t.Errorf("snapshot_required id = %q, want %d", frame.id, frame.data.Seq)
	}
	if frame.data.Seq != total {
		t.Errorf("snapshot_required seq = %d, want %d", frame.data.Seq, total)
	}

	// A cursor still inside the ring replays instead of asking for a snapshot.
	env2 := newTestEnv(t, "")
	thread2 := env2.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	h2 := env2.server.hubFor(thread2.ID)
	for i := 0; i < 8; i++ {
		h2.publish(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: thread2.ID, Text: payload})
	}
	resumed := env2.openSSEFrom(t, thread2.ID, 5)
	for want := int64(6); want <= 8; want++ {
		frame := resumed.next()
		if frame.data.Type == provider.EventSnapshotRequired {
			t.Fatalf("seq %d still in the ring but got snapshot_required", want)
		}
		if frame.data.Seq != want {
			t.Fatalf("replay seq = %d, want %d", frame.data.Seq, want)
		}
	}
}

func TestHubClosesSlowSubscriber(t *testing.T) {
	h := newHub()
	sub := h.subscribeFrom(0)

	for i := 0; i <= sseSubscriberQueue; i++ {
		h.publish(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: "thr_1", Text: "x"})
	}

	h.mu.Lock()
	remaining := len(h.subs)
	h.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("slow subscriber still registered (%d), want removed", remaining)
	}

	// Closing the subscriber must not drop what already fit in its queue.
	drained := 0
	for range sub.events {
		drained++
	}
	if drained != sseSubscriberQueue {
		t.Fatalf("drained %d queued events, want %d", drained, sseSubscriberQueue)
	}

	// A terminal event never evicts a queued frame: the full subscriber is
	// closed and resumes from the replay ring, where the terminal event lives.
	t.Run("terminal events stay replayable", func(t *testing.T) {
		h := newHub()
		defer h.close()
		sub := h.subscribeFrom(0)
		for i := 0; i < sseSubscriberQueue; i++ {
			h.publish(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: "thr_1", Text: "x"})
		}
		published := h.publish(provider.StreamEvent{Type: provider.EventDone, ThreadID: "thr_1", Status: "done"})

		h.mu.Lock()
		stillSubscribed := len(h.subs)
		h.mu.Unlock()
		if stillSubscribed != 0 {
			t.Fatalf("subscribers = %d after a terminal event on a full queue, want 0", stillSubscribed)
		}

		// The live queue keeps the frames that fit and ends without the dropped
		// terminal event; the reconnect gets it from the ring instead.
		received := 0
		var last hubEvent
		for event := range sub.events {
			received++
			last = event
		}
		if received != sseSubscriberQueue || last.Type == provider.EventDone {
			t.Fatalf("received %d events ending in %q, want %d non-terminal frames",
				received, last.Type, sseSubscriberQueue)
		}

		replay := h.subscribeFrom(published.Seq - 1)
		defer replay.cancel()
		if len(replay.replay) != 1 || replay.replay[0].seq != published.Seq {
			t.Fatalf("replay after the dropped frame = %+v, want seq %d", replay.replay, published.Seq)
		}
	})
}

func TestTextDeltaOffsetsMatchUTF16Length(t *testing.T) {
	env := newTestEnv(t, "")
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		for _, delta := range []string{"héllo ", "🚀", " ok"} {
			emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: delta})
		}
		return "oc-utf16", "héllo 🚀 ok", nil, nil
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	stream := env.openSSEFrom(t, thread.ID, 0)

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "count the units",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	// "héllo " is 6 units, "🚀" is 2 (a surrogate pair), " ok" is 3.
	wantOffsets := []int{0, 6, 8}
	gotOffsets := make([]int, 0, 3)
	var (
		lastSeq  int64
		turnID   string
		gotCount int
	)
	for {
		frame := stream.next()
		event := frame.data
		if frame.id == "" || frame.id != strconv.FormatInt(event.Seq, 10) {
			t.Fatalf("frame id = %q, seq = %d: mismatch", frame.id, event.Seq)
		}
		if lastSeq != 0 && event.Seq != lastSeq+1 {
			t.Fatalf("seq jumped from %d to %d", lastSeq, event.Seq)
		}
		lastSeq = event.Seq
		if event.Type == provider.EventTextDelta || isDone(event) {
			if event.TurnID == "" {
				t.Error("streamed turn event missing turnId")
			} else if turnID == "" {
				turnID = event.TurnID
			} else if event.TurnID != turnID {
				t.Errorf("turnId changed mid-turn: %q -> %q", turnID, event.TurnID)
			}
		}
		if event.Type == provider.EventTextDelta {
			gotOffsets = append(gotOffsets, event.Offset)
			gotCount++
		}
		if isDone(event) {
			break
		}
	}

	if gotCount != len(wantOffsets) {
		t.Fatalf("text deltas = %d (%+v), want %d", gotCount, gotOffsets, len(wantOffsets))
	}
	for i, want := range wantOffsets {
		if gotOffsets[i] != want {
			t.Errorf("delta %d offset = %d, want %d", i, gotOffsets[i], want)
		}
	}
}

func TestStopReleasesTurnForImmediateResend(t *testing.T) {
	env := newTestEnv(t, "")
	started := make(chan struct{}, 2)
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return p.ThreadID, "", nil, ctx.Err()
	})

	thread := env.createThread(t, map[string]any{
		"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})
	stream := env.openSSEFrom(t, thread.ID, 0)

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "first",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first send status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first turn never reached Send")
	}

	cancelResp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/cancel", nil, "")
	if cancelResp.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel status = %d", cancelResp.StatusCode)
	}
	cancelResp.Body.Close()

	// The turn slot is released before the 202 above, so this cannot be a 409.
	resend := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "second",
	}, "")
	status := resend.StatusCode
	payload, _ := io.ReadAll(resend.Body)
	resend.Body.Close()
	if status != http.StatusAccepted {
		t.Fatalf("immediate resend status = %d: %s", status, payload)
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("second turn never reached Send")
	}

	// Tidy up the second turn so no goroutine outlives the test.
	cleanup := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/cancel", nil, "")
	cleanup.Body.Close()

	readUntil(t, stream.scanner, isDone)
}

func TestDelegatedSubagentCardPersistsInParent(t *testing.T) {
	env := newTestEnv(t, "")
	parent := env.createThread(t, map[string]any{
		"title": "Parent", "cwd": t.TempDir(),
		"provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel,
	})

	tail := strings.Repeat("T", 400)
	env.opencode.setSend(func(_ context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		return "oc-card", tail, nil, nil
	})

	body := env.do(t, http.MethodPost, env.mcpPath(parent.ID), map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "delegate_task",
			"arguments": map[string]any{"title": "Child", "task": "finish the work", "wait": true},
		},
	}, "")
	status := toolStatus(t, decodeResponse[map[string]any](t, body))
	if status.Status != "done" {
		t.Fatalf("delegate status = %+v, want done", status)
	}

	messages, err := env.store.ListMessages(parent.ID)
	if err != nil {
		t.Fatalf("list parent messages: %v", err)
	}
	cards := make([]subagentCard, 0, 1)
	for _, message := range messages {
		if message.Role != store.RoleSystem {
			continue
		}
		var card subagentCard
		if err := json.Unmarshal([]byte(message.Content), &card); err != nil {
			t.Fatalf("decode card %q: %v", message.Content, err)
		}
		if card.Kind == "subagent" {
			cards = append(cards, card)
		}
	}
	if len(cards) != 1 {
		t.Fatalf("persisted subagent cards = %d, want 1", len(cards))
	}
	card := cards[0]
	if card.Status != "done" {
		t.Errorf("card status = %q, want done", card.Status)
	}
	if card.TaskID != status.TaskID || card.ChildThreadID != status.ChildThreadID {
		t.Errorf("card ids = %+v, want task %s child %s", card, status.TaskID, status.ChildThreadID)
	}
	if card.Title != "Child" {
		t.Errorf("card title = %q, want Child", card.Title)
	}
	if card.StartedAt <= 0 || card.FinishedAt < card.StartedAt {
		t.Errorf("invalid delegated interval: %+v", card.SubagentTiming)
	}
	// The summary keeps the tail (newest output), never the head.
	if len([]rune(card.Summary)) > subagentLimit {
		t.Errorf("card summary runes = %d, want <= %d", len([]rune(card.Summary)), subagentLimit)
	}
	if !strings.HasSuffix(tail, card.Summary) || card.Summary == "" {
		t.Errorf("card summary is not a tail of the child output: %q", card.Summary)
	}
	if !strings.Contains(card.Summary, "T") {
		t.Errorf("card summary lost the tail: %q", card.Summary)
	}
}

func TestTruncateTailKeepsNewestRunes(t *testing.T) {
	head := strings.Repeat("h", 1000)
	got := truncateTail(head+strings.Repeat("z", 280), subagentLimit)
	if got != strings.Repeat("z", 280) {
		t.Fatalf("truncateTail = %d runes, want the 280 newest", len([]rune(got)))
	}
	if got := truncateTail("short", subagentLimit); got != "short" {
		t.Errorf("truncateTail(short) = %q", got)
	}
}

func TestModelsReportsFallbackWhenOpenCodeIsBooting(t *testing.T) {
	env := newTestEnv(t, "")

	healthy := decodeResponse[struct {
		Models   []provider.ModelInfo `json:"models"`
		Fallback bool                 `json:"fallback"`
	}](t, env.do(t, http.MethodGet, "/api/models", nil, ""))
	if healthy.Fallback {
		t.Fatal("fallback = true with every provider healthy, want false")
	}

	env.opencode.setModels(nil, errors.New("opencode still booting"))

	out := decodeResponse[struct {
		Models   []provider.ModelInfo `json:"models"`
		Fallback bool                 `json:"fallback"`
	}](t, env.do(t, http.MethodGet, "/api/models", nil, ""))

	if !out.Fallback {
		t.Fatal("fallback = false after an OpenCode failure, want true")
	}

	opencodeModels := 0
	for _, model := range out.Models {
		if model.Provider == store.ProviderOpenCode {
			opencodeModels++
		}
	}
	if opencodeModels != 2 {
		t.Fatalf("opencode fallback models = %d (%+v), want 2", opencodeModels, out.Models)
	}

	// ACP still answers normally: one slow provider must not starve the other.
	var sawACP bool
	for _, model := range out.Models {
		if model.Provider == store.ProviderACP {
			sawACP = true
		}
	}
	if !sawACP {
		t.Errorf("models = %+v, want the ACP models too", out.Models)
	}
}

func TestModelsRecoversProviderPanic(t *testing.T) {
	env := newTestEnv(t, "")
	env.opencode.setModelsPanic(true)

	out := decodeResponse[struct {
		Models   []provider.ModelInfo `json:"models"`
		Fallback bool                 `json:"fallback"`
	}](t, env.do(t, http.MethodGet, "/api/models", nil, ""))

	if !out.Fallback {
		t.Fatal("fallback = false after an OpenCode panic, want true")
	}
	opencodeModels := 0
	for _, model := range out.Models {
		if model.Provider == store.ProviderOpenCode {
			opencodeModels++
		}
	}
	if opencodeModels != 2 {
		t.Fatalf("opencode fallback models = %d (%+v), want 2", opencodeModels, out.Models)
	}
}

// A Codex placeholder is just as transient as an OpenCode one: the UI must not
// treat it as a real catalog and shrink the picker.
func TestModelsReportsFallbackWhenCodexFails(t *testing.T) {
	codex := newFakeProvider(store.ProviderCodex, nil)
	codex.setModels(nil, errors.New("codex signed out"))
	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.Providers[store.ProviderCodex] = codex
	})

	out := decodeResponse[struct {
		Models            []provider.ModelInfo `json:"models"`
		Fallback          bool                 `json:"fallback"`
		FallbackProviders []string             `json:"fallbackProviders"`
	}](t, env.do(t, http.MethodGet, "/api/models", nil, ""))

	if !out.Fallback {
		t.Fatal("fallback = false after a Codex failure, want true")
	}
	if len(out.FallbackProviders) != 1 || out.FallbackProviders[0] != store.ProviderCodex {
		t.Fatalf("fallbackProviders = %+v, want [codex]", out.FallbackProviders)
	}
	codexModels := 0
	for _, model := range out.Models {
		if model.Provider == store.ProviderCodex {
			codexModels++
		}
	}
	if codexModels != 1 {
		t.Fatalf("codex fallback models = %d (%+v), want 1", codexModels, out.Models)
	}
}

// The orchestrator must hand Codex a lazy history prefix that stops before the
// prompt being sent, so recovery never repeats the current turn.
func TestCodexSendReceivesRecoveryPrefix(t *testing.T) {
	recovered := make(chan string, 1)
	codex := newFakeProvider(store.ProviderCodex, []provider.ModelInfo{
		{Provider: store.ProviderCodex, ID: store.DefaultCodexModel, Label: "Codex"},
	})
	codex.setSend(func(_ context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		if p.RecoverContext == nil {
			recovered <- "<missing>"
		} else if prefix, err := p.RecoverContext(); err != nil {
			recovered <- "error: " + err.Error()
		} else {
			recovered <- prefix
		}
		emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "answer"})
		return "fresh", "answer", nil, nil
	})
	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.Providers[store.ProviderCodex] = codex
	})

	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderCodex,
		"model":    store.DefaultCodexModel,
	})
	old, err := env.store.AppendMessage(store.AppendMessageParams{
		ThreadID: thread.ID, Role: store.RoleUser, Content: "earlier question",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetProviderSession(thread.ID, store.ProviderCodex, "dead-thread"); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetSyncedSeq(thread.ID, store.ProviderCodex, old.Seq); err != nil {
		t.Fatal(err)
	}

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":  "new question",
		"provider": store.ProviderCodex,
		"model":    store.DefaultCodexModel,
	}, env.token)
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	var prefix string
	select {
	case prefix = <-recovered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider never received a send")
	}
	if !strings.Contains(prefix, "earlier question") {
		t.Fatalf("recovery prefix = %q, want the earlier question", prefix)
	}
	if strings.Contains(prefix, "new question") {
		t.Fatalf("recovery prefix repeated the current prompt: %q", prefix)
	}
}

// Recovery history must fit in whatever budget the normal delta handoff left,
// not receive another full 16k block of its own.
func TestCodexRecoverySharesHandoffBudget(t *testing.T) {
	type sent struct {
		prompt    string
		recovered string
	}
	got := make(chan sent, 1)
	codex := newFakeProvider(store.ProviderCodex, []provider.ModelInfo{
		{Provider: store.ProviderCodex, ID: store.DefaultCodexModel, Label: "Codex"},
	})
	codex.setSend(func(_ context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		recovered := ""
		if p.RecoverContext != nil {
			value, err := p.RecoverContext()
			if err != nil {
				recovered = "error: " + err.Error()
			} else {
				recovered = value
			}
		}
		got <- sent{prompt: p.Prompt, recovered: recovered}
		emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: p.ThreadID, Text: "answer"})
		return "fresh", "answer", nil, nil
	})
	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.Providers[store.ProviderCodex] = codex
	})

	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderCodex,
		"model":    store.DefaultCodexModel,
	})
	history, err := env.store.AppendMessage(store.AppendMessageParams{
		ThreadID: thread.ID, Role: store.RoleUser, Content: strings.Repeat("h", 9000),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.AppendMessage(store.AppendMessageParams{
		ThreadID: thread.ID, Role: store.RoleUser, Content: strings.Repeat("d", 9000),
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetProviderSession(thread.ID, store.ProviderCodex, "dead-thread"); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetSyncedSeq(thread.ID, store.ProviderCodex, history.Seq); err != nil {
		t.Fatal(err)
	}

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content":  "new question",
		"provider": store.ProviderCodex,
		"model":    store.DefaultCodexModel,
	}, env.token)
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	var out sent
	select {
	case out = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("provider never received a send")
	}
	if out.recovered == "" {
		t.Fatal("recovery produced no history block")
	}
	end := strings.Index(out.prompt, "</context_handoff>\n")
	if end < 0 {
		t.Fatalf("prompt has no delta handoff: %.120q", out.prompt)
	}
	deltaBlock := out.prompt[:end+len("</context_handoff>\n")]
	if used := len([]rune(out.recovered)) + len([]rune(deltaBlock)); used > store.DefaultHandoffChars {
		t.Fatalf("handoff budget = %d runes, want <= %d", used, store.DefaultHandoffChars)
	}
}

func TestPatchThreadResolvedAndAutoReopen(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	if thread.Resolved || thread.ResolvedAt != nil {
		t.Fatalf("new thread resolved = %v (%v), want false", thread.Resolved, thread.ResolvedAt)
	}

	// Mark resolved via PATCH.
	res := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": true}, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("PATCH resolved=true status = %d, want 200", res.StatusCode)
	}
	patched := decodeResponse[struct {
		Thread store.Thread `json:"thread"`
	}](t, res)
	if !patched.Thread.Resolved || patched.Thread.ResolvedAt == nil {
		t.Fatalf("patched thread = %+v, want resolved=true", patched.Thread)
	}

	// Sending a message to a resolved thread automatically reopens it.
	sse := env.openSSEFrom(t, thread.ID, 0)
	sendRes := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "follow up"}, "")
	if sendRes.StatusCode != http.StatusAccepted {
		t.Fatalf("POST message status = %d, want 202", sendRes.StatusCode)
	}
	_ = sendRes.Body.Close()

	// Drain until done so the background turn finishes cleanly.
	for {
		frame := sse.next()
		if frame.data.Type == provider.EventDone || frame.data.Type == provider.EventError {
			break
		}
	}

	after := decodeResponse[struct {
		Thread store.Thread `json:"thread"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if after.Thread.Resolved || after.Thread.ResolvedAt != nil {
		t.Fatalf("thread after follow-up message = %+v, want resolved=false", after.Thread)
	}
}

type worktreePatchResult struct {
	Thread          store.Thread `json:"thread"`
	WorktreeRemoved bool         `json:"worktreeRemoved"`
	WorktreeKept    bool         `json:"worktreeKept"`
}

func TestResolveCleanWorktreeRemovesAndHidesMissingBanner(t *testing.T) {
	repo := newTestGitRepo(t)
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":            repo,
		"provider":       store.ProviderOpenCode,
		"model":          store.DefaultOpenCodeModel,
		"createWorktree": true,
		"branch":         "feature/resolve-clean",
	})

	res := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": true}, "")
	if res.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(res.Body)
		res.Body.Close()
		t.Fatalf("resolve status = %d: %s", res.StatusCode, payload)
	}
	got := decodeResponse[worktreePatchResult](t, res)
	if !got.Thread.Resolved {
		t.Fatalf("resolved = false, want true")
	}
	if !got.WorktreeRemoved || got.WorktreeKept {
		t.Fatalf("worktreeRemoved=%t worktreeKept=%t, want true/false", got.WorktreeRemoved, got.WorktreeKept)
	}
	if _, err := os.Stat(thread.CWD); !os.IsNotExist(err) {
		t.Fatalf("worktree dir still exists after resolve: stat err = %v", err)
	}

	detailResp := env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, "")
	if detailResp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(detailResp.Body)
		detailResp.Body.Close()
		t.Fatalf("GET thread status = %d: %s", detailResp.StatusCode, payload)
	}
	detail := decodeResponse[struct {
		Thread          store.Thread `json:"thread"`
		WorktreeMissing bool         `json:"worktreeMissing"`
	}](t, detailResp)
	if !detail.Thread.Resolved {
		t.Fatalf("detail thread resolved = false, want true")
	}
	if detail.WorktreeMissing {
		t.Fatalf("GET reported worktreeMissing=true for a resolved thread")
	}
}

func TestResolveDirtyWorktreeKeepsIt(t *testing.T) {
	repo := newTestGitRepo(t)
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":            repo,
		"provider":       store.ProviderOpenCode,
		"model":          store.DefaultOpenCodeModel,
		"createWorktree": true,
		"branch":         "feature/resolve-dirty",
	})
	dirtyPath := filepath.Join(thread.CWD, "draft.txt")
	if err := os.WriteFile(dirtyPath, []byte("local work\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": true}, "")
	if res.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(res.Body)
		res.Body.Close()
		t.Fatalf("resolve status = %d: %s", res.StatusCode, payload)
	}
	got := decodeResponse[worktreePatchResult](t, res)
	if !got.Thread.Resolved {
		t.Fatalf("resolved = false, want true")
	}
	if !got.WorktreeKept || got.WorktreeRemoved {
		t.Fatalf("worktreeRemoved=%t worktreeKept=%t, want false/true", got.WorktreeRemoved, got.WorktreeKept)
	}
	if info, err := os.Stat(thread.CWD); err != nil || !info.IsDir() {
		t.Fatalf("dirty worktree dir missing after resolve: info=%v err=%v", info, err)
	}
	if data, err := os.ReadFile(dirtyPath); err != nil || string(data) != "local work\n" {
		t.Fatalf("dirty file = %q, err = %v", data, err)
	}
}

func TestReopenWorktreeRecreatesExistingBranch(t *testing.T) {
	repo := newTestGitRepo(t)
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":            repo,
		"provider":       store.ProviderOpenCode,
		"model":          store.DefaultOpenCodeModel,
		"createWorktree": true,
		"branch":         "feature/reopen",
	})
	if err := os.WriteFile(filepath.Join(thread.CWD, "feature.txt"), []byte("feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitInDir(t, thread.CWD, "add", "feature.txt")
	gitInDir(t, thread.CWD, "commit", "-m", "feature commit")

	resolve := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": true}, "")
	if resolve.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resolve.Body)
		resolve.Body.Close()
		t.Fatalf("resolve status = %d: %s", resolve.StatusCode, payload)
	}
	resolve.Body.Close()
	if _, err := os.Stat(thread.CWD); !os.IsNotExist(err) {
		t.Fatalf("worktree dir still exists after resolve: stat err = %v", err)
	}

	reopen := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": false}, "")
	if reopen.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(reopen.Body)
		reopen.Body.Close()
		t.Fatalf("reopen status = %d: %s", reopen.StatusCode, payload)
	}
	got := decodeResponse[worktreePatchResult](t, reopen)
	if got.Thread.Resolved || got.Thread.ResolvedAt != nil {
		t.Fatalf("reopened thread = %+v, want unresolved", got.Thread)
	}
	if info, err := os.Stat(thread.CWD); err != nil || !info.IsDir() {
		t.Fatalf("worktree not recreated at original CWD: info=%v err=%v", info, err)
	}
	if branch := gitInDir(t, thread.CWD, "rev-parse", "--abbrev-ref", "HEAD"); branch != "feature/reopen" {
		t.Fatalf("recreated worktree branch = %q, want feature/reopen", branch)
	}
	if data, err := os.ReadFile(filepath.Join(thread.CWD, "feature.txt")); err != nil || string(data) != "feature\n" {
		t.Fatalf("committed feature file = %q, err = %v", data, err)
	}
	if thread.WorktreeBase != nil && (got.Thread.WorktreeBase == nil || *got.Thread.WorktreeBase != *thread.WorktreeBase) {
		t.Fatalf("worktreeBase after reopen = %v, want unchanged %q", got.Thread.WorktreeBase, *thread.WorktreeBase)
	}
}

func TestReopenWorktreeRecreatesMergedDeletedBranchAndUpdatesBase(t *testing.T) {
	repo := newTestGitRepo(t)
	env := newTestEnv(t, "")
	oldBase := gitInDir(t, repo, "rev-parse", "HEAD")
	thread := env.createThread(t, map[string]any{
		"cwd":            repo,
		"provider":       store.ProviderOpenCode,
		"model":          store.DefaultOpenCodeModel,
		"createWorktree": true,
	})
	branch := *thread.WorktreeBranch
	if err := os.WriteFile(filepath.Join(thread.CWD, "feature.txt"), []byte("feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitInDir(t, thread.CWD, "add", "feature.txt")
	gitInDir(t, thread.CWD, "commit", "-m", "feature commit")
	gitInDir(t, repo, "merge", "--ff-only", branch)
	newTip := gitInDir(t, repo, "rev-parse", "HEAD")
	if newTip == oldBase {
		t.Fatalf("merge did not advance main")
	}

	resolve := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": true}, "")
	if resolve.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resolve.Body)
		resolve.Body.Close()
		t.Fatalf("resolve status = %d: %s", resolve.StatusCode, payload)
	}
	resolveBody := decodeResponse[worktreePatchResult](t, resolve)
	if !resolveBody.WorktreeRemoved {
		t.Fatalf("resolved worktreeRemoved = false, want true")
	}
	if err := exec.Command("git", "-C", repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Run(); err == nil {
		t.Fatalf("merged branch %q still exists after clean resolve", branch)
	}

	reopen := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": false}, "")
	if reopen.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(reopen.Body)
		reopen.Body.Close()
		t.Fatalf("reopen status = %d: %s", reopen.StatusCode, payload)
	}
	got := decodeResponse[worktreePatchResult](t, reopen)
	if got.Thread.WorktreeBase == nil || *got.Thread.WorktreeBase != newTip {
		t.Fatalf("worktreeBase after reopen = %v, want %s", got.Thread.WorktreeBase, newTip)
	}
	if info, err := os.Stat(thread.CWD); err != nil || !info.IsDir() {
		t.Fatalf("worktree not recreated at original CWD: info=%v err=%v", info, err)
	}
	if data, err := os.ReadFile(filepath.Join(thread.CWD, "feature.txt")); err != nil || string(data) != "feature\n" {
		t.Fatalf("recreated worktree feature file = %q, err = %v", data, err)
	}
}

func TestSendMessageToResolvedWorktreeAutoReopensAndRecreates(t *testing.T) {
	repo := newTestGitRepo(t)
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":            repo,
		"provider":       store.ProviderOpenCode,
		"model":          store.DefaultOpenCodeModel,
		"createWorktree": true,
	})
	branch := *thread.WorktreeBranch
	if err := os.WriteFile(filepath.Join(thread.CWD, "feature.txt"), []byte("feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitInDir(t, thread.CWD, "add", "feature.txt")
	gitInDir(t, thread.CWD, "commit", "-m", "feature commit")
	gitInDir(t, repo, "merge", "--ff-only", branch)
	newTip := gitInDir(t, repo, "rev-parse", "HEAD")

	resolve := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": true}, "")
	if resolve.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resolve.Body)
		resolve.Body.Close()
		t.Fatalf("resolve status = %d: %s", resolve.StatusCode, payload)
	}
	resolveBody := decodeResponse[worktreePatchResult](t, resolve)
	if !resolveBody.WorktreeRemoved {
		t.Fatalf("resolved worktreeRemoved = false, want true")
	}

	sse := env.openSSEFrom(t, thread.ID, 0)
	sendRes := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{"content": "follow up"}, "")
	if sendRes.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(sendRes.Body)
		sendRes.Body.Close()
		t.Fatalf("POST message status = %d: %s", sendRes.StatusCode, payload)
	}
	_ = sendRes.Body.Close()

	if info, err := os.Stat(thread.CWD); err != nil || !info.IsDir() {
		t.Fatalf("worktree not recreated on send: info=%v err=%v", info, err)
	}
	for {
		frame := sse.next()
		if frame.data.Type == provider.EventDone || frame.data.Type == provider.EventError {
			break
		}
	}

	after := decodeResponse[struct {
		Thread store.Thread `json:"thread"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if after.Thread.Resolved || after.Thread.ResolvedAt != nil {
		t.Fatalf("thread after follow-up message = %+v, want unresolved", after.Thread)
	}
	if after.Thread.WorktreeBase == nil || *after.Thread.WorktreeBase != newTip {
		t.Fatalf("worktreeBase after auto-reopen = %v, want %s", after.Thread.WorktreeBase, newTip)
	}
	if data, err := os.ReadFile(filepath.Join(thread.CWD, "feature.txt")); err != nil || string(data) != "feature\n" {
		t.Fatalf("recreated worktree feature file = %q, err = %v", data, err)
	}
}

func TestWorktreeBranchDiff(t *testing.T) {
	repo := newTestGitRepo(t)
	base := gitInDir(t, repo, "rev-parse", "HEAD")
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{"cwd": repo, "createWorktree": true})
	if thread.WorktreeBase == nil || *thread.WorktreeBase != base {
		t.Fatalf("created thread = %+v, want base %s", thread, base)
	}
	stored, err := env.store.GetThread(thread.ID)
	if err != nil || stored.WorktreeBase == nil || *stored.WorktreeBase != base {
		t.Fatalf("stored thread = %+v, err = %v, want base %s", stored, err, base)
	}
	if err := os.WriteFile(filepath.Join(thread.CWD, "feature.txt"), []byte("feature\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitInDir(t, thread.CWD, "add", "feature.txt")
	gitInDir(t, thread.CWD, "commit", "-m", "feature")
	// Advance main to the same commit so a moving base would yield an empty diff.
	gitInDir(t, repo, "merge", "--ff-only", *thread.WorktreeBranch)

	for path, content := range map[string]string{"README.md": "edited\n", "new.txt": "untracked\n"} {
		if err := os.WriteFile(filepath.Join(thread.CWD, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// A normal thread in the same checkout should only see changes since HEAD.
	normal := env.createThread(t, map[string]any{"cwd": thread.CWD})
	for _, tc := range []struct {
		name, id string
		want     map[string]string
	}{
		{"worktree", thread.ID, map[string]string{"feature.txt": "+feature", "README.md": "+edited", "new.txt": "+untracked"}},
		{"normal", normal.ID, map[string]string{"README.md": "+edited", "new.txt": "+untracked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "/api/threads/" + tc.id + "/diff?view="
			summary := decodeResponse[struct{ Added, Deleted int }](t, env.do(t, http.MethodGet, path+"summary", nil, ""))
			if summary.Added != len(tc.want) || summary.Deleted != 1 {
				t.Errorf("summary = %+v, want +%d -1", summary, len(tc.want))
			}
			got := decodeResponse[struct{ Files []diffFile }](t, env.do(t, http.MethodGet, path+"files", nil, ""))
			patches := make(map[string]string)
			var added, deleted int
			for _, file := range got.Files {
				patches[file.Path] = file.Patch
				added += file.Added
				deleted += file.Deleted
			}
			if len(got.Files) != len(tc.want) || added != summary.Added || deleted != summary.Deleted {
				t.Errorf("files = %+v, summary = %+v", got.Files, summary)
			}
			for name, line := range tc.want {
				if !strings.Contains(patches[name], line) {
					t.Errorf("%s patch = %q, want %q", name, patches[name], line)
				}
			}
		})
	}
}

func TestWorktreeLiveBranchAndMissingDirectory(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{"cwd": newTestGitRepo(t), "createWorktree": true, "branch": "original"})
	path := "/api/threads/" + thread.ID
	check := func(branch string, missing bool) {
		t.Helper()
		resp := env.do(t, http.MethodGet, path, nil, "")
		got := decodeResponse[struct {
			Thread          store.Thread
			WorktreeMissing bool
		}](t, resp)
		if resp.StatusCode != http.StatusOK || got.Thread.GitBranch != branch || got.WorktreeMissing != missing {
			t.Fatalf("GET status %d, branch %q, missing %t; want %q, %t", resp.StatusCode, got.Thread.GitBranch, got.WorktreeMissing, branch, missing)
		}
	}
	gitInDir(t, thread.CWD, "checkout", "-b", "switched")
	check("switched", false)
	if err := os.RemoveAll(thread.CWD); err != nil {
		t.Fatal(err)
	}
	checkMissing := func() {
		t.Helper()
		check("original", true)
		resp := env.do(t, http.MethodPost, path+"/messages", map[string]any{"content": "hello"}, "")
		got := decodeResponse[struct{ Error string }](t, resp)
		if resp.StatusCode != http.StatusConflict || got.Error != "Worktree directory is missing: "+thread.CWD {
			t.Fatalf("send status %d, error %q", resp.StatusCode, got.Error)
		}
	}
	checkMissing()
	if err := os.WriteFile(thread.CWD, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	checkMissing()
}

func TestDeleteRemovesWorktreeWithIgnoredFiles(t *testing.T) {
	repo := newTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitInDir(t, repo, "add", ".gitignore")
	gitInDir(t, repo, "commit", "-m", "ignore generated file")
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{"cwd": repo, "createWorktree": true})
	if err := os.WriteFile(filepath.Join(thread.CWD, "ignored.txt"), []byte("generated"), 0600); err != nil {
		t.Fatal(err)
	}
	resp := env.do(t, http.MethodDelete, "/api/threads/"+thread.ID, nil, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status %d", resp.StatusCode)
	}
	if _, err := os.Stat(thread.CWD); !os.IsNotExist(err) {
		t.Fatalf("expected worktree removal, stat error = %v", err)
	}
}

func TestDeleteKeepsDirtyWorktree(t *testing.T) {
	for _, name := range []string{"README.md", "draft.txt"} {
		t.Run(name, func(t *testing.T) {
			repo := newTestGitRepo(t)
			env := newTestEnv(t, "")
			thread := env.createThread(t, map[string]any{"cwd": repo, "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel, "createWorktree": true, "branch": "keep"})
			path := filepath.Join(thread.CWD, name)
			if err := os.WriteFile(path, []byte("local"), 0600); err != nil {
				t.Fatal(err)
			}
			resp := env.do(t, http.MethodDelete, "/api/threads/"+thread.ID, nil, "")
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}
			result := decodeResponse[struct {
				Kept []string `json:"keptWorktrees"`
			}](t, resp)
			if len(result.Kept) != 1 || result.Kept[0] != thread.CWD {
				t.Fatalf("kept %v", result.Kept)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "local" {
				t.Fatalf("local file %q %v", data, err)
			}
		})
	}
}

func TestHistoryCursor(t *testing.T) {
	env := newTestEnv(t, "")
	th := env.createThread(t, map[string]any{"cwd": t.TempDir(), "provider": store.ProviderOpenCode})
	for i := 0; i < store.MessagePageSize+2; i++ {
		if _, err := env.store.AppendMessage(store.AppendMessageParams{ThreadID: th.ID, Role: store.RoleUser, Content: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		suffix       string
		first, count int
		more         bool
	}{
		{"", 3, store.MessagePageSize, true}, {"?before=3", 1, 2, false}, {"?before=1", 0, 0, false},
	} {
		resp := env.do(t, http.MethodGet, "/api/threads/"+th.ID+tc.suffix, nil, "")
		page := decodeResponse[struct {
			Messages []store.Message
			HasMore  bool
		}](t, resp)
		resp.Body.Close()
		if len(page.Messages) != tc.count || page.HasMore != tc.more {
			t.Fatalf("%s: count %d more %v", tc.suffix, len(page.Messages), page.HasMore)
		}
		for i, m := range page.Messages {
			if m.Seq != tc.first+i {
				t.Fatalf("seq %d", m.Seq)
			}
		}
	}
}

func TestPruneDeletionAfterPublishersDrain(t *testing.T) {
	s := newTestEnv(t, "").server
	s.startPublisher()
	s.mu.Lock()
	s.deleted["gone"] = struct{}{}
	s.mu.Unlock()
	s.prune(time.Now())
	s.mu.Lock()
	_, kept := s.deleted["gone"]
	s.mu.Unlock()
	if !kept {
		t.Fatal("lost deletion while publisher active")
	}
	s.finishPublisher()
	s.prune(time.Now())
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.deleted) != 0 {
		t.Fatal("retained deletion after drain")
	}
}

func TestResolveWorktreeKeptWhileDelegationRunning(t *testing.T) {
	repo := newTestGitRepo(t)
	env := newTestEnv(t, "")
	t.Cleanup(func() { cancelDelegations(env) })
	thread := env.createThread(t, map[string]any{
		"cwd":            repo,
		"provider":       store.ProviderOpenCode,
		"model":          store.DefaultOpenCodeModel,
		"createWorktree": true,
	})

	started := make(chan struct{})
	release := make(chan struct{})
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		close(started)
		select {
		case <-release:
			return p.ThreadID + "-session", "done", nil, nil
		case <-ctx.Done():
			return p.ThreadID + "-session", "", nil, ctx.Err()
		}
	})
	delegateDirect(t, env, thread.ID, "worker")
	<-started

	res := env.do(t, http.MethodPatch, "/api/threads/"+thread.ID, map[string]any{"resolved": true}, "")
	if res.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(res.Body)
		res.Body.Close()
		t.Fatalf("resolve status = %d: %s", res.StatusCode, payload)
	}
	got := decodeResponse[worktreePatchResult](t, res)
	if !got.WorktreeKept || got.WorktreeRemoved {
		t.Fatalf("worktreeRemoved=%t worktreeKept=%t, want false/true", got.WorktreeRemoved, got.WorktreeKept)
	}
	if info, err := os.Stat(thread.CWD); err != nil || !info.IsDir() {
		t.Fatalf("worktree removed while delegated worker running: info=%v err=%v", info, err)
	}
	close(release)
}

// --- API gzip compression ------------------------------------------------

// rawServe runs a request through the full Server (middleware + mux) with a
// recorder, so the wire Content-Encoding is visible.
func (e *testEnv) rawServe(t *testing.T, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7337"+path, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	e.server.ServeHTTP(rec, req)
	return rec
}

func TestAPIGzipCompression(t *testing.T) {
	env := newTestEnv(t, "")
	cwd := t.TempDir()
	for i := 0; i < 12; i++ {
		env.createThread(t, map[string]any{
			"title":    fmt.Sprintf("Compressible thread %02d with a reasonably long title", i),
			"cwd":      cwd,
			"provider": store.ProviderOpenCode,
			"model":    store.DefaultOpenCodeModel,
		})
	}

	plain := env.rawServe(t, http.MethodGet, "/api/threads", nil)
	if plain.Code != http.StatusOK || plain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("no Accept-Encoding: status %d encoding %q", plain.Code, plain.Header().Get("Content-Encoding"))
	}
	if plain.Body.Len() < gzipMinBytes {
		t.Fatalf("fixture body %d bytes is below the %d-byte threshold", plain.Body.Len(), gzipMinBytes)
	}

	gz := env.rawServe(t, http.MethodGet, "/api/threads", map[string]string{"Accept-Encoding": "gzip"})
	if gz.Code != http.StatusOK {
		t.Fatalf("gzip status = %d", gz.Code)
	}
	if gz.Header().Get("Content-Encoding") != "gzip" || gz.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("gzip headers = encoding %q vary %q", gz.Header().Get("Content-Encoding"), gz.Header().Get("Vary"))
	}
	if gz.Header().Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q", gz.Header().Get("Content-Type"))
	}
	if !bytes.Equal(gunzip(t, gz.Body.Bytes()), plain.Body.Bytes()) {
		t.Fatal("decompressed /api/threads differs from identity response")
	}
	if gz.Body.Len() >= plain.Body.Len() {
		t.Errorf("gzip body %d not smaller than %d", gz.Body.Len(), plain.Body.Len())
	}

	// Small JSON stays identity but still advertises Vary.
	small := env.rawServe(t, http.MethodGet, "/api/threads/does-not-exist", map[string]string{"Accept-Encoding": "gzip"})
	if small.Code != http.StatusNotFound || small.Header().Get("Content-Encoding") != "" {
		t.Errorf("small error: status %d encoding %q", small.Code, small.Header().Get("Content-Encoding"))
	}
	if small.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("small Vary = %q", small.Header().Get("Vary"))
	}
	var payload map[string]any
	if err := json.Unmarshal(small.Body.Bytes(), &payload); err != nil || payload["error"] == nil {
		t.Errorf("small body = %q (%v)", small.Body.String(), err)
	}

	// The real client negotiates and transparently decodes.
	resp := env.do(t, http.MethodGet, "/api/threads", nil, "")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !resp.Uncompressed || !bytes.Equal(body, plain.Body.Bytes()) {
		t.Errorf("client round-trip: uncompressed=%v equal=%v", resp.Uncompressed, bytes.Equal(body, plain.Body.Bytes()))
	}
}

func TestAPIGzipSkipsSSE(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.ts.URL+"/api/threads/"+thread.ID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "" || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("SSE headers = encoding %q type %q", resp.Header.Get("Content-Encoding"), resp.Header.Get("Content-Type"))
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != ": connected\n" {
		t.Fatalf("first SSE line = %q (%v)", line, err)
	}
}

func TestGzipResponseWriter(t *testing.T) {
	big := strings.Repeat(`{"k":"value"},`, 200)
	for _, tc := range []struct {
		name     string
		handler  http.HandlerFunc
		wantGzip bool
		status   int
		body     string
	}{
		{"single large write", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, big)
		}, true, 200, big},
		{"many small writes cross threshold", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusCreated)
			for i := 0; i < 200; i++ {
				_, _ = io.WriteString(w, `{"k":"value"},`)
			}
		}, true, 201, big},
		{"small json", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
		}, false, 202, "{\"ok\":true}\n"},
		{"non-json", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, big)
		}, false, 200, big},
		{"pre-encoded", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, big)
		}, false, 200, big},
		{"no content", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}, false, 204, ""},
		{"status only", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
		}, false, 409, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			gw := newGzipResponseWriter(rec)
			tc.handler(gw, httptest.NewRequest(http.MethodGet, "/api/x", nil))
			gw.finish()
			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d", rec.Code, tc.status)
			}
			gotGzip := rec.Header().Get("Content-Encoding") == "gzip"
			if gotGzip != tc.wantGzip {
				t.Fatalf("gzip = %v, want %v", gotGzip, tc.wantGzip)
			}
			body := rec.Body.Bytes()
			if gotGzip {
				body = gunzip(t, body)
			}
			if string(body) != tc.body {
				t.Errorf("body = %d bytes, want %d", len(body), len(tc.body))
			}
		})
	}
}

// Pooled gzip writers are shared across goroutines; run under -race.
func TestGzipResponseWriterConcurrent(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"id": r.URL.Query().Get("id"), "pad": strings.Repeat("x", 2048)})
	})
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := strconv.Itoa(i)
			rec := httptest.NewRecorder()
			gw := newGzipResponseWriter(rec)
			handler(gw, httptest.NewRequest(http.MethodGet, "/api/x?id="+id, nil))
			gw.finish()
			zr, err := gzipNewReader(rec.Body.Bytes())
			if err != nil {
				errs <- err
				return
			}
			var out map[string]string
			if err := json.NewDecoder(zr).Decode(&out); err != nil || out["id"] != id {
				errs <- fmt.Errorf("goroutine %d decoded %q (%v)", i, out["id"], err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestCreateWorktreeThreadWithoutGitSaysSo(t *testing.T) {
	env := newTestEnv(t, "")
	t.Setenv("PATH", t.TempDir())
	resp := env.do(t, http.MethodPost, "/api/threads", map[string]any{
		"cwd":            t.TempDir(),
		"provider":       store.ProviderOpenCode,
		"model":          store.DefaultOpenCodeModel,
		"createWorktree": true,
	}, "")
	defer resp.Body.Close()
	payload, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(payload), "git isn't installed") {
		t.Fatalf("status = %d, body %s; want 400 saying git isn't installed", resp.StatusCode, payload)
	}
}
