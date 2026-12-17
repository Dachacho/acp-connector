package provider

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestClaudeACPConfigOptionModelsAndTurn drives an ACP agent shaped like
// claude-agent-acp: models arrive as a session config option, switching goes
// through session/set_config_option, permission option ids are not "allow",
// and usage_update carries cost. Events and models carry the instance name.
func TestClaudeACPConfigOptionModelsAndTurn(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		Name:           "claude",
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	collector, done := startACPSend(prov, SendParams{
		ThreadID: "t1", CWD: "/tmp/claude", Model: "opus", Prompt: "hi",
		MCPURL: "http://127.0.0.1:7337/mcp?thread_id=t1",
	})

	conn.handleInitialize(t)
	msg := conn.next(t)
	if msg.Method != "session/new" {
		t.Fatalf("method = %q, want session/new", msg.Method)
	}
	conn.reply(msg.ID, map[string]any{
		"sessionId": "sess-1",
		"modes":     map[string]any{"currentModeId": "default", "availableModes": []any{}},
		"configOptions": []any{
			map[string]any{"id": "mode", "category": "mode", "type": "select", "currentValue": "default",
				"options": []any{map[string]any{"value": "default", "name": "Manual"}}},
			map[string]any{"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": "default",
				"options": []any{
					map[string]any{"value": "default", "name": "Default (recommended)"},
					map[string]any{"name": "More", "options": []any{map[string]any{"value": "opus", "name": "Opus"}}},
				}},
		},
	})

	set := conn.next(t)
	if set.Method != "session/set_config_option" {
		t.Fatalf("method = %q, want session/set_config_option", set.Method)
	}
	var setParams map[string]string
	if err := json.Unmarshal(set.Params, &setParams); err != nil {
		t.Fatal(err)
	}
	if setParams["sessionId"] != "sess-1" || setParams["configId"] != "model" || setParams["value"] != "opus" {
		t.Fatalf("set_config_option params = %v", setParams)
	}
	conn.reply(set.ID, map[string]any{"configOptions": []any{}})

	prompt := conn.next(t)
	if prompt.Method != "session/prompt" {
		t.Fatalf("method = %q, want session/prompt", prompt.Method)
	}
	conn.request("perm-1", "session/request_permission", map[string]any{
		"sessionId": "sess-1",
		"options": []any{
			map[string]any{"optionId": "allow-once", "name": "Yes", "kind": "allow_once"},
			map[string]any{"optionId": "reject", "name": "No", "kind": "reject_once"},
		},
	})
	perm := conn.next(t)
	var permResult struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(perm.Result, &permResult); err != nil {
		t.Fatal(err)
	}
	if permResult.Outcome.Outcome != "selected" || permResult.Outcome.OptionID != "allow-once" {
		t.Fatalf("permission reply = %+v", permResult)
	}
	conn.notify("session/update", acpUpdate("agent_message_chunk", map[string]any{"content": map[string]any{"type": "text", "text": "hello"}}))
	conn.notify("session/update", acpUpdate("usage_update", map[string]any{
		"used": 1200, "size": 200000, "cost": map[string]any{"amount": 0.25, "currency": "USD"},
	}))
	conn.reply(prompt.ID, map[string]any{"stopReason": "end_turn"})

	res := waitACPResult(t, done)
	if res.err != nil || res.text != "hello" {
		t.Fatalf("Send = %q, %v", res.text, res.err)
	}
	var final []*UsageInfo
	for _, ev := range collector.snapshot() {
		if ev.Type == EventUsage && ev.Usage.Final {
			final = append(final, ev.Usage)
		}
	}
	// No prompt-result usage: the turn's spend still closes one final record.
	if len(final) != 1 || final[0].Provider != "claude" || final[0].ContextSize != 200000 || final[0].CostUSD != 0.25 {
		t.Fatalf("final usage = %+v", final)
	}

}

func TestClaudeACPModelsFromConfigOption(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		Name:           "claude",
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	ch := startACPModels(prov, "/tmp/claude")
	conn.handleInitialize(t)
	msg := conn.next(t)
	conn.reply(msg.ID, map[string]any{
		"sessionId": "sess-1",
		"configOptions": []any{map[string]any{"id": "model", "category": "model", "type": "select", "currentValue": "default",
			"options": []any{
				map[string]any{"value": "default", "name": "Default"},
				map[string]any{"value": "sonnet", "name": "Sonnet"},
			}}},
	})
	res := waitACPModels(t, ch)
	if res.err != nil {
		t.Fatal(res.err)
	}
	var ids []string
	for _, m := range res.models {
		if m.Provider != "claude" {
			t.Errorf("model provider = %q, want claude", m.Provider)
		}
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []string{"default", "sonnet"}) {
		t.Fatalf("model ids = %v", ids)
	}
}

func TestPrependPath(t *testing.T) {
	sep := string(os.PathListSeparator)
	tests := []struct {
		name string
		env  []string
		dir  string
		want []string
	}{
		{"prepends", []string{"HOME=/h", "PATH=/usr/bin"}, "/n/bin", []string{"HOME=/h", "PATH=/n/bin" + sep + "/usr/bin"}},
		{"already present", []string{"PATH=/usr/bin" + sep + "/n/bin"}, "/n/bin", []string{"PATH=/usr/bin" + sep + "/n/bin"}},
		{"missing PATH", []string{"HOME=/h"}, "/n/bin", []string{"HOME=/h", "PATH=/n/bin"}},
		{"no dir", []string{"PATH=/usr/bin"}, "", []string{"PATH=/usr/bin"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := prependPath(tt.env, tt.dir); !slices.Equal(got, tt.want) {
				t.Fatalf("prependPath = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestACPFactoryOmitsAppDataDir(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "args")
	script := filepath.Join(dir, "agent")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$#:$*\" > "+out+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	factory := defaultACPCommandFactory(ACPConfig{
		Name: "claude", Binary: script, Args: []string{}, NoAppDataDir: true, WorkDir: dir,
		DetectBinary: func() string { return "" },
	})
	tr, err := factory()
	if err != nil {
		t.Fatal(err)
	}
	_ = tr.Wait()
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "0:\n" {
		t.Fatalf("agent args = %q, want none", got)
	}
}

func TestACPTurnCostIsPerTurnDelta(t *testing.T) {
	collector := &eventCollector{}
	turn := newACPTurn("t1", "opus", collector.add)
	turn.costSeen = 0.25 // spend already recorded by earlier turns
	applyTurnUpdate(t, turn, "usage_update", map[string]any{"used": 10, "size": 100, "cost": map[string]any{"amount": 0.4, "currency": "USD"}})
	applyTurnUpdate(t, turn, "usage_update", map[string]any{"used": 12, "size": 100, "cost": map[string]any{"amount": 0.4, "currency": "USD"}})
	var costs []float64
	for _, ev := range collector.snapshot() {
		costs = append(costs, ev.Usage.CostUSD)
	}
	if len(costs) != 2 || math.Abs(costs[0]-0.15) > 1e-9 || math.Abs(costs[1]-0.15) > 1e-9 {
		t.Fatalf("costs = %v, want the turn's running cost [0.15 0.15]", costs)
	}
}

// claudeSessionNew answers session/new the way claude-agent-acp 0.117.1 does
// (captured live): models and effort are config options, no `models` field.
func claudeSessionNew(t *testing.T, conn *fakeACPConn) {
	t.Helper()
	msg := conn.next(t)
	if msg.Method != "session/new" {
		t.Fatalf("method = %q, want session/new", msg.Method)
	}
	conn.reply(msg.ID, map[string]any{
		"sessionId": "sess-1",
		"configOptions": []any{
			map[string]any{"id": "model", "category": "model", "type": "select", "currentValue": "default",
				"options": []any{map[string]any{"value": "default", "name": "Default"}, map[string]any{"value": "haiku", "name": "Haiku"}}},
			map[string]any{"id": "effort", "category": "thought_level", "type": "select", "currentValue": "default",
				"options": []any{map[string]any{"value": "default", "name": "Default"}, map[string]any{"value": "low", "name": "Low"}, map[string]any{"value": "high", "name": "High"}}},
			map[string]any{"id": "mode", "category": "mode", "type": "select", "currentValue": "auto",
				"options": []any{map[string]any{"value": "auto", "name": "Auto"}, map[string]any{"value": "bypassPermissions", "name": "Bypass"}}},
		},
	})
}

func expectConfigSet(t *testing.T, conn *fakeACPConn, configID, value string) {
	t.Helper()
	msg := conn.next(t)
	var params map[string]string
	_ = json.Unmarshal(msg.Params, &params)
	if msg.Method != "session/set_config_option" || params["configId"] != configID || params["value"] != value {
		t.Fatalf("got %s %v, want set_config_option %s=%s", msg.Method, params, configID, value)
	}
	conn.reply(msg.ID, map[string]any{"configOptions": []any{}})
}

func finishPrompt(t *testing.T, conn *fakeACPConn, text string) {
	t.Helper()
	prompt := conn.next(t)
	if prompt.Method != "session/prompt" {
		t.Fatalf("method = %q, want session/prompt", prompt.Method)
	}
	conn.notify("session/update", acpUpdate("agent_message_chunk", map[string]any{"content": map[string]any{"type": "text", "text": text}}))
	conn.reply(prompt.ID, map[string]any{"stopReason": "end_turn"})
}

func TestClaudeACPModeEffortAndModels(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		Name:           "claude",
		SessionMode:    "bypassPermissions",
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	// Turn 1: new session gets full-access mode, then model and effort.
	_, done := startACPSend(prov, SendParams{ThreadID: "t1", CWD: "/w", Model: "haiku#effort=high", Prompt: "a"})
	conn.handleInitialize(t)
	claudeSessionNew(t, conn)
	expectConfigSet(t, conn, "mode", "bypassPermissions")
	expectConfigSet(t, conn, "model", "haiku")
	expectConfigSet(t, conn, "effort", "high")
	finishPrompt(t, conn, "one")
	if res := waitACPResult(t, done); res.err != nil || res.sessionID != "sess-1" {
		t.Fatalf("turn 1 = %+v", res)
	}

	// Turn 2: same model, no effort pick -> only the sticky effort resets.
	_, done = startACPSend(prov, SendParams{ThreadID: "t1", SessionID: "sess-1", CWD: "/w", Model: "haiku", Prompt: "b"})
	expectConfigSet(t, conn, "effort", "default")
	finishPrompt(t, conn, "two")
	if res := waitACPResult(t, done); res.err != nil {
		t.Fatal(res.err)
	}

	// Turn 3: unchanged selection sends no config calls at all.
	_, done = startACPSend(prov, SendParams{ThreadID: "t1", SessionID: "sess-1", CWD: "/w", Model: "haiku", Prompt: "c"})
	finishPrompt(t, conn, "three")
	if res := waitACPResult(t, done); res.err != nil {
		t.Fatal(res.err)
	}
}

func TestClaudeACPModelsCarryEfforts(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{Name: "claude", CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil }, IdleTimeout: time.Hour})
	defer prov.Close()
	ch := startACPModels(prov, "/w")
	conn.handleInitialize(t)
	claudeSessionNew(t, conn)
	res := waitACPModels(t, ch)
	if res.err != nil || len(res.models) != 2 {
		t.Fatalf("models = %+v, %v", res.models, res.err)
	}
	for _, m := range res.models {
		if !slices.Equal(m.ReasoningEfforts, []string{"low", "high"}) {
			t.Errorf("%s efforts = %v, want [low high]", m.ID, m.ReasoningEfforts)
		}
	}
}

func TestClaudeACPAuthRequiredHint(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		Name: "claude", AuthHint: "Sign in with X.",
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil }, IdleTimeout: time.Hour,
	})
	defer prov.Close()
	_, done := startACPSend(prov, SendParams{ThreadID: "t1", CWD: "/w", Prompt: "hi"})
	conn.handleInitialize(t)
	claudeSessionNew(t, conn)
	prompt := conn.next(t)
	conn.replyError(prompt.ID, -32000, "Authentication required")
	res := waitACPResult(t, done)
	if res.err == nil || res.err.Error() != "claude: Authentication required. Sign in with X." {
		t.Fatalf("err = %v", res.err)
	}
}

// Claude tool calls (captured live): a placeholder tool_call, then updates
// with rawInput, then completion. MCP names lose their server prefix.
func TestACPTurnClaudeToolLabels(t *testing.T) {
	collector := &eventCollector{}
	turn := newACPTurn("t1", "haiku", collector.add)
	applyTurnUpdate(t, turn, "tool_call", map[string]any{"toolCallId": "b1", "name": "Bash", "title": "Terminal", "status": "pending", "rawInput": map[string]any{}})
	applyTurnUpdate(t, turn, "tool_call_update", map[string]any{"toolCallId": "b1", "title": "Terminal"})
	applyTurnUpdate(t, turn, "tool_call_update", map[string]any{"toolCallId": "b1", "rawInput": map[string]any{"command": "cat hello.txt", "description": "Show file"}})
	applyTurnUpdate(t, turn, "tool_call_update", map[string]any{"toolCallId": "b1", "status": "completed"})
	applyTurnUpdate(t, turn, "tool_call", map[string]any{"toolCallId": "m1", "name": "mcp__ramen__delegate_task", "title": "ramen: delegate_task", "status": "pending", "rawInput": map[string]any{"title": "x"}})

	var starts []string
	for _, ev := range collector.snapshot() {
		if ev.Type == EventToolStart {
			starts = append(starts, ev.ToolName+"|"+ev.Summary)
		}
	}
	want := []string{"Bash|Terminal", "Bash|cat hello.txt", "delegate_task|ramen: delegate_task"}
	if !slices.Equal(starts, want) {
		t.Fatalf("tool_start events = %q, want %q", starts, want)
	}
	if !slices.Equal(turn.summaries, []string{"Bash: cat hello.txt"}) {
		t.Fatalf("summaries = %q", turn.summaries)
	}
}

// Payloads captured live from claude-agent-acp 0.117.1 (account fields cut).
func TestClaudeACPQuotaFromStatusNotifications(t *testing.T) {
	prov := NewACP(ACPConfig{Name: "claude", UsageProbe: func(context.Context) ([]QuotaWindow, error) { return nil, nil }})
	defer prov.Close()
	prov.handleMessage(rpcMessage{Method: "_auth/status_update", Params: json.RawMessage(`{"authStatus":{"kind":"account","label":"Claude Pro","account":{"plan":"pro"}}}`)})
	// The pre-turn update has no percentages and must not clear anything.
	prov.handleMessage(rpcMessage{Method: "quota/status_update", Params: json.RawMessage(`{"pools":[{"poolId":"plan","state":"available","meters":[{"meterId":"five_hour","label":"5-hour limit","resetsAt":"2026-12-15T14:10:00.000Z","status":"ok"}]}]}`)})
	prov.handleMessage(rpcMessage{Method: "quota/status_update", Params: json.RawMessage(`{"pools":[{"poolId":"plan","state":"available","meters":[
		{"meterId":"five_hour","label":"5-hour limit","usedPercent":18.9,"resetsAt":"2026-12-15T14:10:00.000Z","status":"ok"},
		{"meterId":"seven_day","label":"Weekly limit","usedPercent":2.5,"resetsAt":"2026-12-18T21:00:00.000Z"}]},
		{"poolId":"extra_usage","state":"unavailable","meters":[]}]}`)})
	q, err := prov.Quota(t.Context())
	if err != nil || q == nil {
		t.Fatalf("Quota = %v, %v", q, err)
	}
	if q.Provider != "claude" || q.Plan != "Claude Pro" || q.Source != "live" || len(q.Windows) != 2 {
		t.Fatalf("quota = %+v", q)
	}
	w := q.Windows[0]
	if w.Label != "5-hour limit" || w.UsedPercent != 18.9 || w.Limited || w.ResetsAt != time.Date(2026, 12, 15, 14, 10, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("window = %+v", w)
	}
}

// claudeInitialize answers initialize with claude-agent-acp's live session
// capabilities: loadSession and sessionCapabilities.close.
func claudeInitialize(t *testing.T, conn *fakeACPConn) {
	t.Helper()
	msg := conn.next(t)
	if msg.Method != "initialize" {
		t.Fatalf("method = %q, want initialize", msg.Method)
	}
	conn.reply(msg.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{
		"loadSession": true, "mcpCapabilities": map[string]any{"http": true},
		"sessionCapabilities": map[string]any{"close": map[string]any{}, "list": map[string]any{}},
	}})
}

func expectMethod(t *testing.T, conn *fakeACPConn, method string) rpcMessage {
	t.Helper()
	msg := conn.next(t)
	if msg.Method != method {
		t.Fatalf("method = %q, want %s", msg.Method, method)
	}
	return msg
}

func TestClaudeACPClosesProbeSession(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{Name: "claude", CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil }, IdleTimeout: time.Hour})
	defer prov.Close()
	ch := startACPModels(prov, "/w")
	claudeInitialize(t, conn)
	claudeSessionNew(t, conn)
	closeMsg := expectMethod(t, conn, "session/close")
	var params map[string]string
	_ = json.Unmarshal(closeMsg.Params, &params)
	if params["sessionId"] != "sess-1" {
		t.Fatalf("close params = %v", params)
	}
	conn.reply(closeMsg.ID, map[string]any{})
	if res := waitACPModels(t, ch); res.err != nil || len(res.models) != 2 {
		t.Fatalf("models = %+v, %v", res.models, res.err)
	}
}

// An idle session is closed to free the agent's process, and the next turn
// reloads it with session/load (keeping native context) and reapplies the
// permission mode and model.
func TestClaudeACPIdleSessionClosesAndReloads(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		Name: "claude", SessionMode: "bypassPermissions", SessionIdleTimeout: time.Millisecond,
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil }, IdleTimeout: time.Hour,
	})
	defer prov.Close()

	_, done := startACPSend(prov, SendParams{ThreadID: "t1", CWD: "/w", Model: "haiku", Prompt: "a"})
	claudeInitialize(t, conn)
	claudeSessionNew(t, conn)
	expectConfigSet(t, conn, "mode", "bypassPermissions")
	expectConfigSet(t, conn, "model", "haiku")
	finishPrompt(t, conn, "one")
	if res := waitACPResult(t, done); res.err != nil {
		t.Fatal(res.err)
	}

	closeMsg := expectMethod(t, conn, "session/close")
	// Hold the close open while the next turn starts: the turn must wait for
	// it and then reload, never prompt a session that is being closed.
	_, done = startACPSend(prov, SendParams{ThreadID: "t1", SessionID: "sess-1", CWD: "/w", Model: "haiku", Prompt: "b"})
	conn.reply(closeMsg.ID, map[string]any{})
	load := expectMethod(t, conn, "session/load")
	var params map[string]any
	_ = json.Unmarshal(load.Params, &params)
	if params["sessionId"] != "sess-1" || params["cwd"] != "/w" {
		t.Fatalf("load params = %v", params)
	}
	conn.reply(load.ID, map[string]any{"sessionId": "sess-1"})
	expectConfigSet(t, conn, "mode", "bypassPermissions")
	expectConfigSet(t, conn, "model", "haiku")
	finishPrompt(t, conn, "two")
	if res := waitACPResult(t, done); res.err != nil || res.sessionID != "sess-1" || res.text != "two" {
		t.Fatalf("turn 2 = %+v", res)
	}
	expectMethod(t, conn, "session/close")
}

// A session that is busy is never closed, and agents without close support
// never get session/close.
func TestACPIdleCloseSkipsBusyAndUnsupported(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{Name: "acp", SessionIdleTimeout: time.Millisecond, CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil }, IdleTimeout: time.Hour})
	defer prov.Close()
	_, done := startACPSend(prov, SendParams{ThreadID: "t1", CWD: "/w", Prompt: "a"})
	conn.handleInitialize(t) // no sessionCapabilities.close
	conn.handleSessionNew(t, "/w", "")
	finishPrompt(t, conn, "one")
	if res := waitACPResult(t, done); res.err != nil {
		t.Fatal(res.err)
	}
	prov.mu.Lock()
	timers := len(prov.sessionTimers)
	prov.mu.Unlock()
	if timers != 0 {
		t.Fatalf("idle close armed for an agent without session/close")
	}
}

// claudeLoadReply answers session/load like claude-agent-acp 0.117.1 (captured
// live): the response repeats configOptions with the session's saved model
// and effort.
func claudeLoadReply(t *testing.T, conn *fakeACPConn, model, effort string) {
	t.Helper()
	load := expectMethod(t, conn, "session/load")
	var params map[string]any
	_ = json.Unmarshal(load.Params, &params)
	if params["sessionId"] != "sess-saved" {
		t.Fatalf("load params = %v", params)
	}
	conn.reply(load.ID, map[string]any{
		"sessionId": "sess-saved",
		"modes":     map[string]any{"currentModeId": "auto"},
		"configOptions": []any{
			map[string]any{"id": "model", "category": "model", "type": "select", "currentValue": model,
				"options": []any{map[string]any{"value": "default", "name": "Default"}, map[string]any{"value": "haiku", "name": "Haiku"}}},
			map[string]any{"id": "effort", "category": "thought_level", "type": "select", "currentValue": effort,
				"options": []any{map[string]any{"value": "default", "name": "Default"}, map[string]any{"value": "high", "name": "High"}}},
		},
	})
}

// A fresh provider (daemon restart or adapter reap) resuming a saved Claude
// session must learn the config-option model switch from session/load
// itself: claude-agent-acp answers session/set_model with -32601.
func TestClaudeACPLoadedSessionUsesConfigOptions(t *testing.T) {
	tests := []struct {
		name        string
		loadModel   string
		loadEffort  string
		wantModel   string
		wantConfigs [][2]string
	}{
		{"switches model", "default", "default", "haiku", [][2]string{{"model", "haiku"}}},
		{"resets saved effort", "haiku", "high", "haiku", [][2]string{{"effort", "default"}}},
		{"keeps unchanged selection", "haiku", "high", "haiku#effort=high", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := newFakeACPConn(t)
			prov := NewACP(ACPConfig{Name: "claude", CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil }, IdleTimeout: time.Hour})
			defer prov.Close()

			_, done := startACPSend(prov, SendParams{ThreadID: "t1", SessionID: "sess-saved", CWD: "/w", Model: tt.wantModel, Prompt: "hi"})
			claudeInitialize(t, conn)
			claudeLoadReply(t, conn, tt.loadModel, tt.loadEffort)
			for _, cfg := range tt.wantConfigs {
				expectConfigSet(t, conn, cfg[0], cfg[1]) // fails on session/set_model
			}
			finishPrompt(t, conn, "ok")
			if res := waitACPResult(t, done); res.err != nil || res.sessionID != "sess-saved" {
				t.Fatalf("Send = %+v", res)
			}
		})
	}
}

// When session/load fails and the turn falls back to a new session, the
// saved id's busy claim must be released (not the new id's twice), leaving
// exactly one idle close armed, for the new session.
func TestClaudeACPLoadFallbackReleasesOriginalSession(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		Name: "claude", SessionIdleTimeout: time.Hour,
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil }, IdleTimeout: time.Hour,
	})
	defer prov.Close()

	_, done := startACPSend(prov, SendParams{
		ThreadID: "t1", SessionID: "sess-gone", CWD: "/w", Prompt: "hi",
		RecoverContext: func() (string, error) { return "earlier history", nil },
	})
	claudeInitialize(t, conn)
	load := expectMethod(t, conn, "session/load")
	conn.replyError(load.ID, -32002, "Resource not found")
	claudeSessionNew(t, conn)
	finishPrompt(t, conn, "ok")
	res := waitACPResult(t, done)
	if res.err != nil || res.sessionID != "sess-1" {
		t.Fatalf("Send = %+v", res)
	}

	prov.mu.Lock()
	busy := len(prov.sessionBusy)
	var timers []string
	for id := range prov.sessionTimers {
		timers = append(timers, id)
	}
	prov.mu.Unlock()
	if busy != 0 {
		t.Fatalf("sessionBusy = %d entries after Send, want none", busy)
	}
	if !slices.Equal(timers, []string{"sess-1"}) {
		t.Fatalf("idle timers armed for %v, want [sess-1]", timers)
	}
}

// Claude puts tool results in rawOutput (captured live), on completion and on
// failure; the tool end and the persisted summary must carry them.
func TestACPTurnClaudeToolRawOutput(t *testing.T) {
	collector := &eventCollector{}
	turn := newACPTurn("t1", "haiku", collector.add)
	applyTurnUpdate(t, turn, "tool_call", map[string]any{"toolCallId": "w1", "name": "Write", "title": "Write a.txt", "status": "pending", "rawInput": map[string]any{"file_path": "/w/a.txt"}})
	applyTurnUpdate(t, turn, "tool_call_update", map[string]any{"toolCallId": "w1", "status": "completed", "rawOutput": "File created successfully at: /w/a.txt"})
	applyTurnUpdate(t, turn, "tool_call", map[string]any{"toolCallId": "b1", "name": "Bash", "title": "false", "status": "pending", "rawInput": map[string]any{"command": "false"}})
	applyTurnUpdate(t, turn, "tool_call_update", map[string]any{"toolCallId": "b1", "status": "failed", "rawOutput": "Exit code 1"})

	var ends []string
	for _, ev := range collector.snapshot() {
		if ev.Type == EventToolEnd {
			ends = append(ends, ev.Status+"|"+ev.Summary)
		}
	}
	want := []string{"completed|File created successfully at: /w/a.txt", "failed|Exit code 1"}
	if !slices.Equal(ends, want) {
		t.Fatalf("tool_end = %q, want %q", ends, want)
	}
}

// PersistentSessions survives the initialize handshake and a process exit,
// and Antigravity's default stays ephemeral.
func TestACPPersistentSessionsCapability(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{Name: "claude", PersistentSessions: true, CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil }, IdleTimeout: time.Hour})
	defer prov.Close()
	if !prov.Capabilities().PersistentSessions {
		t.Fatal("before spawn: PersistentSessions = false")
	}
	ch := startACPModels(prov, "/w")
	claudeInitialize(t, conn)
	claudeSessionNew(t, conn)
	conn.reply(expectMethod(t, conn, "session/close").ID, map[string]any{})
	if res := waitACPModels(t, ch); res.err != nil {
		t.Fatal(res.err)
	}
	caps := prov.Capabilities()
	if !caps.PersistentSessions || !caps.SupportsSessionLoad || !caps.SupportsSessionClose {
		t.Fatalf("after initialize: caps = %+v", caps)
	}
	if NewACP(ACPConfig{}).Capabilities().PersistentSessions {
		t.Fatal("antigravity default must stay ephemeral")
	}
}

func TestACPMissingBinaryShowsInstallHint(t *testing.T) {
	hint := "gemini isn't installed here. install it, then try again."
	for _, tc := range []struct {
		name, hint, want string
	}{
		{"with hint", hint, hint},
		{"without hint", "", "acp: no agent binary found (set ACPConfig.Binary)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := defaultACPCommandFactory(ACPConfig{
				Name: "acp", InstallHint: tc.hint, DetectBinary: func() string { return "" },
			})
			if _, err := factory(); err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
