package provider

import (
	"bufio"
	"encoding/json"
	"math/rand"
	"strings"
	"sync"
	"testing"
)

// Reference implementations of the text helpers before their fast paths.
func refOneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func refTruncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	if n <= 3 {
		return string(runes[:n])
	}
	return string(runes[:n-3]) + "..."
}

func refToolCompletionLine(values ...string) string {
	for _, value := range values {
		if line := refOneLine(value); line != "" {
			return line
		}
	}
	return "no output"
}

func TestTextHelpersMatchReference(t *testing.T) {
	cases := []string{
		"", " ", "a", " a", "a ", "a  b", "a\tb", "a\nb", "clean line here",
		"héllo wörld", " nbsp ", "a b", "\xff\xfe bad utf8 \xff",
		strings.Repeat("x", 300), strings.Repeat("é", 250), strings.Repeat("ab ", 120),
		strings.Repeat(" \n", 200) + "tail", "日本語のテキスト " + strings.Repeat("字", 210),
		strings.Repeat("\xff", 205),
	}
	alphabet := []string{"a", "b", "é", "字", " ", "  ", "\n", "\t", " ", "\xff", " "}
	rng := rand.New(rand.NewSource(1))
	for range 2000 {
		var b strings.Builder
		for range rng.Intn(420) {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		cases = append(cases, b.String())
	}
	for _, s := range cases {
		if got, want := oneLine(s), refOneLine(s); got != want {
			t.Fatalf("oneLine(%q) = %q, want %q", s, got, want)
		}
		for _, n := range []int{0, 1, 3, 4, 10, 160, 200, 280} {
			if got, want := truncate(s, n), refTruncate(s, n); got != want {
				t.Fatalf("truncate(%q, %d) = %q, want %q", s, n, got, want)
			}
			if got, want := truncateLine(s, n), refTruncate(refOneLine(s), n); got != want {
				t.Fatalf("truncateLine(%q, %d) = %q, want %q", s, n, got, want)
			}
		}
		for _, name := range []string{"", "bash", "a_much_longer_tool_name"} {
			got := truncate(name+": "+toolCompletionLine("", s), 200)
			want := refTruncate(name+": "+refToolCompletionLine("", s), 200)
			if got != want {
				t.Fatalf("toolCompletionLine(%q) with %q = %q, want %q", s, name, got, want)
			}
		}
	}
}

func TestACPContentDecode(t *testing.T) {
	cases := []struct {
		name       string
		update     string
		wantText   string
		wantOutput string
	}{
		{"text block", `{"content":{"type":"text","text":"hi"}}`, "hi", ""},
		{"absent", `{}`, "", ""},
		{"null", `{"content":null}`, "", ""},
		{"string", `{"content":"oops"}`, "", ""},
		{"bad text type", `{"content":{"type":"text","text":5}}`, "", ""},
		{"tool array", `{"content":[{"type":"content","content":{"type":"text","text":"out"}}]}`, "", "out"},
		{"array on chunk", `{"content":[{"type":"text","text":"x"}]}`, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var u acpUpdatePayload
			if err := json.Unmarshal([]byte(tc.update), &u); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if u.Content.text != tc.wantText {
				t.Fatalf("text = %q, want %q", u.Content.text, tc.wantText)
			}
			if got := acpToolOutputText(u.Content.raw); got != tc.wantOutput {
				t.Fatalf("tool output = %q, want %q", got, tc.wantOutput)
			}
		})
	}
}

func TestReadACPLineBufLongLines(t *testing.T) {
	long := strings.Repeat("x", 100)
	input := "short\n" + long + "\n" + long + long + "\npartial"
	reader := bufio.NewReaderSize(strings.NewReader(input), 16)
	var scratch []byte
	var got []string
	for {
		line, err := readACPLineBuf(reader, 1024, &scratch)
		if len(line) > 0 {
			got = append(got, string(line))
		}
		if err != nil {
			break
		}
	}
	want := []string{"short\n", long + "\n", long + long + "\n", "partial"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", got, want)
	}

	reader = bufio.NewReaderSize(strings.NewReader(long+"\n"), 16)
	if _, err := readACPLineBuf(reader, 50, &scratch); err != errACPLineTooLong {
		t.Fatalf("err = %v, want errACPLineTooLong", err)
	}
}

// TestACPSessionUpdateSharedPayload drives one decoded update to two
// subscribers of the same session concurrently (run with -race).
func TestACPSessionUpdateSharedPayload(t *testing.T) {
	prov := NewACP(ACPConfig{})
	a, unsubA := prov.subscribe("s1")
	defer unsubA()
	b, unsubB := prov.subscribe("s1")
	defer unsubB()

	frames := []string{
		`{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"c1","name":"mcp__x__run","status":"pending","args":{"CommandLine":"ls"}}}`,
		`{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello"}}}`,
		`{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"done"}}]}}`,
		// A type error takes the layered fallback: forwarded raw, dropped by apply.
		`{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":"many"}}`,
		`{"sessionId":"s1","update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"/plan","description":" Plan "}]}}`,
	}
	for _, f := range frames {
		prov.handleSessionUpdate(json.RawMessage(f))
	}

	var wg sync.WaitGroup
	results := make([][]StreamEvent, 2)
	for i, ch := range []<-chan acpEnvelope{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var events []StreamEvent
			turn := newACPTurn("thr", "m", func(ev StreamEvent) { events = append(events, ev) })
			drainUpdates(ch, turn)
			results[i] = events
		}()
	}
	wg.Wait()

	for i, events := range results {
		var kinds []string
		for _, ev := range events {
			kinds = append(kinds, string(ev.Type)+":"+ev.ToolName+":"+ev.Text+ev.Summary)
		}
		want := "tool_start:run:ls|text_delta::hello|tool_end:run:done"
		if got := strings.Join(kinds, "|"); got != want {
			t.Fatalf("subscriber %d events = %q, want %q", i, got, want)
		}
	}
	cmds := prov.commands
	if len(cmds) != 1 || cmds[0].Name != "plan" || cmds[0].Description != "Plan" {
		t.Fatalf("commands = %+v", cmds)
	}
}

// TestOpenCodeDispatchSharedDecode checks that the decode dispatch caches is
// safe for concurrent subscribers and matches an undecoded event.
func TestOpenCodeDispatchSharedDecode(t *testing.T) {
	p := NewOpenCode(OpenCodeConfig{BaseURL: "http://127.0.0.1:1"})
	a, unsubA := p.subscribe("ses")
	defer unsubA()
	b, unsubB := p.subscribe("ses")
	defer unsubB()

	payloads := []string{
		`{"type":"session.tool.called","data":{"sessionID":"ses","id":"t1","name":"bash","input":{"command":"ls -la"}}}`,
		`{"type":"session.text.delta","data":{"sessionID":"ses","assistantMessageID":"m","ordinal":0,"delta":"hi "}}`,
		`{"type":"session.text.ended","data":{"sessionID":"ses","assistantMessageID":"m","ordinal":0,"text":"hi there"}}`,
		`{"type":"session.tool.success","data":{"sessionID":"ses","id":"t1","content":[{"type":"text","text":"file\nlist"}]}}`,
		`{"type":"session.step.ended","data":{"sessionID":"ses","cost":0.5,"tokens":"bad"}}`,
		`{"type":"session.execution.succeeded","data":{"sessionID":"ses"}}`,
	}
	for _, pl := range payloads {
		if !p.handleSSEPayload([]byte(pl)) {
			t.Fatalf("payload rejected: %s", pl)
		}
	}

	run := func(events <-chan openCodeEvent, strip bool) []string {
		st := newOpenCodeStreamState()
		var out []string
		emit := func(ev StreamEvent) { out = append(out, string(ev.Type)+":"+ev.ToolName+":"+ev.Text+ev.Summary) }
		for {
			ev := <-events
			if strip {
				ev.decoded = nil // force translate's own decode
			}
			done, err := p.translate(ev, st, "ses", "thr", "m", map[string]struct{}{}, emit)
			if err != nil {
				t.Errorf("translate: %v", err)
			}
			if done {
				return out
			}
		}
	}
	var wg sync.WaitGroup
	var cached, plain []string
	wg.Add(2)
	go func() { defer wg.Done(); cached = run(a, false) }()
	go func() { defer wg.Done(); plain = run(b, true) }()
	wg.Wait()
	if strings.Join(cached, "|") != strings.Join(plain, "|") || len(cached) != 4 {
		t.Fatalf("cached decode = %q\nplain decode = %q", cached, plain)
	}
}

func TestScanSSEFraming(t *testing.T) {
	stream := "event: x\ndata: {\"a\":\n data:1}\r\n\r\n: comment\ndata:{\"b\":2}\n\ndata: " +
		strings.Repeat("z", 10) + "\n\ndata: tail"
	var got []string
	received, err := scanSSE(strings.NewReader(stream), func(p []byte) bool {
		got = append(got, string(p))
		return true
	})
	if err != nil || !received {
		t.Fatalf("received=%v err=%v", received, err)
	}
	want := []string{"{\"a\":", "{\"b\":2}", strings.Repeat("z", 10), "tail"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("payloads = %q, want %q", got, want)
	}
}
