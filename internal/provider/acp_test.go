package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeACPConn is an in-process ACP agent speaking NDJSON over io.Pipe.
type fakeACPConn struct {
	t *testing.T

	serverRead    *io.PipeReader // agent reads provider requests
	providerWrite *io.PipeWriter // provider writes requests
	serverWrite   *io.PipeWriter // agent writes responses/updates
	providerRead  *io.PipeReader // provider reads agent output

	lines   chan rpcMessage
	writeMu sync.Mutex
	killOne sync.Once
	killed  chan struct{}
}

func newFakeACPConn(t *testing.T) *fakeACPConn {
	t.Helper()
	serverRead, providerWrite := io.Pipe()
	providerRead, serverWrite := io.Pipe()
	conn := &fakeACPConn{
		t:             t,
		serverRead:    serverRead,
		providerWrite: providerWrite,
		serverWrite:   serverWrite,
		providerRead:  providerRead,
		lines:         make(chan rpcMessage, 128),
		killed:        make(chan struct{}),
	}
	go conn.readLoop()
	return conn
}

func (f *fakeACPConn) transport() *ACPTransport {
	return &ACPTransport{
		Stdin:  f.providerWrite,
		Stdout: f.providerRead,
		Kill: func() error {
			f.kill()
			return nil
		},
		Wait: func() error {
			<-f.killed
			return nil
		},
	}
}

// kill simulates the child process dying: both pipes close and the provider's
// read loop observes EOF.
func (f *fakeACPConn) kill() {
	f.killOne.Do(func() {
		close(f.killed)
		_ = f.providerWrite.Close()
		_ = f.serverWrite.Close()
		_ = f.providerRead.Close()
		_ = f.serverRead.Close()
	})
}

func (f *fakeACPConn) readLoop() {
	scanner := bufio.NewScanner(f.serverRead)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			f.t.Errorf("fake acp: invalid JSON line %q: %v", line, err)
			continue
		}
		f.lines <- msg
	}
	close(f.lines)
}

func (f *fakeACPConn) next(t *testing.T) rpcMessage {
	t.Helper()
	select {
	case msg, ok := <-f.lines:
		if !ok {
			t.Fatal("fake acp: connection closed while waiting for a message")
		}
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("fake acp: timed out waiting for a message")
		return rpcMessage{}
	}
}

func (f *fakeACPConn) send(v any) {
	f.t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		f.t.Errorf("fake acp: marshal: %v", err)
		return
	}
	data = append(data, '\n')
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	if _, err := f.serverWrite.Write(data); err != nil {
		f.t.Errorf("fake acp: write: %v", err)
	}
}

func (f *fakeACPConn) reply(id json.RawMessage, result any) {
	f.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (f *fakeACPConn) replyError(id json.RawMessage, code int, message string) {
	f.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}

func (f *fakeACPConn) notify(method string, params any) {
	f.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (f *fakeACPConn) request(id any, method string, params any) {
	f.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
}

func (f *fakeACPConn) handleInitialize(t *testing.T) {
	t.Helper()
	msg := f.next(t)
	if msg.Method != "initialize" {
		t.Fatalf("first request method = %q, want initialize", msg.Method)
	}
	var params struct {
		ProtocolVersion int `json:"protocolVersion"`
		ClientInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
		ClientCapabilities json.RawMessage `json:"clientCapabilities"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		t.Fatalf("decode initialize params: %v", err)
	}
	assertNoClientFSOrTerminal(t, params.ClientCapabilities)
	if params.ProtocolVersion != 1 {
		t.Errorf("protocolVersion = %d, want 1", params.ProtocolVersion)
	}
	if params.ClientInfo.Name != "acp-connector" || params.ClientInfo.Version != "0.1.0" {
		t.Errorf("clientInfo = %#v", params.ClientInfo)
	}
	f.reply(msg.ID, map[string]any{
		"protocolVersion": 1,
		"agentCapabilities": map[string]any{
			"mcpCapabilities": map[string]any{"http": true},
		},
		"agentInfo": map[string]any{"name": "fake-acp", "version": "1.0.0"},
	})
}

func (f *fakeACPConn) handleSessionNew(t *testing.T, wantCWD, wantMCPURL string) {
	t.Helper()
	msg := f.next(t)
	if msg.Method != "session/new" {
		t.Fatalf("request method = %q, want session/new", msg.Method)
	}
	var params struct {
		CWD        string `json:"cwd"`
		MCPServers []struct {
			Type string `json:"type"`
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		t.Fatalf("decode session/new params: %v", err)
	}
	if params.CWD != wantCWD {
		t.Errorf("session/new cwd = %q, want %q", params.CWD, wantCWD)
	}
	if wantMCPURL == "" {
		if len(params.MCPServers) != 0 {
			t.Errorf("mcpServers = %#v, want empty", params.MCPServers)
		}
	} else {
		if len(params.MCPServers) != 1 {
			t.Fatalf("mcpServers = %#v, want one HTTP server", params.MCPServers)
		}
		srv := params.MCPServers[0]
		if srv.Type != "http" || srv.Name != "acp-connector" || srv.URL != wantMCPURL {
			t.Errorf("mcpServers[0] = %#v", srv)
		}
		var raw map[string]any
		if err := json.Unmarshal(msg.Params, &raw); err != nil {
			t.Fatalf("decode session/new raw params: %v", err)
		}
		servers, _ := raw["mcpServers"].([]any)
		first, _ := servers[0].(map[string]any)
		if _, ok := first["headers"]; !ok {
			t.Error("HTTP mcpServers entry must include a headers field")
		}
	}
	f.reply(msg.ID, map[string]any{
		"sessionId": "sess-1",
		"models": map[string]any{
			"availableModels": []map[string]any{
				{"modelId": "gemini-4-neon-high", "name": "Gemini 4 Neon (High)"},
				{"modelId": "claude-sonnet-5-5-low", "name": "Claude Sonnet 5.5 (Low)"},
			},
			"currentModelId": "gemini-4-neon-high",
		},
	})
}

type acpSendResult struct {
	sessionID string
	text      string
	summaries []string
	err       error
}

func startACPSend(prov *ACPProvider, params SendParams) (*eventCollector, <-chan acpSendResult) {
	collector := &eventCollector{}
	ch := make(chan acpSendResult, 1)
	go func() {
		sid, text, summaries, err := prov.Send(context.Background(), params, collector.add)
		ch <- acpSendResult{sessionID: sid, text: text, summaries: summaries, err: err}
	}()
	return collector, ch
}

type eventCollector struct {
	mu     sync.Mutex
	events []StreamEvent
}

func (c *eventCollector) add(ev StreamEvent) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *eventCollector) snapshot() []StreamEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]StreamEvent(nil), c.events...)
}

func waitACPResult(t *testing.T, ch <-chan acpSendResult) acpSendResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("Send did not return")
		return acpSendResult{}
	}
}

func acpUpdate(kind string, fields map[string]any) map[string]any {
	update := map[string]any{"sessionUpdate": kind}
	for k, v := range fields {
		update[k] = v
	}
	return map[string]any{"sessionId": "sess-1", "update": update}
}

func TestDetectACPBinaryPrefersNewestVendored(t *testing.T) {
	t.Setenv("PATH", "")
	home := t.TempDir()
	t.Setenv("HOME", home)

	base := filepath.Join(home, ".t3", "tools", "antigravity-acp", "darwin-arm64", "versions")
	oldBin := filepath.Join(base, "old", "antigravity")
	newBin := filepath.Join(base, "new", "antigravity")
	for _, path := range []string{oldBin, newBin} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	newTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(oldBin, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes old: %v", err)
	}
	if err := os.Chtimes(newBin, newTime, newTime); err != nil {
		t.Fatalf("chtimes new: %v", err)
	}

	if got := DetectACPBinary(); got != newBin {
		t.Fatalf("DetectACPBinary = %q, want %q", got, newBin)
	}
}

func TestACPSendStreamsUpdatesAndAutoAllowsPermission(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	collector, resultCh := startACPSend(prov, SendParams{
		ThreadID: "thr_1",
		CWD:      "/tmp/work",
		Model:    "claude-sonnet-5-5-low",
		Prompt:   "say hi",
		MCPURL:   "http://127.0.0.1:7337/mcp",
	})

	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/work", "http://127.0.0.1:7337/mcp")

	modelMsg := conn.next(t)
	if modelMsg.Method != "session/set_model" {
		t.Fatalf("request method = %q, want session/set_model", modelMsg.Method)
	}
	var modelParams struct {
		SessionID string `json:"sessionId"`
		ModelID   string `json:"modelId"`
	}
	if err := json.Unmarshal(modelMsg.Params, &modelParams); err != nil {
		t.Fatalf("decode set_model params: %v", err)
	}
	if modelParams.SessionID != "sess-1" || modelParams.ModelID != "claude-sonnet-5-5-low" {
		t.Errorf("set_model params = %#v", modelParams)
	}
	conn.reply(modelMsg.ID, map[string]any{})

	promptMsg := conn.next(t)
	if promptMsg.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", promptMsg.Method)
	}
	var promptParams struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"prompt"`
	}
	if err := json.Unmarshal(promptMsg.Params, &promptParams); err != nil {
		t.Fatalf("decode session/prompt params: %v", err)
	}
	if promptParams.SessionID != "sess-1" || len(promptParams.Prompt) != 1 || promptParams.Prompt[0].Text != "say hi" {
		t.Errorf("session/prompt params = %#v", promptParams)
	}

	conn.notify("session/update", acpUpdate("agent_thought_chunk", map[string]any{
		"content": map[string]any{"type": "text", "text": "thinking"},
	}))
	conn.notify("session/update", acpUpdate("agent_message_chunk", map[string]any{
		"content": map[string]any{"type": "text", "text": "Hello"},
	}))
	conn.notify("session/update", acpUpdate("tool_call", map[string]any{
		"toolCallId": "tool-1",
		"name":       "run_command",
		"status":     "in_progress",
		"kind":       "execute",
		"title":      "echo hi",
		"args": map[string]any{
			"CommandLine": "echo hi",
			"toolSummary": "Echo test",
		},
	}))

	conn.request("perm-1", "session/request_permission", map[string]any{
		"sessionId": "sess-1",
		"toolCall": map[string]any{
			"toolCallId": "tool-1",
			"name":       "run_command",
			"status":     "pending",
		},
		"options": []map[string]any{
			{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
			{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
		},
	})

	permReply := conn.next(t)
	if permReply.Method != "" {
		t.Fatalf("permission reply has method %q, want a response", permReply.Method)
	}
	if got := pendingKey(permReply.ID); got != "s:perm-1" {
		t.Fatalf("permission reply id = %q, want s:perm-1", got)
	}
	var permResult struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(permReply.Result, &permResult); err != nil {
		t.Fatalf("decode permission reply: %v", err)
	}
	if permResult.Outcome.Outcome != "selected" || permResult.Outcome.OptionID != "allow" {
		t.Fatalf("permission outcome = %#v", permResult.Outcome)
	}

	conn.notify("session/update", acpUpdate("tool_call_update", map[string]any{
		"toolCallId": "tool-1",
		"name":       "run_command",
		"status":     "completed",
		"content": []map[string]any{{
			"type": "content",
			"content": map[string]any{
				"type": "text",
				"text": "Command exited with code 0.",
			},
		}},
	}))
	conn.notify("session/update", acpUpdate("agent_message_chunk", map[string]any{
		"content": map[string]any{"type": "text", "text": " world"},
	}))
	conn.reply(promptMsg.ID, map[string]any{"stopReason": "end_turn"})

	res := waitACPResult(t, resultCh)
	if res.err != nil {
		t.Fatalf("Send: %v", res.err)
	}
	if res.sessionID != "sess-1" {
		t.Errorf("sessionID = %q", res.sessionID)
	}
	if res.text != "Hello world" {
		t.Errorf("final text = %q, want %q (events: %#v)", res.text, "Hello world", collector.snapshot())
	}
	if len(res.summaries) != 1 || !strings.Contains(res.summaries[0], "Echo test") {
		t.Errorf("toolSummaries = %#v, want one containing Echo test", res.summaries)
	}

	var sawThought, sawText, sawToolStart, sawToolEnd bool
	for _, ev := range collector.snapshot() {
		switch ev.Type {
		case EventThought:
			if ev.Text == "thinking" {
				sawThought = true
			}
		case EventTextDelta:
			if ev.Text == "Hello" || ev.Text == " world" {
				sawText = true
			}
		case EventToolStart:
			if ev.ToolID == "tool-1" && ev.ToolName == "run_command" {
				sawToolStart = true
			}
		case EventToolEnd:
			if ev.ToolID == "tool-1" && ev.Status == "completed" {
				sawToolEnd = true
			}
		}
	}
	if !sawThought || !sawText || !sawToolStart || !sawToolEnd {
		t.Fatalf("events missing pieces: thought=%v text=%v toolStart=%v toolEnd=%v (%#v)",
			sawThought, sawText, sawToolStart, sawToolEnd, collector.snapshot())
	}
}

// acpProviderWithSessionMeta starts a fake ACP child, initializes it, and
// completes one session/new with the supplied _meta so quota parsing can be
// tested without running a turn.
func acpProviderWithSessionMeta(t *testing.T, meta map[string]any) *ACPProvider {
	t.Helper()
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
		UsageProbe: func(context.Context) ([]QuotaWindow, error) {
			return nil, errors.New("no live quota in this test")
		},
	})
	t.Cleanup(func() { _ = prov.Close() })

	started := make(chan error, 1)
	go func() { started <- prov.ensureStarted(context.Background()) }()
	conn.handleInitialize(t)
	if err := <-started; err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}

	created := make(chan error, 1)
	go func() {
		_, _, _, err := prov.createSession(context.Background(), "/tmp/work", "")
		created <- err
	}()
	msg := conn.next(t)
	if msg.Method != "session/new" {
		t.Fatalf("request method = %q, want session/new", msg.Method)
	}
	conn.reply(msg.ID, map[string]any{
		"sessionId": "sess-quota",
		"models": map[string]any{
			"availableModels": []map[string]any{},
			"currentModelId":  "",
		},
		"_meta": meta,
	})
	if err := <-created; err != nil {
		t.Fatalf("createSession: %v", err)
	}
	return prov
}

func TestACPQuotaBeforeSessionIsNil(t *testing.T) {
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) {
			t.Error("Quota must not spawn an ACP child")
			return nil, errors.New("spawn called")
		},
		UsageProbe: func(context.Context) ([]QuotaWindow, error) {
			return nil, errors.New("no live quota in this test")
		},
	})
	defer prov.Close()

	quota, err := prov.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if quota != nil {
		t.Fatalf("quota = %+v, want nil before a session was observed", quota)
	}
}

func TestACPQuotaReportsObservedTier(t *testing.T) {
	prov := acpProviderWithSessionMeta(t, map[string]any{
		"antigravity": map[string]any{
			"tier": map[string]any{
				"name":       "Google AI Pro",
				"id":         "g1-pro-tier",
				"upgradeUri": "https://antigravity.test/g1-upgrade",
			},
		},
	})

	quota, err := prov.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if quota == nil {
		t.Fatal("Quota returned nil after session/new reported a tier")
	}
	if quota.Provider != "acp" || quota.Source != "tier" {
		t.Errorf("provider/source = %q/%q, want acp/tier", quota.Provider, quota.Source)
	}
	if quota.Plan != "Google AI Pro" {
		t.Errorf("plan = %q", quota.Plan)
	}
	if quota.UsageURL != "https://antigravity.test/g1-upgrade" {
		t.Errorf("usageURL = %q", quota.UsageURL)
	}
	if len(quota.Windows) != 0 {
		t.Errorf("windows = %+v, want none for a tier-only observation", quota.Windows)
	}
	if quota.FetchedAt == 0 {
		t.Error("fetchedAt = 0, want a timestamp")
	}
}

func TestACPQuotaPrefersLiveWindows(t *testing.T) {
	prov := acpProviderWithSessionMeta(t, map[string]any{
		"antigravity": map[string]any{
			"tier": map[string]any{
				"name":       "Google AI Pro",
				"id":         "g1-pro-tier",
				"upgradeUri": "https://antigravity.test/g1-upgrade",
			},
			"quota": map[string]any{
				"rolling": map[string]any{"percent": 40, "limited": false, "resetsAt": int64(1797085000000)},
				"windows": []map[string]any{
					{"label": "Extra", "remainingPercent": 70},
				},
			},
		},
	})

	quota, err := prov.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if quota == nil {
		t.Fatal("Quota returned nil for live windows")
	}
	if quota.Source != "live" {
		t.Errorf("source = %q, want live", quota.Source)
	}
	if quota.Plan != "Google AI Pro" {
		t.Errorf("plan = %q", quota.Plan)
	}
	if len(quota.Windows) != 2 {
		t.Fatalf("windows = %+v, want 2", quota.Windows)
	}
	if w := quota.Windows[0]; w.Label != "Rolling" || w.UsedPercent != 40 || w.RemainingPercent != 60 || w.ResetsAt != 1797085000000 {
		t.Errorf("rolling window = %+v", w)
	}
	if w := quota.Windows[1]; w.Label != "Extra" || w.UsedPercent != 30 || w.RemainingPercent != 70 {
		t.Errorf("windows[1] = %+v", w)
	}
}

func TestACPQuotaUsesLiveUsageProbe(t *testing.T) {
	calls := 0
	prov := NewACP(ACPConfig{
		UsageProbe: func(context.Context) ([]QuotaWindow, error) {
			calls++
			return []QuotaWindow{
				{Label: "Gemini Models · 5-hour", UsedPercent: 21.55, RemainingPercent: 78.45, ResetsAt: 1797100131000},
				{Label: "Gemini Models · Weekly", UsedPercent: 91.77, RemainingPercent: 8.23, ResetsAt: 1797255706000},
			}, nil
		},
	})
	defer prov.Close()

	quota, err := prov.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if quota == nil {
		t.Fatal("Quota returned nil for a live probe")
	}
	if quota.Source != "live" || len(quota.Windows) != 2 {
		t.Fatalf("quota = %+v, want source live and 2 windows", quota)
	}
	if quota.Windows[0].Label != "Gemini Models · 5-hour" {
		t.Errorf("windows[0] = %+v", quota.Windows[0])
	}

	// A second poll inside the TTL must reuse the probe result.
	if _, err := prov.Quota(context.Background()); err != nil {
		t.Fatalf("second Quota: %v", err)
	}
	if calls != 1 {
		t.Errorf("usage probe calls = %d, want 1 inside the cache TTL", calls)
	}
}

func TestACPQuotaLiveProbeKeepsObservedPlan(t *testing.T) {
	prov := acpProviderWithSessionMeta(t, map[string]any{
		"antigravity": map[string]any{
			"tier": map[string]any{
				"name":       "Google AI Pro",
				"id":         "g1-pro-tier",
				"upgradeUri": "https://antigravity.test/g1-upgrade",
			},
		},
	})
	prov.cfg.UsageProbe = func(context.Context) ([]QuotaWindow, error) {
		return []QuotaWindow{{Label: "Gemini Models · Weekly", UsedPercent: 90, RemainingPercent: 10}}, nil
	}

	quota, err := prov.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if quota == nil {
		t.Fatal("Quota returned nil")
	}
	if quota.Source != "live" || quota.Plan != "Google AI Pro" {
		t.Errorf("source/plan = %q/%q, want live/Google AI Pro", quota.Source, quota.Plan)
	}
	if quota.UsageURL != "https://antigravity.test/g1-upgrade" {
		t.Errorf("usageURL = %q", quota.UsageURL)
	}
	if len(quota.Windows) != 1 || quota.Windows[0].RemainingPercent != 10 {
		t.Errorf("windows = %+v", quota.Windows)
	}
}

func TestACPQuotaFallsBackToTierWhenProbeFails(t *testing.T) {
	prov := acpProviderWithSessionMeta(t, map[string]any{
		"antigravity": map[string]any{
			"tier": map[string]any{"name": "Google AI Pro"},
		},
	})
	prov.cfg.UsageProbe = func(context.Context) ([]QuotaWindow, error) {
		return nil, errors.New("signed out")
	}

	quota, err := prov.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if quota == nil || quota.Source != "tier" || quota.Plan != "Google AI Pro" {
		t.Fatalf("quota = %+v, want tier fallback", quota)
	}
	if len(quota.Windows) != 0 {
		t.Errorf("windows = %+v, want none", quota.Windows)
	}
}

func TestParseACPUsageOutput(t *testing.T) {
	now := time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC)
	raw := []byte(`{
		"status": "SUCCESS",
		"command": {"name": "usage", "data": {"groups": [
			{"name": "Gemini Models", "buckets": [
				{"id": "gemini-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0.08229859918355942, "reset_time": "2026-12-14T13:41:46Z"},
				{"id": "gemini-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 0.7844952940940857, "reset_time": "2026-12-12T21:08:51Z"}
			]},
			{"name": "Claude and GPT models", "buckets": [
				{"id": "3p-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0.9896898865699768, "reset_time": "2026-12-18T19:14:43Z"},
				{"id": "3p-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 1}
			]}
		]}}
	}`)

	windows, err := parseACPUsageOutput(raw, now)
	if err != nil {
		t.Fatalf("parseACPUsageOutput: %v", err)
	}
	if len(windows) != 4 {
		t.Fatalf("windows = %+v, want 4", windows)
	}

	want := []struct {
		label     string
		used      float64
		remaining float64
		resetsAt  int64
	}{
		{"Gemini Models · 5-hour", 21.55047, 78.44953, time.Date(2026, 12, 12, 21, 8, 51, 0, time.UTC).UnixMilli()},
		{"Gemini Models · Weekly", 91.77014, 8.22986, time.Date(2026, 12, 14, 13, 41, 46, 0, time.UTC).UnixMilli()},
		{"Claude and GPT models · 5-hour", 0, 100, 0},
		{"Claude and GPT models · Weekly", 1.03101, 98.96899, time.Date(2026, 12, 18, 19, 14, 43, 0, time.UTC).UnixMilli()},
	}
	for i, wantWindow := range want {
		got := windows[i]
		if got.Label != wantWindow.label {
			t.Errorf("windows[%d].Label = %q, want %q", i, got.Label, wantWindow.label)
		}
		if math.Abs(got.UsedPercent-wantWindow.used) > 0.001 || math.Abs(got.RemainingPercent-wantWindow.remaining) > 0.001 {
			t.Errorf("windows[%d] = %.5f/%.5f, want %.5f/%.5f",
				i, got.UsedPercent, got.RemainingPercent, wantWindow.used, wantWindow.remaining)
		}
		if got.ResetsAt != wantWindow.resetsAt {
			t.Errorf("windows[%d].ResetsAt = %d, want %d", i, got.ResetsAt, wantWindow.resetsAt)
		}
	}
	if windows[2].Limited {
		t.Errorf("100%% remaining must not be limited: %+v", windows[2])
	}
}

func TestParseACPUsageOutputRejectsFailures(t *testing.T) {
	now := time.Now()
	for name, raw := range map[string]string{
		"error status": `{"status":"ERROR","command":{"data":{"groups":[]}}}`,
		"no windows":   `{"status":"SUCCESS","command":{"data":{"groups":[]}}}`,
		"invalid json": `not json`,
	} {
		if _, err := parseACPUsageOutput([]byte(raw), now); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestACPUsageEnvironmentStripsCredentialOverrides(t *testing.T) {
	environ := []string{
		"HOME=/Users/test",
		"GEMINI_API_KEY=secret",
		"GOOGLE_CLOUD_PROJECT=proj",
		"AGY_CLI_DISABLE_AUTO_UPDATE=false",
		"PATH=/usr/bin",
	}
	got := acpUsageEnvironment(environ)
	joined := strings.Join(got, "\n")
	for _, blocked := range []string{"GEMINI_API_KEY", "GOOGLE_CLOUD_PROJECT", "AGY_CLI_DISABLE_AUTO_UPDATE=false"} {
		if strings.Contains(joined, blocked) {
			t.Errorf("environment still contains %q: %v", blocked, got)
		}
	}
	if !strings.Contains(joined, "HOME=/Users/test") || !strings.Contains(joined, "PATH=/usr/bin") {
		t.Errorf("environment dropped inherited keys: %v", got)
	}
	if strings.Count(joined, "AGY_CLI_DISABLE_AUTO_UPDATE=true") != 1 {
		t.Errorf("environment must set AGY_CLI_DISABLE_AUTO_UPDATE exactly once: %v", got)
	}
}

func TestACPModelsAndCancel(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	type modelsResult struct {
		models []ModelInfo
		err    error
	}
	modelsCh := make(chan modelsResult, 1)
	go func() {
		models, err := prov.Models(context.Background(), "/tmp/models")
		modelsCh <- modelsResult{models: models, err: err}
	}()

	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/models", "")

	var mr modelsResult
	select {
	case mr = <-modelsCh:
	case <-time.After(5 * time.Second):
		t.Fatal("Models did not return")
	}
	if mr.err != nil {
		t.Fatalf("Models: %v", mr.err)
	}
	if len(mr.models) != 2 {
		t.Fatalf("Models = %#v, want 2", mr.models)
	}
	if mr.models[0].Provider != "acp" || mr.models[0].ID != "gemini-4-neon-high" {
		t.Errorf("models[0] = %#v", mr.models[0])
	}

	if err := prov.Cancel(context.Background(), "sess-1"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	cancelMsg := conn.next(t)
	if cancelMsg.Method != "session/cancel" {
		t.Fatalf("request method = %q, want session/cancel", cancelMsg.Method)
	}
	if len(cancelMsg.ID) != 0 {
		t.Errorf("session/cancel must be a notification, got id %s", cancelMsg.ID)
	}
	var cancelParams struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(cancelMsg.Params, &cancelParams); err != nil {
		t.Fatalf("decode session/cancel params: %v", err)
	}
	if cancelParams.SessionID != "sess-1" {
		t.Errorf("session/cancel sessionId = %q", cancelParams.SessionID)
	}
}

func TestACPSendCancelOnContextDone(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, _, err := prov.Send(ctx, SendParams{
			CWD:    "/tmp/cancel",
			Prompt: "long task",
		}, func(StreamEvent) {})
		errCh <- err
	}()

	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/cancel", "")

	promptMsg := conn.next(t)
	if promptMsg.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", promptMsg.Method)
	}

	cancel()

	cancelMsg := conn.next(t)
	if cancelMsg.Method != "session/cancel" {
		t.Fatalf("request method = %q, want session/cancel", cancelMsg.Method)
	}
	conn.reply(promptMsg.ID, map[string]any{"stopReason": "cancelled"})

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Send error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send did not return after cancellation")
	}

	prov.mu.Lock()
	pending := len(prov.pending)
	prov.mu.Unlock()
	if pending != 0 {
		t.Errorf("pending requests after cancellation = %d, want 0", pending)
	}
}

func TestACPPermissionChoosesAgentAllowOption(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	prov.mu.Lock()
	prov.transport = conn.transport()
	prov.mu.Unlock()

	prov.handleServerRequest(nil, rpcMessage{
		ID:     json.RawMessage(`"perm-9"`),
		Method: "session/request_permission",
		Params: json.RawMessage(`{
			"sessionId":"sess-1",
			"options":[
				{"optionId":"deny","name":"Deny","kind":"reject_once"},
				{"optionId":"yes","name":"Allow","kind":"allow_once"}
			]
		}`),
	})

	reply := conn.next(t)
	var result struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil {
		t.Fatalf("decode permission reply: %v", err)
	}
	if result.Outcome.Outcome != "selected" || result.Outcome.OptionID != "yes" {
		t.Errorf("permission outcome = %#v, want selected/yes", result.Outcome)
	}
}

func TestACPPendingKeyDistinguishesStringAndNumberIDs(t *testing.T) {
	if got := pendingKey(json.RawMessage(`"1"`)); got != "s:1" {
		t.Errorf("pendingKey(\"1\") = %q, want s:1", got)
	}
	if got := pendingKey(json.RawMessage(`1`)); got != "n:1" {
		t.Errorf("pendingKey(1) = %q, want n:1", got)
	}
}

func TestACPReadLineHandlesLargeAndOversizedRecords(t *testing.T) {
	const limit = 16

	t.Run("long line within the cap", func(t *testing.T) {
		line, err := readACPLine(bufio.NewReader(strings.NewReader("123456789012345\n")), limit)
		if err != nil {
			t.Fatalf("readACPLine() error = %v", err)
		}
		if string(line) != "123456789012345\n" {
			t.Errorf("readACPLine() = %q", line)
		}
	})

	t.Run("line over the cap", func(t *testing.T) {
		_, err := readACPLine(bufio.NewReader(strings.NewReader("1234567890123456\n")), limit)
		if !errors.Is(err, errACPLineTooLong) {
			t.Fatalf("readACPLine() error = %v, want errACPLineTooLong", err)
		}
	})

	t.Run("four and a half megabytes is accepted", func(t *testing.T) {
		payload := strings.Repeat("a", 4*1024*1024+512*1024) + "\n"
		line, err := readACPLine(bufio.NewReader(strings.NewReader(payload)), acpMaxLineBytes)
		if err != nil {
			t.Fatalf("readACPLine() error = %v, want a large line to be accepted", err)
		}
		if len(line) != len(payload) {
			t.Errorf("readACPLine() length = %d, want %d", len(line), len(payload))
		}
	})
}

type acpErrorReader struct{ err error }

func (r acpErrorReader) Read([]byte) (int, error) { return 0, r.err }
func (r acpErrorReader) Close() error             { return nil }

type acpNopWriteCloser struct{}

func (acpNopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (acpNopWriteCloser) Close() error                { return nil }

func TestACPExitWaitsForFinalResponse(t *testing.T) {
	readR, writeW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	killOne := sync.Once{}
	transport := &ACPTransport{
		Stdin:  acpNopWriteCloser{},
		Stdout: readR,
		Kill: func() error {
			killOne.Do(func() { _ = writeW.Close() })
			return nil
		},
		// The watcher sees the process exit immediately, before the reader has
		// necessarily processed the response that is already in the pipe.
		Wait: func() error { return nil },
	}
	prov := NewACP(ACPConfig{CommandFactory: func() (*ACPTransport, error) { return transport, nil }})
	defer prov.Close()

	err = prov.spawnLocked()
	if err != nil {
		t.Fatalf("spawnLocked: %v", err)
	}

	_, responses, err := prov.sendRequest("initialize", nil)
	if err != nil {
		t.Fatalf("sendRequest: %v", err)
	}
	if _, err := io.WriteString(writeW, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`+"\n"); err != nil {
		t.Fatalf("write response: %v", err)
	}
	_ = writeW.Close()

	select {
	case resp := <-responses:
		if resp.Err != nil {
			t.Fatalf("final response = %+v, want a result (exit won the race?)", resp.Err)
		}
		if !strings.Contains(string(resp.Result), `"ok":true`) {
			t.Errorf("result = %s", resp.Result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader never delivered the final response")
	}
}

func TestACPDefaultFactoryRunsInWorkDir(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "fake-acp")
	if err := os.WriteFile(script, []byte("#!/bin/sh\npwd\ncat > /dev/null\n"), 0o755); err != nil {
		t.Fatalf("write fake acp: %v", err)
	}
	workDir := filepath.Join(t.TempDir(), "acp-work")

	transport, err := defaultACPCommandFactory(ACPConfig{
		Binary:     script,
		Args:       []string{},
		AppDataDir: ".appdata",
		WorkDir:    workDir,
	})()
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	defer func() { _ = transport.Kill() }()

	lines := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(transport.Stdout).ReadString('\n')
		lines <- line
	}()

	select {
	case line := <-lines:
		if got := strings.TrimSpace(line); got != workDir {
			t.Errorf("child cwd = %q, want %q", got, workDir)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child never reported its working directory")
	}
}

func TestACPDefaultFactoryDrainsStdoutBeforeWait(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "fake-acp")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nyes a | head -c 1048576\n"), 0o755); err != nil {
		t.Fatalf("write fake acp: %v", err)
	}

	transport, err := defaultACPCommandFactory(ACPConfig{
		Binary:     script,
		Args:       []string{},
		AppDataDir: ".appdata",
		WorkDir:    t.TempDir(),
	})()
	if err != nil {
		t.Fatalf("factory: %v", err)
	}

	waited := make(chan error, 1)
	go func() { waited <- transport.Wait() }()

	data, err := io.ReadAll(transport.Stdout)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	if len(data) != 1<<20 {
		t.Fatalf("read %d bytes, want %d (Wait truncated the pipe?)", len(data), 1<<20)
	}
	for _, b := range data {
		if b != 'a' && b != '\n' {
			t.Fatalf("unexpected byte %q in stdout", b)
		}
	}

	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return")
	}
}

func TestACPReadLoopKillsTransportOnReaderFailure(t *testing.T) {
	prov := NewACP(ACPConfig{CommandFactory: func() (*ACPTransport, error) {
		return nil, errors.New("unused")
	}})

	killed := make(chan struct{})
	transport := &ACPTransport{
		Stdin:  acpNopWriteCloser{},
		Stdout: acpErrorReader{err: errors.New("stdout exploded")},
		Kill: func() error {
			close(killed)
			return nil
		},
	}

	exited := make(chan struct{})
	prov.wg.Add(1)
	go prov.readLoop(transport, func() { close(exited) })

	select {
	case <-killed:
	case <-time.After(5 * time.Second):
		t.Fatal("readLoop did not kill the transport after a reader failure")
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("readLoop did not report exit")
	}
}

func TestACPConcurrentPromptsStreamInParallel(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	// Two different threads share the single antigravity process. Both Send
	// calls must post session/prompt before either turn receives a terminal
	// response; a cross-prompt lock would deadlock this test.
	_, firstCh := startACPSend(prov, SendParams{CWD: "/tmp/parallel-a", Prompt: "first"})
	_, secondCh := startACPSend(prov, SendParams{CWD: "/tmp/parallel-b", Prompt: "second"})

	conn.handleInitialize(t)

	// Both Sends create their own ACP session concurrently.
	newRequests := make([]rpcMessage, 0, 2)
	for i := 0; i < 2; i++ {
		msg := conn.next(t)
		if msg.Method != "session/new" {
			t.Fatalf("request method = %q, want session/new", msg.Method)
		}
		newRequests = append(newRequests, msg)
	}
	sessionIDs := []string{"sess-parallel-a", "sess-parallel-b"}
	for i, msg := range newRequests {
		conn.reply(msg.ID, map[string]any{
			"sessionId": sessionIDs[i],
			"models": map[string]any{
				"availableModels": []map[string]any{},
				"currentModelId":  "",
			},
		})
	}

	// Collect both prompts before answering either one.
	prompts := make(map[string]rpcMessage, 2)
	for i := 0; i < 2; i++ {
		msg := conn.next(t)
		if msg.Method != "session/prompt" {
			t.Fatalf("request method = %q, want session/prompt", msg.Method)
		}
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			t.Fatalf("decode session/prompt params: %v", err)
		}
		if params.SessionID == "" {
			t.Fatal("session/prompt missing sessionId")
		}
		prompts[params.SessionID] = msg
		// Stream while the other turn is still unresolved.
		conn.notify("session/update", map[string]any{
			"sessionId": params.SessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": params.SessionID},
			},
		})
	}
	if len(prompts) != 2 {
		t.Fatalf("distinct session prompts = %d, want 2", len(prompts))
	}

	for _, msg := range prompts {
		conn.reply(msg.ID, map[string]any{"stopReason": "end_turn"})
	}

	seen := make(map[string]string, 2)
	for _, ch := range []<-chan acpSendResult{firstCh, secondCh} {
		res := waitACPResult(t, ch)
		if res.err != nil {
			t.Fatalf("Send: %v", res.err)
		}
		seen[res.sessionID] = res.text
	}
	for _, sessionID := range sessionIDs {
		if seen[sessionID] != sessionID {
			t.Errorf("turn %s text = %q, want %q", sessionID, seen[sessionID], sessionID)
		}
	}
}

func TestACPIdleReaperKillsAndRestarts(t *testing.T) {
	created := make(chan *fakeACPConn, 4)
	factory := func() (*ACPTransport, error) {
		conn := newFakeACPConn(t)
		created <- conn
		return conn.transport(), nil
	}
	reaped := make(chan struct{}, 4)
	probeCalls := 0
	prov := NewACP(ACPConfig{
		CommandFactory: factory,
		IdleTimeout:    30 * time.Millisecond,
		OnReap: func([]string) {
			select {
			case reaped <- struct{}{}:
			default:
			}
		},
		UsageProbe: func(context.Context) ([]QuotaWindow, error) {
			probeCalls++
			return []QuotaWindow{{Label: "Rolling", UsedPercent: 12, RemainingPercent: 88}}, nil
		},
	})
	defer prov.Close()

	// Warm the live quota cache before the reaper fires.
	quota, err := prov.Quota(context.Background())
	if err != nil || quota == nil || len(quota.Windows) != 1 || quota.Windows[0].UsedPercent != 12 {
		t.Fatalf("initial Quota = %+v, %v; want 12%% live window", quota, err)
	}

	recvConn := func() *fakeACPConn {
		t.Helper()
		select {
		case conn := <-created:
			return conn
		case <-time.After(5 * time.Second):
			t.Fatal("provider did not spawn a process")
			return nil
		}
	}

	// First turn: spawn, initialize, prompt, complete.
	_, resultCh := startACPSend(prov, SendParams{CWD: "/tmp/r1", Prompt: "one"})
	conn1 := recvConn()
	conn1.handleInitialize(t)
	conn1.handleSessionNew(t, "/tmp/r1", "")
	prompt1 := conn1.next(t)
	if prompt1.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", prompt1.Method)
	}
	conn1.notify("session/update", acpUpdate("agent_message_chunk", map[string]any{
		"content": map[string]any{"type": "text", "text": "one"},
	}))
	conn1.reply(prompt1.ID, map[string]any{"stopReason": "end_turn"})

	if res := waitACPResult(t, resultCh); res.err != nil {
		t.Fatalf("first Send: %v", res.err)
	}

	select {
	case <-reaped:
	case <-time.After(5 * time.Second):
		t.Fatal("idle reaper never fired")
	}
	select {
	case <-conn1.killed:
	default:
		t.Fatal("idle reaper did not kill the child process")
	}

	// The idle reap must not wipe the cached quota snapshot or respawn the
	// usage probe.
	quota, err = prov.Quota(context.Background())
	if err != nil || quota == nil || len(quota.Windows) != 1 || quota.Windows[0].UsedPercent != 12 {
		t.Fatalf("Quota after idle reap = %+v, %v; want cached 12%% window", quota, err)
	}
	if probeCalls != 1 {
		t.Fatalf("usage probe calls after idle reap = %d, want 1 (cache preserved)", probeCalls)
	}

	// Second turn with a stale session id: the provider must re-spawn and
	// create a fresh session because the reaper cleared them.
	_, resultCh = startACPSend(prov, SendParams{
		SessionID: "sess-1",
		CWD:       "/tmp/r2",
		Prompt:    "two",
	})
	conn2 := recvConn()
	conn2.handleInitialize(t)
	conn2.handleSessionNew(t, "/tmp/r2", "")
	prompt2 := conn2.next(t)
	if prompt2.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", prompt2.Method)
	}
	conn2.reply(prompt2.ID, map[string]any{"stopReason": "end_turn"})

	if res := waitACPResult(t, resultCh); res.err != nil {
		t.Fatalf("second Send: %v", res.err)
	}
}

// --- reliability --------------------------------------------------------

type acpModelsResult struct {
	models []ModelInfo
	err    error
}

func startACPModels(prov *ACPProvider, cwd string) <-chan acpModelsResult {
	ch := make(chan acpModelsResult, 1)
	go func() {
		models, err := prov.Models(context.Background(), cwd)
		ch <- acpModelsResult{models: models, err: err}
	}()
	return ch
}

func waitACPModels(t *testing.T, ch <-chan acpModelsResult) acpModelsResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("Models did not return")
		return acpModelsResult{}
	}
}

func waitACPConn(t *testing.T, created <-chan *fakeACPConn) *fakeACPConn {
	t.Helper()
	select {
	case conn := <-created:
		return conn
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not spawn a process")
		return nil
	}
}

func TestACPModelsCachesForProcessLifetime(t *testing.T) {
	created := make(chan *fakeACPConn, 4)
	reaped := make(chan struct{}, 4)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) {
			conn := newFakeACPConn(t)
			created <- conn
			return conn.transport(), nil
		},
		IdleTimeout: time.Hour,
		OnReap: func([]string) {
			select {
			case reaped <- struct{}{}:
			default:
			}
		},
	})
	defer prov.Close()

	modelsCh := startACPModels(prov, "/tmp/models-a")
	conn1 := waitACPConn(t, created)
	conn1.handleInitialize(t)
	conn1.handleSessionNew(t, "/tmp/models-a", "")

	first := waitACPModels(t, modelsCh)
	if first.err != nil {
		t.Fatalf("Models: %v", first.err)
	}
	if len(first.models) != 2 || first.models[0].ID != "gemini-4-neon-high" {
		t.Fatalf("Models = %#v", first.models)
	}

	// A second /api/models must be served from the cache: no new session/new,
	// no new child process.
	modelsCh = startACPModels(prov, "/tmp/models-b")
	second := waitACPModels(t, modelsCh)
	if second.err != nil {
		t.Fatalf("cached Models: %v", second.err)
	}
	if len(second.models) != len(first.models) || second.models[0].ID != first.models[0].ID {
		t.Fatalf("cached models = %#v, want %#v", second.models, first.models)
	}
	select {
	case <-created:
		t.Fatal("second Models call spawned a new ACP process")
	default:
	}

	// Nothing stray (a leaked session/new) is queued on the wire either.
	if err := prov.Cancel(context.Background(), "sess-1"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if msg := conn1.next(t); msg.Method != "session/cancel" {
		t.Fatalf("next wire message = %q, want session/cancel (a leaked session/new?)", msg.Method)
	}

	// The process dying invalidates both the sessions and the model cache.
	conn1.kill()
	select {
	case <-reaped:
	case <-time.After(5 * time.Second):
		t.Fatal("transport exit did not invoke OnReap")
	}

	prov.mu.Lock()
	sessions := len(prov.sessions)
	cached := prov.modelCache
	prov.mu.Unlock()
	if sessions != 0 {
		t.Errorf("sessions after exit = %d, want 0", sessions)
	}
	if cached != nil {
		t.Errorf("model cache survived the process: %#v", cached)
	}

	modelsCh = startACPModels(prov, "/tmp/models-c")
	conn2 := waitACPConn(t, created)
	conn2.handleInitialize(t)
	conn2.handleSessionNew(t, "/tmp/models-c", "")
	third := waitACPModels(t, modelsCh)
	if third.err != nil {
		t.Fatalf("Models after restart: %v", third.err)
	}
	if len(third.models) != 2 {
		t.Fatalf("models after restart = %#v", third.models)
	}
}

func TestACPTransportExitClearsSessions(t *testing.T) {
	created := make(chan *fakeACPConn, 4)
	reaped := make(chan struct{}, 4)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) {
			conn := newFakeACPConn(t)
			created <- conn
			return conn.transport(), nil
		},
		IdleTimeout: time.Hour,
		OnReap: func([]string) {
			select {
			case reaped <- struct{}{}:
			default:
			}
		},
	})
	defer prov.Close()

	_, resultCh := startACPSend(prov, SendParams{CWD: "/tmp/exit-1", Prompt: "one"})
	conn1 := waitACPConn(t, created)
	conn1.handleInitialize(t)
	conn1.handleSessionNew(t, "/tmp/exit-1", "")
	prompt1 := conn1.next(t)
	if prompt1.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", prompt1.Method)
	}
	conn1.reply(prompt1.ID, map[string]any{"stopReason": "end_turn"})
	if res := waitACPResult(t, resultCh); res.err != nil {
		t.Fatalf("first Send: %v", res.err)
	}

	// The child dies unexpectedly (crash, kill -9): the cached session id is
	// dead, so the very next turn must open a fresh session instead of reusing
	// it against a brand-new process.
	conn1.kill()
	select {
	case <-reaped:
	case <-time.After(5 * time.Second):
		t.Fatal("transport exit did not invoke OnReap")
	}

	_, resultCh = startACPSend(prov, SendParams{
		SessionID: "sess-1",
		CWD:       "/tmp/exit-2",
		Prompt:    "two",
	})
	conn2 := waitACPConn(t, created)
	conn2.handleInitialize(t)
	conn2.handleSessionNew(t, "/tmp/exit-2", "")
	prompt2 := conn2.next(t)
	if prompt2.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt on the fresh session", prompt2.Method)
	}
	conn2.reply(prompt2.ID, map[string]any{"stopReason": "end_turn"})
	if res := waitACPResult(t, resultCh); res.err != nil {
		t.Fatalf("second Send: %v", res.err)
	}
}

func TestACPToolTerminalStatusClearsActiveTools(t *testing.T) {
	for _, status := range []string{"cancelled", "error"} {
		t.Run(status, func(t *testing.T) {
			conn := newFakeACPConn(t)
			prov := NewACP(ACPConfig{
				CommandFactory:  func() (*ACPTransport, error) { return conn.transport(), nil },
				IdleTimeout:     time.Hour,
				TurnIdleTimeout: 100 * time.Millisecond,
				TurnSilentCap:   time.Hour,
			})
			defer prov.Close()

			_, resultCh := startACPSend(prov, SendParams{CWD: "/tmp/tool-terminal", Prompt: "run"})
			conn.handleInitialize(t)
			conn.handleSessionNew(t, "/tmp/tool-terminal", "")
			prompt := conn.next(t)
			if prompt.Method != "session/prompt" {
				t.Fatalf("request method = %q, want session/prompt", prompt.Method)
			}
			conn.notify("session/update", acpUpdate("tool_call", map[string]any{
				"toolCallId": "tool-1",
				"name":       "run_command",
				"status":     "in_progress",
				"args":       map[string]any{"CommandLine": "echo hi"},
			}))
			conn.notify("session/update", acpUpdate("tool_call_update", map[string]any{
				"toolCallId": "tool-1",
				"name":       "run_command",
				"status":     status,
			}))

			res := waitACPResult(t, resultCh)
			if res.err == nil || !strings.Contains(res.err.Error(), "idle") {
				t.Fatalf("Send error = %v, want an idle timeout after terminal tool status %q", res.err, status)
			}
			if msg := conn.next(t); msg.Method != "session/cancel" {
				t.Fatalf("request method = %q, want session/cancel", msg.Method)
			}
		})
	}
}

func TestACPTurnStuckToolReleasedAfterSilentCap(t *testing.T) {
	conn := newFakeACPConn(t)
	const silentCap = 150 * time.Millisecond
	prov := NewACP(ACPConfig{
		CommandFactory:  func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:     time.Hour,
		TurnIdleTimeout: 20 * time.Millisecond,
		TurnSilentCap:   silentCap,
	})
	defer prov.Close()

	startedAt := time.Now()
	_, resultCh := startACPSend(prov, SendParams{CWD: "/tmp/stuck-tool", Prompt: "run"})
	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/stuck-tool", "")
	prompt := conn.next(t)
	if prompt.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", prompt.Method)
	}
	conn.notify("session/update", acpUpdate("tool_call", map[string]any{
		"toolCallId": "tool-stuck",
		"name":       "run_command",
		"status":     "in_progress",
		"args":       map[string]any{"CommandLine": "sleep infinity"},
	}))

	res := waitACPResult(t, resultCh)
	if res.err == nil || !strings.Contains(res.err.Error(), "idle") {
		t.Fatalf("Send error = %v, want an idle timeout after the silent cap", res.err)
	}
	if elapsed := time.Since(startedAt); elapsed < silentCap {
		t.Fatalf("Send returned after %s, before silent cap %s", elapsed, silentCap)
	}
	if msg := conn.next(t); msg.Method != "session/cancel" {
		t.Fatalf("request method = %q, want session/cancel", msg.Method)
	}
}

func TestACPTurnIdleTimeoutAborts(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory:  func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:     time.Hour,
		TurnIdleTimeout: 50 * time.Millisecond,
	})
	defer prov.Close()

	_, resultCh := startACPSend(prov, SendParams{CWD: "/tmp/idle", Prompt: "hang"})
	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/idle", "")
	if prompt := conn.next(t); prompt.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", prompt.Method)
	}

	res := waitACPResult(t, resultCh)
	if res.err == nil || !strings.Contains(res.err.Error(), "idle") {
		t.Fatalf("Send error = %v, want an idle timeout", res.err)
	}

	// The orphaned agent turn is cancelled so it does not keep working.
	if msg := conn.next(t); msg.Method != "session/cancel" {
		t.Fatalf("request method = %q, want session/cancel", msg.Method)
	}
}

const testSubagentUUID = "123e4567-e89b-12d3-a456-426614174000"

func applyTurnUpdate(t *testing.T, turn *acpTurn, kind string, fields map[string]any) {
	t.Helper()
	update := map[string]any{"sessionUpdate": kind}
	for key, value := range fields {
		update[key] = value
	}
	raw, err := json.Marshal(update)
	if err != nil {
		t.Fatalf("marshal %s update: %v", kind, err)
	}
	turn.apply(raw)
}

func acpContentBlock(text string) []map[string]any {
	return []map[string]any{{
		"type":    "content",
		"content": map[string]any{"type": "text", "text": text},
	}}
}

func subagentEvents(events []StreamEvent) []StreamEvent {
	out := make([]StreamEvent, 0, 2)
	for _, event := range events {
		if event.Type == EventSubagent {
			out = append(out, event)
		}
	}
	return out
}

func TestACPTurnInvokeSubagentBecomesNativeSubagent(t *testing.T) {
	collector := &eventCollector{}
	turn := newACPTurn("thr_native", "model", collector.add)

	applyTurnUpdate(t, turn, "tool_call", map[string]any{
		"toolCallId": "toolu_invoke",
		"name":       "invoke_subagent",
		"status":     "in_progress",
		"args": map[string]any{
			"Role":     "Explorer",
			"TypeName": "explore",
			"Prompt":   "Map the repo\ncarefully",
			"Model":    "gemini-4-neon-high",
		},
	})
	applyTurnUpdate(t, turn, "tool_call_update", map[string]any{
		"toolCallId": "toolu_invoke",
		"name":       "invoke_subagent",
		"status":     "completed",
		"content":    acpContentBlock(`{"conversationId":"` + testSubagentUUID + `"}`),
	})

	events := collector.snapshot()
	for _, event := range events {
		if event.Type == EventToolStart || event.Type == EventToolEnd {
			t.Fatalf("invoke_subagent leaked a flat parent tool event: %+v", event)
		}
	}
	subs := subagentEvents(events)
	if len(subs) != 1 {
		t.Fatalf("subagent events = %d, want 1 (%#v)", len(subs), events)
	}
	event := subs[0]
	if !event.Native {
		t.Error("subagent event is not marked native")
	}
	if event.ToolID != testSubagentUUID {
		t.Errorf("subagent ToolID = %q, want %q", event.ToolID, testSubagentUUID)
	}
	if event.ToolName != "Explorer" {
		t.Errorf("subagent title = %q, want Explorer", event.ToolName)
	}
	if event.Status != "running" {
		t.Errorf("subagent status = %q, want running", event.Status)
	}
	if !strings.Contains(event.Summary, "Map the repo carefully") {
		t.Errorf("subagent summary = %q, want the one-line prompt", event.Summary)
	}
}

func TestACPTurnGroupsNativeSubagentToolUpdates(t *testing.T) {
	collector := &eventCollector{}
	turn := newACPTurn("thr_group", "model", collector.add)
	otherUUID := "223e4567-e89b-12d3-a456-426614174111"

	applyTurnUpdate(t, turn, "tool_call", map[string]any{
		"toolCallId": testSubagentUUID + ":call_1",
		"name":       "read_file",
		"status":     "in_progress",
		"args":       map[string]any{"Path": "README.md"},
	})
	applyTurnUpdate(t, turn, "tool_call", map[string]any{
		"toolCallId": otherUUID + ":call_9",
		"name":       "grep",
		"status":     "in_progress",
		"args":       map[string]any{"pattern": "delegate"},
	})
	applyTurnUpdate(t, turn, "tool_call_update", map[string]any{
		"toolCallId": testSubagentUUID + ":call_1",
		"name":       "read_file",
		"status":     "completed",
		"content":    acpContentBlock("README contents"),
	})

	events := collector.snapshot()
	for _, event := range events {
		if event.Type == EventToolStart || event.Type == EventToolEnd {
			t.Fatalf("prefixed subagent tool leaked a flat parent event: %+v", event)
		}
	}
	subs := subagentEvents(events)
	if len(subs) != 3 {
		t.Fatalf("subagent events = %d, want 3 (%#v)", len(subs), events)
	}
	if subs[0].ToolID != testSubagentUUID || subs[0].SubagentTool == nil {
		t.Fatalf("first subagent event = %+v", subs[0])
	}
	if got := subs[0].SubagentTool; got.ID != "call_1" || got.Name != "read_file" || got.Summary != "README.md" {
		t.Errorf("first tool update = %+v", got)
	}
	if subs[1].ToolID != otherUUID || subs[1].SubagentTool == nil || subs[1].SubagentTool.ID != "call_9" {
		t.Errorf("second subagent event = %+v", subs[1])
	}
	last := subs[2]
	if last.SubagentTool == nil || last.SubagentTool.Status != "completed" || last.SubagentTool.Summary != "README contents" {
		t.Errorf("terminal tool update = %+v", last.SubagentTool)
	}
	if !strings.Contains(last.Summary, "read_file") {
		t.Errorf("subagent summary = %q, want the tool name", last.Summary)
	}

	found := false
	for _, summary := range turn.summaries {
		if strings.Contains(summary, "read_file") && strings.Contains(summary, "README contents") {
			found = true
		}
	}
	if !found {
		t.Errorf("turn summaries = %#v, want a read_file line", turn.summaries)
	}
}

func TestACPTurnNativeToolBeforeInvokeUpgradesTitle(t *testing.T) {
	collector := &eventCollector{}
	turn := newACPTurn("thr_order", "model", collector.add)

	applyTurnUpdate(t, turn, "tool_call", map[string]any{
		"toolCallId": testSubagentUUID + ":call_1",
		"name":       "grep",
		"status":     "in_progress",
		"args":       map[string]any{"pattern": "todo"},
	})
	first := subagentEvents(collector.snapshot())
	if len(first) != 1 || first[0].ToolName != "Subagent" {
		t.Fatalf("fallback subagent = %+v, want title Subagent", first)
	}

	applyTurnUpdate(t, turn, "tool_call", map[string]any{
		"toolCallId": "toolu_invoke",
		"name":       "invoke_subagent",
		"status":     "in_progress",
		"args": map[string]any{
			"Role":     "Reviewer",
			"TypeName": "review",
			"Prompt":   "Review the change",
		},
	})
	applyTurnUpdate(t, turn, "tool_call_update", map[string]any{
		"toolCallId": "toolu_invoke",
		"name":       "invoke_subagent",
		"status":     "completed",
		"content":    acpContentBlock(`{"conversation_id":"` + testSubagentUUID + `"}`),
	})

	subs := subagentEvents(collector.snapshot())
	if len(subs) != 2 {
		t.Fatalf("subagent events = %d, want 2 (%#v)", len(subs), subs)
	}
	if subs[1].ToolName != "Reviewer" || subs[1].Status != "running" {
		t.Errorf("upgraded subagent = %+v, want Reviewer/running", subs[1])
	}
	if got := turn.ensureNativeSubagent(testSubagentUUID).title; got != "Reviewer" {
		t.Errorf("tracked title = %q, want Reviewer", got)
	}
}

func TestACPTurnManageSubagentsKillCancelsNativeSubagent(t *testing.T) {
	collector := &eventCollector{}
	turn := newACPTurn("thr_kill", "model", collector.add)

	applyTurnUpdate(t, turn, "tool_call", map[string]any{
		"toolCallId": testSubagentUUID + ":call_1",
		"name":       "grep",
		"status":     "in_progress",
	})
	applyTurnUpdate(t, turn, "tool_call", map[string]any{
		"toolCallId": "toolu_manage",
		"name":       "manage_subagents",
		"status":     "in_progress",
		"args":       map[string]any{"Action": "kill", "SubagentId": testSubagentUUID},
	})
	applyTurnUpdate(t, turn, "tool_call_update", map[string]any{
		"toolCallId": "toolu_manage",
		"name":       "manage_subagents",
		"status":     "completed",
		"args":       map[string]any{"Action": "kill", "SubagentId": testSubagentUUID},
	})

	subs := subagentEvents(collector.snapshot())
	if len(subs) == 0 {
		t.Fatal("no subagent events")
	}
	last := subs[len(subs)-1]
	if last.ToolID != testSubagentUUID || last.Status != "cancelled" || !last.Native {
		t.Errorf("kill event = %+v, want cancelled native subagent", last)
	}
}

func TestACPTurnFinalizeSubagents(t *testing.T) {
	for _, status := range []string{"done", "cancelled", "error"} {
		t.Run(status, func(t *testing.T) {
			collector := &eventCollector{}
			turn := newACPTurn("thr_finalize", "model", collector.add)
			applyTurnUpdate(t, turn, "tool_call", map[string]any{
				"toolCallId": testSubagentUUID + ":call_1",
				"name":       "grep",
				"status":     "in_progress",
			})

			turn.finalizeSubagents(status)

			subs := subagentEvents(collector.snapshot())
			if len(subs) != 2 {
				t.Fatalf("subagent events = %d, want running + terminal (%#v)", len(subs), subs)
			}
			last := subs[len(subs)-1]
			if last.ToolID != testSubagentUUID || last.Status != status || !last.Native {
				t.Errorf("terminal event = %+v, want %s native", last, status)
			}

			// A second finalize must not emit again.
			turn.finalizeSubagents(status)
			if got := len(subagentEvents(collector.snapshot())); got != 2 {
				t.Errorf("second finalize emitted %d events, want 2 total", got)
			}
		})
	}
}

// startFinalizeTurn starts one ACP turn and registers a native subagent through
// an invoke_subagent completion, returning everything the caller needs to drive
// the prompt response deterministically.
func startFinalizeTurn(t *testing.T) (*fakeACPConn, *eventCollector, <-chan acpSendResult, context.CancelFunc, json.RawMessage) {
	t.Helper()
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	t.Cleanup(func() { _ = prov.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	collector := &eventCollector{}
	resultCh := make(chan acpSendResult, 1)
	go func() {
		sid, text, summaries, err := prov.Send(ctx, SendParams{
			ThreadID: "thr_send_finalize",
			CWD:      "/tmp/finalize",
			Prompt:   "spawn a subagent",
		}, collector.add)
		resultCh <- acpSendResult{sessionID: sid, text: text, summaries: summaries, err: err}
	}()

	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/finalize", "")
	prompt := conn.next(t)
	if prompt.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", prompt.Method)
	}
	conn.notify("session/update", acpUpdate("tool_call_update", map[string]any{
		"toolCallId": "toolu_invoke",
		"name":       "invoke_subagent",
		"status":     "completed",
		"args": map[string]any{
			"Role":   "Explorer",
			"Prompt": "Map the repo",
		},
		"content": acpContentBlock(`{"conversationId":"` + testSubagentUUID + `"}`),
	}))
	return conn, collector, resultCh, cancel, prompt.ID
}

func assertFinalSubagentStatus(t *testing.T, collector *eventCollector, want string) {
	t.Helper()
	subs := subagentEvents(collector.snapshot())
	if len(subs) == 0 {
		t.Fatal("no subagent events")
	}
	last := subs[len(subs)-1]
	if last.ToolID != testSubagentUUID || last.Status != want || !last.Native {
		t.Errorf("terminal subagent event = %+v, want %s native", last, want)
	}
}

func TestACPSendFinalizesRunningSubagents(t *testing.T) {
	t.Run("clean turn", func(t *testing.T) {
		conn, collector, resultCh, _, promptID := startFinalizeTurn(t)
		conn.reply(promptID, map[string]any{"stopReason": "end_turn"})
		res := waitACPResult(t, resultCh)
		if res.err != nil {
			t.Fatalf("Send: %v", res.err)
		}
		assertFinalSubagentStatus(t, collector, "done")
	})

	t.Run("cancelled turn", func(t *testing.T) {
		conn, collector, resultCh, cancel, promptID := startFinalizeTurn(t)
		cancel()
		if msg := conn.next(t); msg.Method != "session/cancel" {
			t.Fatalf("request method = %q, want session/cancel", msg.Method)
		}
		conn.reply(promptID, map[string]any{"stopReason": "cancelled"})
		res := waitACPResult(t, resultCh)
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("Send error = %v, want context.Canceled", res.err)
		}
		assertFinalSubagentStatus(t, collector, "cancelled")
	})

	t.Run("failed turn", func(t *testing.T) {
		conn, collector, resultCh, _, promptID := startFinalizeTurn(t)
		conn.replyError(promptID, -32000, "boom")
		res := waitACPResult(t, resultCh)
		if res.err == nil || !strings.Contains(res.err.Error(), "boom") {
			t.Fatalf("Send error = %v, want boom", res.err)
		}
		assertFinalSubagentStatus(t, collector, "error")
	})
}

func (f *fakeACPConn) handleInitializeWithCapabilities(t *testing.T, caps map[string]any) {
	t.Helper()
	msg := f.next(t)
	if msg.Method != "initialize" {
		t.Fatalf("request method = %q, want initialize", msg.Method)
	}
	f.reply(msg.ID, map[string]any{
		"protocolVersion":   1,
		"agentCapabilities": caps,
		"agentInfo":         map[string]any{"name": "fake-acp", "version": "1.0.0"},
	})
}

func TestACPName(t *testing.T) {
	t.Run("defaults to acp", func(t *testing.T) {
		prov := NewACP(ACPConfig{})
		defer func() { _ = prov.Close() }()
		if got := prov.Name(); got != "acp" {
			t.Fatalf("Name() = %q, want acp", got)
		}
	})

	t.Run("custom name", func(t *testing.T) {
		prov := NewACP(ACPConfig{Name: "gemini-acp"})
		defer func() { _ = prov.Close() }()
		if got := prov.Name(); got != "gemini-acp" {
			t.Fatalf("Name() = %q, want gemini-acp", got)
		}
	})
}

func TestACPInitializeCapabilityParsing(t *testing.T) {
	tests := []struct {
		name string
		caps map[string]any
		want Capabilities
	}{
		{
			name: "empty result keeps backward-compatible defaults",
			caps: map[string]any{},
			want: Capabilities{SupportsMCP: true, SupportsImages: true},
		},
		{
			name: "camelCase false overrides defaults",
			caps: map[string]any{
				"mcpCapabilities":    map[string]any{"http": false},
				"promptCapabilities": map[string]any{"image": false},
				"loadSession":        false,
			},
			want: Capabilities{},
		},
		{
			name: "snake_case aliases are accepted",
			caps: map[string]any{
				"mcp_capabilities":    map[string]any{"http": true},
				"prompt_capabilities": map[string]any{"image": true},
				"load_session":        true,
			},
			want: Capabilities{SupportsMCP: true, SupportsImages: true, SupportsSessionLoad: true},
		},
		{
			name: "loadSession true disables other defaults only when present",
			caps: map[string]any{"loadSession": true},
			want: Capabilities{SupportsMCP: true, SupportsImages: true, SupportsSessionLoad: true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn := newFakeACPConn(t)
			prov := NewACP(ACPConfig{
				CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
				IdleTimeout:    time.Hour,
			})
			defer func() { _ = prov.Close() }()

			started := make(chan error, 1)
			go func() { started <- prov.ensureStarted(context.Background()) }()
			conn.handleInitializeWithCapabilities(t, tc.caps)

			select {
			case err := <-started:
				if err != nil {
					t.Fatalf("ensureStarted: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ensureStarted did not return")
			}
			if got := prov.Capabilities(); got != tc.want {
				t.Fatalf("Capabilities() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestACPSendOmitsMCPServersWhenHTTPUnsupported(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer func() { _ = prov.Close() }()

	_, resultCh := startACPSend(prov, SendParams{
		CWD:    "/tmp/no-mcp",
		Prompt: "hi",
		MCPURL: "http://127.0.0.1:7337/mcp",
	})
	conn.handleInitializeWithCapabilities(t, map[string]any{
		"mcpCapabilities": map[string]any{"http": false},
	})
	conn.handleSessionNew(t, "/tmp/no-mcp", "")

	prompt := conn.next(t)
	if prompt.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", prompt.Method)
	}
	conn.reply(prompt.ID, map[string]any{"stopReason": "end_turn"})

	if res := waitACPResult(t, resultCh); res.err != nil {
		t.Fatalf("Send: %v", res.err)
	}
}

func TestACPSendRejectsImagesWhenImageUnsupported(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer func() { _ = prov.Close() }()

	imagePath := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(imagePath, []byte("not-really-a-png"), 0o600); err != nil {
		t.Fatalf("write image: %v", err)
	}
	_, resultCh := startACPSend(prov, SendParams{
		CWD:    "/tmp/no-images",
		Prompt: "describe",
		Attachments: []ImageAttachment{
			{Name: "shot.png", MimeType: "image/png", Path: imagePath},
		},
	})
	conn.handleInitializeWithCapabilities(t, map[string]any{
		"promptCapabilities": map[string]any{"image": false},
	})

	res := waitACPResult(t, resultCh)
	if res.err == nil || res.err.Error() != "acp: provider does not support image attachments" {
		t.Fatalf("Send error = %v, want unsupported image attachments", res.err)
	}

	// Send must fail before opening a session; the next wire message is the
	// explicit cancel notification, not a leaked session/new.
	if err := prov.Cancel(context.Background(), "sess-none"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if msg := conn.next(t); msg.Method != "session/cancel" {
		t.Fatalf("next wire message = %q, want session/cancel (a leaked session/new?)", msg.Method)
	}
}

func TestACPSendLoadsUnknownSessionWhenSupported(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer func() { _ = prov.Close() }()

	recoverCalls := 0
	_, resultCh := startACPSend(prov, SendParams{
		ThreadID:  "thr_load",
		SessionID: "sess-saved",
		CWD:       "/tmp/saved",
		Model:     "claude-sonnet-5-5-low",
		Prompt:    "continue",
		MCPURL:    "http://127.0.0.1:7337/mcp",
		RecoverContext: func() (string, error) {
			recoverCalls++
			return "RECOVERED", nil
		},
	})
	conn.handleInitializeWithCapabilities(t, map[string]any{"loadSession": true})

	loadMsg := conn.next(t)
	if loadMsg.Method != "session/load" {
		t.Fatalf("request method = %q, want session/load", loadMsg.Method)
	}
	var loadParams struct {
		SessionID  string `json:"sessionId"`
		CWD        string `json:"cwd"`
		MCPServers []struct {
			Type string `json:"type"`
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(loadMsg.Params, &loadParams); err != nil {
		t.Fatalf("decode session/load params: %v", err)
	}
	if loadParams.SessionID != "sess-saved" || loadParams.CWD != "/tmp/saved" {
		t.Errorf("session/load params = %#v", loadParams)
	}
	if len(loadParams.MCPServers) != 1 || loadParams.MCPServers[0].URL != "http://127.0.0.1:7337/mcp" {
		t.Errorf("session/load mcpServers = %#v", loadParams.MCPServers)
	}
	conn.reply(loadMsg.ID, map[string]any{})

	modelMsg := conn.next(t)
	if modelMsg.Method != "session/set_model" {
		t.Fatalf("request method = %q, want session/set_model", modelMsg.Method)
	}
	var modelParams struct {
		SessionID string `json:"sessionId"`
		ModelID   string `json:"modelId"`
	}
	if err := json.Unmarshal(modelMsg.Params, &modelParams); err != nil {
		t.Fatalf("decode set_model params: %v", err)
	}
	if modelParams.SessionID != "sess-saved" || modelParams.ModelID != "claude-sonnet-5-5-low" {
		t.Errorf("set_model params = %#v", modelParams)
	}
	conn.reply(modelMsg.ID, map[string]any{})

	promptMsg := conn.next(t)
	if promptMsg.Method != "session/prompt" {
		t.Fatalf("request method = %q, want session/prompt", promptMsg.Method)
	}
	var promptParams struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	if err := json.Unmarshal(promptMsg.Params, &promptParams); err != nil {
		t.Fatalf("decode prompt params: %v", err)
	}
	if promptParams.SessionID != "sess-saved" || len(promptParams.Prompt) != 1 || promptParams.Prompt[0].Text != "continue" {
		t.Errorf("session/prompt params = %#v", promptParams)
	}
	conn.reply(promptMsg.ID, map[string]any{"stopReason": "end_turn"})

	res := waitACPResult(t, resultCh)
	if res.err != nil {
		t.Fatalf("Send: %v", res.err)
	}
	if res.sessionID != "sess-saved" {
		t.Errorf("sessionID = %q, want sess-saved", res.sessionID)
	}
	if recoverCalls != 0 {
		t.Errorf("RecoverContext called %d times after successful session/load, want 0", recoverCalls)
	}
}

func TestACPSendRecoversUnknownSessionIntoFreshSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		initCaps   map[string]any
		loadResult bool
	}{
		{name: "loadSession unsupported", initCaps: map[string]any{}},
		{name: "loadSession fails", initCaps: map[string]any{"loadSession": true}, loadResult: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := newFakeACPConn(t)
			prov := NewACP(ACPConfig{
				CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
				IdleTimeout:    time.Hour,
			})
			defer func() { _ = prov.Close() }()

			recoverCalls := 0
			_, resultCh := startACPSend(prov, SendParams{
				ThreadID:  "thr_recover",
				SessionID: "sess-gone",
				CWD:       "/tmp/recover",
				Prompt:    "what did we decide?",
				RecoverContext: func() (string, error) {
					recoverCalls++
					return "EARLIER TRANSCRIPT", nil
				},
			})
			conn.handleInitializeWithCapabilities(t, tc.initCaps)

			if tc.loadResult {
				loadMsg := conn.next(t)
				if loadMsg.Method != "session/load" {
					t.Fatalf("request method = %q, want session/load", loadMsg.Method)
				}
				conn.replyError(loadMsg.ID, -32602, "session not found")
			}

			conn.handleSessionNew(t, "/tmp/recover", "")
			promptMsg := conn.next(t)
			if promptMsg.Method != "session/prompt" {
				t.Fatalf("request method = %q, want session/prompt", promptMsg.Method)
			}
			var promptParams struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"prompt"`
			}
			if err := json.Unmarshal(promptMsg.Params, &promptParams); err != nil {
				t.Fatalf("decode prompt params: %v", err)
			}
			if promptParams.SessionID != "sess-1" || len(promptParams.Prompt) != 1 {
				t.Fatalf("session/prompt params = %#v", promptParams)
			}
			got := promptParams.Prompt[0].Text
			if got != "EARLIER TRANSCRIPT\n\nwhat did we decide?" {
				t.Errorf("prepended prompt = %q, want recovered context followed by the user prompt", got)
			}
			conn.reply(promptMsg.ID, map[string]any{"stopReason": "end_turn"})

			res := waitACPResult(t, resultCh)
			if res.err != nil {
				t.Fatalf("Send: %v", res.err)
			}
			if res.sessionID != "sess-1" {
				t.Errorf("sessionID = %q, want fresh session sess-1", res.sessionID)
			}
			if recoverCalls != 1 {
				t.Errorf("RecoverContext calls = %d, want 1", recoverCalls)
			}
		})
	}
}

func TestACPAgentCapabilitiesSpelling(t *testing.T) {
	for _, tc := range []struct {
		name string
		json string
		want Capabilities
	}{
		{
			name: "camelCase",
			json: `{"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true},"mcpCapabilities":{"http":true},"sessionCapabilities":{"close":{}}}}`,
			want: Capabilities{SupportsMCP: true, SupportsImages: true, SupportsSessionLoad: true, SupportsSessionClose: true},
		},
		{
			name: "snake_case",
			json: `{"agent_capabilities":{"load_session":true,"prompt_capabilities":{"image":true},"mcp_capabilities":{"http":true},"session_capabilities":{"close":{}}}}`,
			want: Capabilities{SupportsMCP: true, SupportsImages: true, SupportsSessionLoad: true, SupportsSessionClose: true},
		},
		{
			name: "camelCase wins when both present",
			json: `{"agentCapabilities":{"loadSession":false,"sessionCapabilities":{"close":false}},"agent_capabilities":{"load_session":true,"session_capabilities":{"close":{}}}}`,
			want: Capabilities{},
		},
		{
			name: "snake_case close false",
			json: `{"agent_capabilities":{"session_capabilities":{"close":false}}}`,
			want: Capabilities{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var parsed acpInitializeResult
			if err := json.Unmarshal([]byte(tc.json), &parsed); err != nil {
				t.Fatalf("unmarshal initialize result: %v", err)
			}
			if got := parsed.applyCapabilities(Capabilities{}); got != tc.want {
				t.Errorf("capabilities = %+v, want %+v", got, tc.want)
			}
		})
	}
}
