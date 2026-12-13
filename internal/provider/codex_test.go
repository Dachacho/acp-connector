package provider

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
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
	text, tools, err := r.stream("s", "t", func(e StreamEvent) { events = append(events, e) })
	if err != nil || text != "OK" || len(tools) != 1 || tools[0] != "pwd" {
		t.Fatalf("text %q tools %v error %v", text, tools, err)
	}
	if len(events) != 4 || events[0].Type != EventToolStart || events[1].Type != EventToolEnd || events[2].Text != "OK" || events[3].Usage == nil || events[3].Usage.TotalTokens != 25 {
		t.Fatalf("events %+v", events)
	}
}

func TestCodexFailure(t *testing.T) {
	r := codexFixture(`{"method":"turn/completed","params":{"threadId":"s","turn":{"id":"t","status":"failed","error":{"message":"limit exceeded"}}}}`)
	if _, _, err := r.stream("s", "t", nil); err == nil || !strings.Contains(err.Error(), "limit exceeded") {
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
		if len(lines) != 5 || !strings.Contains(lines[3], `"model":"test"`) {
			t.Fatalf("requests %s", data)
		}
		var turn struct{ Params struct{ Effort string } }
		if err := json.Unmarshal([]byte(lines[4]), &turn); err != nil || turn.Params.Effort != tc.effort {
			t.Fatalf("turn %s, want effort %q", lines[4], tc.effort)
		}
	}
}
