package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func codexFixture(lines string) *codexRPC {
	return &codexRPC{lines: bufio.NewScanner(strings.NewReader(lines)), enc: json.NewEncoder(io.Discard)}
}

func TestCodexRequiresChatGPT(t *testing.T) {
	r := codexFixture(`{"id":1,"result":{}}
{"id":2,"result":{"account":{"type":"apiKey"}}}`)
	if err := r.initialize(); err == nil || !strings.Contains(err.Error(), "codex login") {
		t.Fatalf("sign-in error = %v", err)
	}
}

func TestCodexStream(t *testing.T) {
	r := codexFixture(`{"method":"turn/completed","params":{"threadId":"other","turn":{"id":"t","status":"failed"}}}
{"method":"item/started","params":{"threadId":"s","item":{"type":"commandExecution","id":"cmd","command":"pwd"}}}
{"method":"item/completed","params":{"threadId":"s","item":{"type":"commandExecution","id":"cmd","command":"pwd","status":"completed"}}}
{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"answer","delta":"OK"}}
{"method":"item/completed","params":{"threadId":"s","item":{"type":"agentMessage","id":"answer","text":"OK"}}}
{"method":"thread/tokenUsage/updated","params":{"threadId":"s","tokenUsage":{"last":{"totalTokens":10},"total":{"totalTokens":120}}}}
{"method":"thread/tokenUsage/updated","params":{"threadId":"s","tokenUsage":{"last":{"totalTokens":15},"total":{"totalTokens":135}}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	var events []StreamEvent
	text, tools, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) { events = append(events, e) })
	if err != nil || text != "OK" || len(tools) != 1 || tools[0] != "pwd" {
		t.Fatalf("text %q tools %v error %v", text, tools, err)
	}
	if len(events) != 4 || events[0].Type != EventToolStart || events[1].Type != EventToolEnd || events[2].Text != "OK" || events[3].Usage == nil || events[3].Usage.TotalTokens != 25 {
		t.Fatalf("events %+v", events)
	}
}

func TestCodexFailure(t *testing.T) {
	r := codexFixture(`{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"failed","error":{"message":"limit exceeded"}}}}`)
	if _, _, err := (&Codex{}).stream(r, "s", "t", nil); err == nil || !strings.Contains(err.Error(), "limit exceeded") {
		t.Fatalf("failure = %v", err)
	}
}

func TestCodexEffort(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	t.Setenv("REQUESTS", filepath.Join(dir, "requests"))
	const script = `#!/bin/sh
read_request() {
 IFS= read -r request || exit 1
 printf '%s\n' "$request" >> "$REQUESTS"
}
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
case "$request" in
 *model/list*)
 echo '{"id":3,"result":{"data":[{"model":"test","defaultReasoningEffort":"low","supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"ultra"}]}]}}'
 exit;;
esac
echo '{"id":3,"result":{"thread":{"id":"s"}}}'
read_request
echo '{"id":4,"result":{"turn":{"id":"t"}}}'
echo '{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}'
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := NewCodex(binary)
	models, err := c.Models(t.Context(), dir)
	if err != nil || len(models) != 1 || models[0].DefaultEffort != "low" || strings.Join(models[0].ReasoningEfforts, ",") != "low,ultra" {
		t.Fatalf("models %+v, err %v", models, err)
	}
	for _, tc := range []struct{ session, selection, effort string }{
		{"", "test#effort=ultra", "ultra"}, {"s", "test#effort=low", "low"}, {"s", "test", ""},
	} {
		if err := os.WriteFile(os.Getenv("REQUESTS"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		_, _, _, err := c.Send(t.Context(), SendParams{SessionID: tc.session, CWD: dir, Model: tc.selection, Prompt: "hello"}, func(StreamEvent) {})
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(os.Getenv("REQUESTS"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(lines) != 5 || !strings.Contains(lines[3], `"model":"test"`) || !strings.Contains(lines[3], `"sandbox":"danger-full-access"`) {
			t.Fatalf("requests %s", data)
		}
		var turn struct{ Params struct{ Effort string } }
		if err := json.Unmarshal([]byte(lines[4]), &turn); err != nil || turn.Params.Effort != tc.effort {
			t.Fatalf("turn %s, want effort %q", lines[4], tc.effort)
		}
	}
}

// A fatal turn ends with thread/status/changed and never sends turn/completed.
// Treating that as a hang is the difference between a stuck spinner and an
// actionable error.
func TestCodexStreamSystemError(t *testing.T) {
	r := codexFixture(`{"method":"error","params":{"threadId":"s","error":{"message":"Reconnecting... 5/5"},"willRetry":true}}
{"method":"thread/status/changed","params":{"threadId":"s","status":{"type":"systemError"}}}`)
	_, _, err := (&Codex{}).stream(r, "s", "t", nil)
	if err == nil || !strings.Contains(err.Error(), "Reconnecting... 5/5") {
		t.Fatalf("error = %v", err)
	}
}

func TestCodexStreamStopsOnUnretryableError(t *testing.T) {
	r := codexFixture(`{"method":"error","params":{"threadId":"s","error":{"message":"quota exhausted"},"willRetry":false}}`)
	_, _, err := (&Codex{}).stream(r, "s", "t", nil)
	if err == nil || !strings.Contains(err.Error(), "quota exhausted") {
		t.Fatalf("error = %v", err)
	}
}

// An idle thread without a terminal frame still ends the turn: the text already
// streamed is the answer.
func TestCodexStreamIdleCompletes(t *testing.T) {
	r := codexFixture(`{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"a","delta":"hi"}}
{"method":"thread/status/changed","params":{"threadId":"s","status":{"type":"idle"}}}`)
	text, _, err := (&Codex{}).stream(r, "s", "t", func(StreamEvent) {})
	if err != nil || text != "hi" {
		t.Fatalf("text %q error %v", text, err)
	}
}

func TestCodexReasoningBecomesThought(t *testing.T) {
	r := codexFixture(`{"method":"item/reasoning/summaryTextDelta","params":{"threadId":"s","turnId":"t","itemId":"r","summaryIndex":0,"delta":"checking files"}}
{"method":"item/completed","params":{"threadId":"s","turnId":"t","item":{"type":"reasoning","id":"r","summary":["checking files"]}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	var thoughts []string
	if _, _, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) {
		if e.Type == EventThought {
			thoughts = append(thoughts, e.Text)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(thoughts) != 1 || thoughts[0] != "checking files" {
		t.Fatalf("thoughts %v", thoughts)
	}
}

// Collab calls address agents by thread id; the card must key on the agent, not
// on the individual call, or every follow-up spawns a duplicate card.
func TestCodexCollabBecomesNativeSubagent(t *testing.T) {
	r := codexFixture(`{"method":"item/started","params":{"threadId":"s","turnId":"t","item":{"type":"collabAgentToolCall","id":"call1","status":"inProgress","prompt":"port the parser","receiverThreadIds":["agent-1"],"agentsStates":{"agent-1":{"status":"running"}}}}}
{"method":"item/completed","params":{"threadId":"s","turnId":"t","item":{"type":"collabAgentToolCall","id":"call2","status":"completed","prompt":"port the parser","receiverThreadIds":["agent-1"],"agentsStates":{"agent-1":{"status":"completed"}}}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	var subs []StreamEvent
	if _, _, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) {
		if e.Type == EventSubagent {
			subs = append(subs, e)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(subs) != 2 {
		t.Fatalf("subagents %+v", subs)
	}
	for _, sub := range subs {
		if sub.ToolID != "agent-1" || !sub.Native {
			t.Fatalf("subagent %+v", sub)
		}
	}
	if subs[0].Status != "running" || subs[1].Status != "done" {
		t.Fatalf("statuses %q %q", subs[0].Status, subs[1].Status)
	}
}

func TestCodexCapabilities(t *testing.T) {
	var c Provider = NewCodex("codex")
	got := CapabilitiesOf(c)
	want := Capabilities{SupportsMCP: false, PersistentSessions: true, SupportsImages: true, SupportsSessionLoad: false}
	if got != want {
		t.Fatalf("Capabilities() = %+v, want %+v", got, want)
	}
	if got := c.(CapableProvider).Capabilities(); got != want {
		t.Fatalf("direct Capabilities() = %+v, want %+v", got, want)
	}
}

// Tool items on a spawned child thread stream as native subagent tool updates.
// Child text, errors and completion must never leak into or end the parent turn.
func TestCodexChildThreadToolsStreamAsSubagent(t *testing.T) {
	r := codexFixture(`{"method":"item/started","params":{"threadId":"s","turnId":"t","item":{"type":"collabAgentToolCall","id":"call1","status":"inProgress","prompt":"inspect repo","agentPath":"explore","receiverThreadIds":["child-1"]}}}
{"method":"item/started","params":{"threadId":"child-1","turnId":"child-t","item":{"type":"commandExecution","id":"cmd1","command":"ls -la"}}}
{"method":"item/completed","params":{"threadId":"child-1","turnId":"child-t","item":{"type":"commandExecution","id":"cmd1","command":"ls -la","status":"completed"}}}
{"method":"item/started","params":{"threadId":"child-1","turnId":"child-t","item":{"type":"fileChange","id":"fc1"}}}
{"method":"item/completed","params":{"threadId":"child-1","turnId":"child-t","item":{"type":"webSearch","id":"ws1","status":"failed"}}}
{"method":"item/agentMessage/delta","params":{"threadId":"child-1","turnId":"child-t","itemId":"child-msg","delta":"CHILD TEXT"}}
{"method":"item/completed","params":{"threadId":"child-1","turnId":"child-t","item":{"type":"agentMessage","id":"child-msg","text":"CHILD TEXT"}}}
{"method":"turn/completed","params":{"threadId":"child-1","turn":{"id":"child-t","status":"failed","error":{"message":"child boom"}}}}
{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"parent-msg","delta":"parent answer"}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	var events []StreamEvent
	text, tools, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if text != "parent answer" {
		t.Fatalf("text = %q, want parent answer", text)
	}
	if len(tools) != 0 {
		t.Fatalf("tools = %v, child tools leaked into parent", tools)
	}
	var childTools []StreamEvent
	for _, e := range events {
		switch e.Type {
		case EventToolStart, EventToolEnd:
			t.Fatalf("child tool leaked into parent tool event: %+v", e)
		case EventTextDelta:
			if strings.Contains(e.Text, "CHILD") {
				t.Fatalf("child text leaked into parent: %+v", e)
			}
		case EventSubagent:
			if e.SubagentTool != nil {
				childTools = append(childTools, e)
			}
		}
	}
	if len(childTools) != 4 {
		t.Fatalf("child tool updates = %d, want 4: %+v", len(childTools), childTools)
	}
	first := childTools[0]
	if !first.Native || first.ToolID != "child-1" || first.ToolName != "explore" || first.Status != "running" ||
		first.Summary != "commandExecution: ls -la" || first.SubagentTool == nil ||
		first.SubagentTool.ID != "cmd1" || first.SubagentTool.Name != "commandExecution" ||
		first.SubagentTool.Status != "running" || first.SubagentTool.Summary != "ls -la" {
		t.Fatalf("first child tool = %+v", first)
	}
	second := childTools[1]
	if second.SubagentTool == nil || second.SubagentTool.ID != "cmd1" || second.SubagentTool.Status != "completed" {
		t.Fatalf("second child tool = %+v", second)
	}
	last := childTools[3]
	if last.SubagentTool == nil || last.SubagentTool.ID != "ws1" || last.SubagentTool.Name != "webSearch" ||
		last.SubagentTool.Status != "failed" || last.SubagentTool.Summary != "Web search" {
		t.Fatalf("last child tool = %+v", last)
	}
}

// A later activity notification without an agent path must keep the specific
// title learned from the collaborative spawn, not downgrade it to "subagent".
func TestCodexChildThreadTitleNotOverwrittenByGeneric(t *testing.T) {
	r := codexFixture(`{"method":"item/started","params":{"threadId":"s","turnId":"t","item":{"type":"collabAgentToolCall","id":"call1","status":"inProgress","prompt":"review","agentPath":"reviewer","receiverThreadIds":["child-2"]}}}
{"method":"item/started","params":{"threadId":"s","turnId":"t","item":{"type":"subAgentActivity","id":"act1","agentThreadId":"child-2","kind":"running"}}}
{"method":"item/started","params":{"threadId":"child-2","turnId":"child-t","item":{"type":"mcpToolCall","id":"mcp1","tool":"lookup"}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	var updates []StreamEvent
	if _, _, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) {
		if e.SubagentTool != nil {
			updates = append(updates, e)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(updates) != 1 || updates[0].ToolName != "reviewer" || updates[0].Summary != "mcpToolCall: lookup" {
		t.Fatalf("updates = %+v", updates)
	}
}

func TestCodexQuotaWindows(t *testing.T) {
	quota := codexQuotaFromSnapshot("plus",
		&codexRateWindow{UsedPercent: 93, WindowDurationMins: 300, ResetsAt: 1797207697},
		&codexRateWindow{UsedPercent: 15, WindowDurationMins: 10080, ResetsAt: 1797794497})
	if quota == nil || quota.Plan != "plus" || len(quota.Windows) != 2 {
		t.Fatalf("quota %+v", quota)
	}
	if quota.Windows[0].Label != "5h" || quota.Windows[1].Label != "7d" {
		t.Fatalf("labels %q %q", quota.Windows[0].Label, quota.Windows[1].Label)
	}
	if quota.Windows[0].RemainingPercent != 7 || quota.Windows[0].Limited {
		t.Fatalf("window %+v", quota.Windows[0])
	}
	if quota.Windows[0].ResetsAt != 1797207697000 {
		t.Fatalf("resetsAt (ms) = %d", quota.Windows[0].ResetsAt)
	}
}

// userMessage content is an array of objects while reasoning content is an
// array of strings. A single union struct must not choke on the other shape:
// this exact payload killed a live turn before the fields became RawMessage.
func TestCodexUserMessageItemDoesNotBreakTurn(t *testing.T) {
	r := codexFixture(`{"method":"item/started","params":{"threadId":"s","turnId":"t","item":{"type":"userMessage","id":"u","content":[{"type":"text","text":"hi","text_elements":[]}]}}}
{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"a","delta":"READY"}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	text, _, err := (&Codex{}).stream(r, "s", "t", func(StreamEvent) {})
	if err != nil || text != "READY" {
		t.Fatalf("text %q error %v", text, err)
	}
}

// Codex reports thread idle before turn/completed; ending the turn on idle must
// still publish the token usage the drawer depends on.
func TestCodexIdleEmitsUsage(t *testing.T) {
	r := codexFixture(`{"method":"thread/tokenUsage/updated","params":{"threadId":"s","turnId":"t","tokenUsage":{"last":{"totalTokens":10},"total":{"totalTokens":120},"modelContextWindow":475000}}}
{"method":"thread/status/changed","params":{"threadId":"s","status":{"type":"idle"}}}`)
	var usage *UsageInfo
	if _, _, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) {
		if e.Type == EventUsage {
			usage = e.Usage
		}
	}); err != nil {
		t.Fatal(err)
	}
	// The first observed snapshot becomes the baseline, so this turn reports the
	// 10-token delta rather than the thread's 120-token running total.
	if usage == nil || usage.ContextSize != 475000 || usage.TotalTokens != 10 {
		t.Fatalf("usage %+v", usage)
	}
}

// A retryable transport error ("Reconnecting... 1/5") is progress chatter, not
// a failed turn: once content streams again, the idle signal must succeed
// instead of replaying the stale error.
func TestCodexRetryableErrorThenSuccessIdle(t *testing.T) {
	r := codexFixture(`{"method":"error","params":{"threadId":"s","turnId":"t","error":{"message":"Reconnecting... 1/5"},"willRetry":true}}
{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"a","delta":"recovered"}}
{"method":"thread/status/changed","params":{"threadId":"s","status":{"type":"idle"}}}`)
	text, _, err := (&Codex{}).stream(r, "s", "t", func(StreamEvent) {})
	if err != nil || text != "recovered" {
		t.Fatalf("text %q error %v", text, err)
	}
}

// A single collab call can drive several agents; each must get its own card,
// keyed by its thread id, with the per-agent status and message.
func TestCodexCollabMultipleAgentsAndMessage(t *testing.T) {
	r := codexFixture(`{"method":"item/completed","params":{"threadId":"s","turnId":"t","item":{"type":"collabAgentToolCall","id":"call1","status":"inProgress","prompt":"port the parser","receiverThreadIds":["agent-1","agent-2"],"agentsStates":{"agent-1":{"status":"completed","message":"parser ported"},"agent-2":{"status":"running","message":"writing tests"}}}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	subs := make(map[string]StreamEvent)
	if _, _, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) {
		if e.Type == EventSubagent {
			subs[e.ToolID] = e
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(subs) != 2 {
		t.Fatalf("subagents %+v", subs)
	}
	if got := subs["agent-1"]; got.Status != "done" || got.Summary != "parser ported" || !got.Native {
		t.Fatalf("agent-1 subagent %+v", got)
	}
	if got := subs["agent-2"]; got.Status != "running" || got.Summary != "writing tests" {
		t.Fatalf("agent-2 subagent %+v", got)
	}
}

// The subagent summary becomes the mirror thread's assistant message, so it
// must never leak the raw agent thread UUID when no prompt is available.
func TestCodexSubAgentActivitySummaryNotUUID(t *testing.T) {
	const agentThread = "0199c0de-8d3a-7b2c-9f10-0123456789ab"
	r := codexFixture(`{"method":"item/started","params":{"threadId":"s","turnId":"t","item":{"type":"subAgentActivity","id":"item-1","agentThreadId":"0199c0de-8d3a-7b2c-9f10-0123456789ab","kind":"completed"}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	var subs []StreamEvent
	if _, _, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) {
		if e.Type == EventSubagent {
			subs = append(subs, e)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(subs) != 1 {
		t.Fatalf("subagents %+v", subs)
	}
	if subs[0].ToolID != agentThread {
		t.Fatalf("tool id = %q, want agent thread id", subs[0].ToolID)
	}
	if subs[0].Summary != "" || strings.Contains(subs[0].Summary, agentThread) {
		t.Fatalf("summary %q must not carry the thread id", subs[0].Summary)
	}
}

// Cancellation races the normal EOF path: interrupt writes turn/interrupt while
// closeStdin may already have closed the pipe. The write lock must make that a
// clean success-or-ErrClosedPipe, never a data race or panic.
func TestCodexRPCInterruptCloseRace(t *testing.T) {
	pr, pw := io.Pipe()
	r := &codexRPC{in: pw, enc: json.NewEncoder(pw)}
	r.setTarget("thread", "turn")

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(io.Discard, pr)
	}()

	const writers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r.interrupt()
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		r.closeStdin()
	}()

	close(start)
	wg.Wait()
	_ = pr.Close()
	<-drained

	if err := r.send(codexParams{"method": "turn/interrupt"}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("send after close = %v, want io.ErrClosedPipe", err)
	}
}

// Astra's reproduction: an idle thread state arriving before a failed
// turn/completed used to be reported as a successful turn.
func TestCodexIdleBeforeFailedTurn(t *testing.T) {
	r := codexFixture(`{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"a","delta":"partial"}}
{"method":"thread/status/changed","params":{"threadId":"s","status":{"type":"idle"}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"failed","error":{"message":"model overloaded"}}}}`)
	if _, _, err := (&Codex{}).stream(r, "s", "t", func(StreamEvent) {}); err == nil || !strings.Contains(err.Error(), "model overloaded") {
		t.Fatalf("error = %v, want the failed completion", err)
	}
}

func TestCodexIdleBeforeInterruptedTurn(t *testing.T) {
	r := codexFixture(`{"method":"thread/status/changed","params":{"threadId":"s","status":{"type":"idle"}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"interrupted"}}}`)
	if _, _, err := (&Codex{}).stream(r, "s", "t", func(StreamEvent) {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

// When no terminal frame ever follows idle the watchdog closes stdin; the read
// loop must treat that as a finished turn, not a crash.
func TestCodexIdleThenEOFStillFinishes(t *testing.T) {
	r := codexFixture(`{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"a","delta":"done"}}
{"method":"thread/status/changed","params":{"threadId":"s","status":{"type":"idle"}}}`)
	text, _, err := (&Codex{}).stream(r, "s", "t", func(StreamEvent) {})
	if err != nil || text != "done" {
		t.Fatalf("text %q error %v", text, err)
	}
}

// A transient resume failure must not silently start a fresh thread: that would
// drop the whole conversation without telling anyone.
func TestCodexResumeTransientErrorSurfaces(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	requests := filepath.Join(dir, "requests")
	t.Setenv("REQUESTS", requests)
	script := `#!/bin/sh
read_request() { IFS= read -r request || exit 1; printf '%s\n' "$request" >> "$REQUESTS"; }
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
echo '{"id":3,"error":{"code":-32603,"message":"internal error: server busy"}}'
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := NewCodex(binary).Send(t.Context(), SendParams{SessionID: "s", CWD: dir, Prompt: "hi"}, func(StreamEvent) {})
	if err == nil || !strings.Contains(err.Error(), "server busy") {
		t.Fatalf("error = %v, want the resume error", err)
	}
	data, _ := os.ReadFile(requests)
	if strings.Contains(string(data), "thread/start") {
		t.Fatalf("resume failure silently started a new thread:\n%s", data)
	}
}

// Only "no rollout found" (the thread is gone) may fall back to a new thread.
func TestCodexResumeMissingThreadFallsBack(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	requests := filepath.Join(dir, "requests")
	t.Setenv("REQUESTS", requests)
	script := `#!/bin/sh
read_request() { IFS= read -r request || exit 1; printf '%s\n' "$request" >> "$REQUESTS"; }
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
echo '{"id":3,"error":{"code":-32600,"message":"no rollout found for thread id s"}}'
read_request
echo '{"id":4,"result":{"thread":{"id":"fresh"}}}'
read_request
echo '{"id":5,"result":{"turn":{"id":"t"}}}'
echo '{"method":"turn/completed","params":{"threadId":"fresh","turn":{"id":"t","status":"completed","items":[{"type":"agentMessage","id":"m","text":"ok"}]}}}'
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	session, text, _, err := NewCodex(binary).Send(t.Context(), SendParams{SessionID: "s", CWD: dir, Prompt: "hi"}, func(StreamEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	if session != "fresh" || text != "ok" {
		t.Fatalf("session %q text %q", session, text)
	}
	data, _ := os.ReadFile(requests)
	if !strings.Contains(string(data), "thread/start") {
		t.Fatalf("missing thread did not fall back:\n%s", data)
	}
}

// Send wraps emit in a closure, so a nil guard inside stream never protected
// Send's callers.
// ThreadTokenUsage carries cache-write tokens too; dropping them undercounts
// the turn in the usage drawer.
func TestCodexUsageIncludesCacheWrites(t *testing.T) {
	r := codexFixture(`{"method":"thread/tokenUsage/updated","params":{"threadId":"s","turnId":"t","tokenUsage":{"last":{"cacheWriteInputTokens":20,"totalTokens":10},"total":{"cacheWriteInputTokens":100,"totalTokens":120}}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	var usage *UsageInfo
	if _, _, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) {
		if e.Type == EventUsage {
			usage = e.Usage
		}
	}); err != nil {
		t.Fatal(err)
	}
	if usage == nil || usage.CachedWriteTokens != 20 {
		t.Fatalf("usage = %+v, want 20 cache-write tokens", usage)
	}
}

// The same reasoning arrives as streaming deltas and again on item/completed.
// The completed item must only add content that never streamed.
func TestCodexReasoningDeltasNotDuplicatedByCompleted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lines    string
		wantText string
	}{
		{
			name: "raw text delta is not repeated from content",
			lines: `{"method":"item/reasoning/textDelta","params":{"threadId":"s","turnId":"t","itemId":"r","delta":"step one"}}
{"method":"item/completed","params":{"threadId":"s","turnId":"t","item":{"type":"reasoning","id":"r","content":["step one"]}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`,
			wantText: "step one",
		},
		{
			name: "summary delta is not repeated from summary",
			lines: `{"method":"item/reasoning/summaryTextDelta","params":{"threadId":"s","turnId":"t","itemId":"r","delta":"checking files"}}
{"method":"item/completed","params":{"threadId":"s","turnId":"t","item":{"type":"reasoning","id":"r","summary":["checking files"]}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`,
			wantText: "checking files",
		},
		{
			name: "completed item is authoritative when no delta streamed",
			lines: `{"method":"item/completed","params":{"threadId":"s","turnId":"t","item":{"type":"reasoning","id":"r","summary":["done thinking"]}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`,
			wantText: "done thinking",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := codexFixture(tc.lines)
			var thought string
			if _, _, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) {
				if e.Type == EventThought {
					thought += e.Text
				}
			}); err != nil {
				t.Fatal(err)
			}
			if thought != tc.wantText {
				t.Fatalf("thought = %q, want %q", thought, tc.wantText)
			}
		})
	}
}

// Token usage belongs to the turn, not to its success: a failed, interrupted or
// abruptly closed turn must still publish the one snapshot it received.
func TestCodexTerminalFailuresEmitUsageOnce(t *testing.T) {
	const usage = `{"method":"thread/tokenUsage/updated","params":{"threadId":"s","turnId":"t","tokenUsage":{"last":{"totalTokens":10},"total":{"totalTokens":120},"modelContextWindow":475000}}}
`
	for _, tc := range []struct {
		name       string
		lines      string
		wantCancel bool
		wantErr    string
	}{
		{
			name:    "failed completion",
			lines:   usage + `{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"failed","error":{"message":"model overloaded"}}}}`,
			wantErr: "model overloaded",
		},
		{
			name:       "interrupted completion",
			lines:      usage + `{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"interrupted"}}}`,
			wantCancel: true,
		},
		{
			name:    "stream closes without a terminal frame",
			lines:   usage,
			wantErr: "closed unexpectedly",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := codexFixture(tc.lines)
			var usages []*UsageInfo
			_, _, err := (&Codex{}).stream(r, "s", "t", func(e StreamEvent) {
				if e.Type == EventUsage && e.Usage != nil {
					usages = append(usages, e.Usage)
				}
			})
			switch {
			case tc.wantCancel && !errors.Is(err, context.Canceled):
				t.Fatalf("error = %v, want context.Canceled", err)
			case !tc.wantCancel && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if len(usages) != 1 {
				t.Fatalf("usage events = %d, want exactly 1", len(usages))
			}
			if usages[0].ContextSize != 475000 || usages[0].TotalTokens != 10 {
				t.Fatalf("usage = %+v", usages[0])
			}
		})
	}
}

// Only Codex's verified vanished-rollout message may trigger recovery. Other
// errors that merely mention a missing object must surface unchanged.
func TestCodexThreadMissingIsNarrow(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    bool
	}{
		{"no rollout found for thread id thr_1", true},
		{"NO ROLLOUT FOUND FOR THREAD ID thr_1", true},
		{"working directory does not exist", false},
		{"thread not found", false},
		{"invalid session id", false},
		{"transport does not exist", false},
	} {
		err := errors.New(tc.message)
		if got := codexThreadMissing(err); got != tc.want {
			t.Errorf("codexThreadMissing(%q) = %v, want %v", tc.message, got, tc.want)
		}
	}
	if codexThreadMissing(nil) {
		t.Error("codexThreadMissing(nil) = true")
	}
}

// Notifications that arrive before an RPC response used to be dropped. A quota
// snapshot delivered while thread/resume was answering must still reach the
// stream and update the cache.
func TestCodexCallQueuesNotifications(t *testing.T) {
	c := &Codex{}
	r := codexFixture(`{"method":"account/rateLimits/updated","params":{"rateLimits":{"planType":"plus","primary":{"usedPercent":42,"windowDurationMins":300}}}}
{"id":1,"result":{"thread":{"id":"s"}}}
{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}`)
	var session struct{ Thread struct{ ID string } }
	if err := r.call("thread/resume", codexParams{}, &session); err != nil {
		t.Fatal(err)
	}
	if session.Thread.ID != "s" {
		t.Fatalf("thread id = %q", session.Thread.ID)
	}
	if _, _, err := c.stream(r, "s", "t", func(StreamEvent) {}); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	quota := cloneQuotaInfo(c.quota)
	c.mu.Unlock()
	if quota == nil || len(quota.Windows) != 1 || quota.Windows[0].UsedPercent != 42 {
		t.Fatalf("quota = %+v, want the queued 42%% window", quota)
	}
}

// A vanished rollout restarts the thread, but the new one must receive the
// bounded transcript prefix so the conversation is not silently lost.
func TestCodexMissingThreadRecoversContext(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	requests := filepath.Join(dir, "requests")
	t.Setenv("REQUESTS", requests)
	script := `#!/bin/sh
read_request() { IFS= read -r request || exit 1; printf '%s\n' "$request" >> "$REQUESTS"; }
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
echo '{"id":3,"error":{"code":-32600,"message":"no rollout found for thread id s"}}'
read_request
echo '{"id":4,"result":{"thread":{"id":"fresh"}}}'
read_request
echo '{"id":5,"result":{"turn":{"id":"t"}}}'
echo '{"method":"turn/completed","params":{"threadId":"fresh","turn":{"id":"t","status":"completed","items":[{"type":"agentMessage","id":"m","text":"ok"}]}}}'
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	const recovered = "<context_handoff>\n[user] earlier question\n</context_handoff>\n"
	session, text, _, err := NewCodex(binary).Send(t.Context(), SendParams{
		SessionID: "s", CWD: dir, Prompt: "new question",
		RecoverContext: func() (string, error) { return recovered, nil },
	}, func(StreamEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	if session != "fresh" || text != "ok" {
		t.Fatalf("session %q text %q", session, text)
	}
	data, err := os.ReadFile(requests)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 6 {
		t.Fatalf("requests = %s", data)
	}
	turnRequest := lines[len(lines)-1]
	recoveredAt := strings.Index(turnRequest, "earlier question")
	newAt := strings.Index(turnRequest, "new question")
	if recoveredAt < 0 || newAt < 0 || recoveredAt > newAt {
		t.Fatalf("turn input missing recovered context before prompt: %s", turnRequest)
	}
}

// Notifications queued while resuming the thread describe the previous turn. A
// stale fatal error or systemError must not terminate the turn just starting.
func TestCodexStalePreTurnNotificationsDoNotFailNewTurn(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	requests := filepath.Join(dir, "requests")
	t.Setenv("REQUESTS", requests)
	script := `#!/bin/sh
read_request() { IFS= read -r request || exit 1; printf '%s\n' "$request" >> "$REQUESTS"; }
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
echo '{"method":"error","params":{"threadId":"s","turnId":"old","error":{"message":"stale transport error"},"willRetry":false}}'
echo '{"method":"thread/status/changed","params":{"threadId":"s","status":{"type":"systemError"}}}'
echo '{"id":3,"result":{"thread":{"id":"s"}}}'
read_request
echo '{"id":4,"result":{"turn":{"id":"t"}}}'
echo '{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"a","delta":"ok"}}'
echo '{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}'
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	_, text, _, err := NewCodex(binary).Send(t.Context(), SendParams{
		SessionID: "s", CWD: dir, Prompt: "hi",
	}, func(StreamEvent) {})
	if err != nil {
		t.Fatalf("stale pre-turn notification failed the new turn: %v", err)
	}
	if text != "ok" {
		t.Fatalf("text = %q, want ok", text)
	}
}

// Early deltas can arrive before the turn/start response. Coalescing must keep
// every character instead of evicting the oldest frames and returning success.
func TestCodexEarlyDeltasSurvivePendingQueue(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	t.Setenv("REQUESTS", filepath.Join(dir, "requests"))
	const deltas = codexPendingMax + 1
	script := fmt.Sprintf(`#!/bin/sh
read_request() { IFS= read -r request || exit 1; printf '%%s\n' "$request" >> "$REQUESTS"; }
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
echo '{"id":3,"result":{"thread":{"id":"s"}}}'
read_request
i=0
while [ "$i" -lt %d ]; do
 echo '{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"a","delta":"x"}}'
 i=$((i+1))
done
echo '{"id":4,"result":{"turn":{"id":"t"}}}'
echo '{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}'
`, deltas)
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	_, text, _, err := NewCodex(binary).Send(t.Context(), SendParams{
		SessionID: "s", CWD: dir, Prompt: "hi",
	}, func(StreamEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	if text != strings.Repeat("x", deltas) {
		t.Fatalf("text = %d runes, want %d (an early delta was dropped)", len(text), deltas)
	}
}

// Stale idle can arrive after thread/resume responds but before turn/start
// responds. It is still pre-turn state; partial output followed by EOF must not
// be reported as a successful turn.
func TestCodexStaleIdleBeforeTurnStartDoesNotSucceedOnEOF(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	t.Setenv("REQUESTS", filepath.Join(dir, "requests"))
	script := `#!/bin/sh
read_request() { IFS= read -r request || exit 1; printf '%s\n' "$request" >> "$REQUESTS"; }
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
echo '{"id":3,"result":{"thread":{"id":"s"}}}'
read_request
echo '{"method":"thread/status/changed","params":{"threadId":"s","status":{"type":"idle"}}}'
echo '{"id":4,"result":{"turn":{"id":"t"}}}'
echo '{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"a","delta":"partial"}}'
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := NewCodex(binary).Send(t.Context(), SendParams{
		SessionID: "s", CWD: dir, Prompt: "hi",
	}, func(StreamEvent) {})
	if err == nil || !strings.Contains(err.Error(), "closed unexpectedly") {
		t.Fatalf("error = %v, want the EOF failure instead of a successful partial turn", err)
	}
}

func TestCodexDiscardPreTurnTerminals(t *testing.T) {
	r := &codexRPC{pending: []codexFrame{
		{Method: "error"},
		{Method: "thread/status/changed"},
		{Method: "turn/completed"},
		{Method: "account/rateLimits/updated"},
	}}
	r.discardPreTurnTerminals()
	if len(r.pending) != 1 || r.pending[0].Method != "account/rateLimits/updated" {
		t.Fatalf("pending = %+v, want only the rate-limit notification", r.pending)
	}
}

func TestCodexNotificationQueueFailsExplicitly(t *testing.T) {
	r := &codexRPC{}
	for i := 0; i < codexPendingMax; i++ {
		if err := r.queuePending(codexFrame{
			Method: "item/started",
			Params: json.RawMessage(fmt.Sprintf(`{"i":%d}`, i)),
		}); err != nil {
			t.Fatalf("queue frame %d: %v", i, err)
		}
	}
	err := r.queuePending(codexFrame{Method: "item/started", Params: json.RawMessage(`{"i":999}`)})
	if err == nil || !strings.Contains(err.Error(), "buffer exceeded") {
		t.Fatalf("overflow error = %v, want explicit buffer error", err)
	}
	if len(r.pending) != codexPendingMax {
		t.Fatalf("pending = %d, want %d", len(r.pending), codexPendingMax)
	}
}

func TestCodexNotificationQueueCoalescesDeltas(t *testing.T) {
	r := &codexRPC{}
	const count = codexPendingMax + 1
	for i := 0; i < count; i++ {
		if err := r.queuePending(codexFrame{
			Method: "item/agentMessage/delta",
			Params: json.RawMessage(`{"threadId":"s","turnId":"t","itemId":"a","delta":"x"}`),
		}); err != nil {
			t.Fatalf("queue delta %d: %v", i, err)
		}
	}
	if len(r.pending) != 1 {
		t.Fatalf("pending = %d, want one coalesced delta", len(r.pending))
	}
	var delta codexDeltaPayload
	if err := json.Unmarshal(r.pending[0].Params, &delta); err != nil {
		t.Fatal(err)
	}
	if delta.Delta != strings.Repeat("x", count) {
		t.Fatalf("coalesced delta = %d runes, want %d", len(delta.Delta), count)
	}
}

func TestCodexNotificationQueueReplacesRateLimits(t *testing.T) {
	r := &codexRPC{}
	first := codexFrame{Method: "account/rateLimits/updated", Params: json.RawMessage(`{"rateLimits":{"planType":"plus"}}`)}
	second := codexFrame{Method: "account/rateLimits/updated", Params: json.RawMessage(`{"rateLimits":{"planType":"pro"}}`)}
	if err := r.queuePending(first); err != nil {
		t.Fatal(err)
	}
	if err := r.queuePending(second); err != nil {
		t.Fatal(err)
	}
	if len(r.pending) != 1 || string(r.pending[0].Params) != string(second.Params) {
		t.Fatalf("pending = %+v, want only the newest disposable snapshot", r.pending)
	}
}

func TestCodexNotificationQueueEnforcesByteBound(t *testing.T) {
	r := &codexRPC{pendingBytes: codexPendingMaxBytes}
	err := r.queuePending(codexFrame{Method: "item/started", Params: json.RawMessage(`{}`)})
	if err == nil || !strings.Contains(err.Error(), "buffer exceeded") {
		t.Fatalf("byte overflow error = %v, want explicit buffer error", err)
	}
}

func TestCodexThoughtBuffersReleaseOnCompletion(t *testing.T) {
	thoughts := codexThoughts{}
	if !thoughts.delta("r", "check", true) || !thoughts.delta("r", "ing", true) {
		t.Fatal("summary deltas were not recorded")
	}
	if rest := thoughts.complete("r", "checking"); rest != "" {
		t.Fatalf("completed rest = %q, want empty (already streamed)", rest)
	}
	if len(thoughts) != 0 {
		t.Fatalf("thought buffers = %d after completion, want 0", len(thoughts))
	}

	thoughts.delta("r2", "start", true)
	if rest := thoughts.complete("r2", "start and finish"); rest != " and finish" {
		t.Fatalf("completed rest = %q, want the unseen tail", rest)
	}
	if len(thoughts) != 0 {
		t.Fatalf("thought buffers = %d after completion, want 0", len(thoughts))
	}

	thoughts.delta("r3", "raw", false)
	if thoughts.delta("r3", "summary", true) != true {
		t.Fatal("summary delta was not recorded")
	}
	if thoughts.delta("r3", "late raw", false) {
		t.Fatal("raw delta accepted after a summary")
	}
	thoughts.complete("r3", "summary")
	if len(thoughts) != 0 {
		t.Fatalf("thought buffers = %d after completion, want 0", len(thoughts))
	}
}

func TestCodexSendNilEmit(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	t.Setenv("REQUESTS", filepath.Join(dir, "requests"))
	script := `#!/bin/sh
read_request() { IFS= read -r request || exit 1; }
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
echo '{"id":3,"result":{"thread":{"id":"s"}}}'
read_request
echo '{"id":4,"result":{"turn":{"id":"t"}}}'
echo '{"method":"item/agentMessage/delta","params":{"threadId":"s","turnId":"t","itemId":"a","delta":"ok"}}'
echo '{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"completed"}}}'
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if _, text, _, err := NewCodex(binary).Send(t.Context(), SendParams{CWD: dir, Prompt: "hi"}, nil); err != nil || text != "ok" {
		t.Fatalf("text %q error %v", text, err)
	}
}
