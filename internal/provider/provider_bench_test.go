package provider

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Benchmarks for the streaming hot paths. Run with:
//
//	go test ./internal/provider -run '^$' -bench . -benchmem

func benchSink() (func(StreamEvent), *int) {
	n := 0
	return func(StreamEvent) { n++ }, &n
}

var (
	benchACPTextChunk = json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Hello, this is a streamed token chunk "}}`)
	benchACPThought   = json.RawMessage(`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Thinking about the next step"}}`)
	benchACPToolStart = json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"call_1","name":"run_command","title":"Run command","status":"pending","args":{"CommandLine":"go test ./...","Cwd":"/tmp/project"}}`)
	benchACPToolProg  = json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"call_1","status":"in_progress"}`)
	benchACPToolDone  = json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"call_1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"ok  github.com/example/pkg  0.123s\nPASS"}}]}`)
)

var benchTurnSink *acpTurn

func BenchmarkNewACPTurn(b *testing.B) {
	emit, _ := benchSink()
	b.ReportAllocs()
	for b.Loop() {
		benchTurnSink = newACPTurn("thr", "model", emit)
	}
}

func BenchmarkACPTurnApplyTextDelta(b *testing.B) {
	emit, _ := benchSink()
	turn := newACPTurn("thr", "model", emit)
	b.ReportAllocs()
	b.SetBytes(int64(len(benchACPTextChunk)))
	for b.Loop() {
		turn.apply(benchACPTextChunk)
		if turn.builder.Len() > 1<<20 {
			turn.builder.Reset()
		}
	}
}

func BenchmarkACPTurnApplyThought(b *testing.B) {
	emit, _ := benchSink()
	turn := newACPTurn("thr", "model", emit)
	b.ReportAllocs()
	for b.Loop() {
		turn.apply(benchACPThought)
	}
}

func BenchmarkACPTurnApplyToolLifecycle(b *testing.B) {
	emit, _ := benchSink()
	turn := newACPTurn("thr", "model", emit)
	b.ReportAllocs()
	for b.Loop() {
		turn.apply(benchACPToolStart)
		turn.apply(benchACPToolProg)
		turn.apply(benchACPToolDone)
		turn.summaries = turn.summaries[:0]
	}
}

// benchACPStream is a newline-delimited stdout capture: mostly text chunks
// with one tool lifecycle, wrapped in session/update notifications.
func benchACPStream(chunks int) []byte {
	var buf bytes.Buffer
	frame := func(update json.RawMessage) {
		fmt.Fprintf(&buf, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess_bench","update":%s}}`+"\n", update)
	}
	frame(benchACPToolStart)
	for range chunks {
		frame(benchACPTextChunk)
	}
	frame(benchACPToolProg)
	frame(benchACPToolDone)
	return buf.Bytes()
}

// BenchmarkACPReadFrames measures the full stdout path: line framing,
// JSON-RPC envelope decode, session/update routing through the broker, and
// the turn's apply. One op is one frame.
func BenchmarkACPReadFrames(b *testing.B) {
	const chunks = 125 // stays below the 256-frame subscriber buffer
	stream := benchACPStream(chunks)
	frames := chunks + 3
	prov := NewACP(ACPConfig{})
	updates, unsubscribe := prov.subscribe("sess_bench")
	defer unsubscribe()
	emit, _ := benchSink()
	turn := newACPTurn("thr", "model", emit)
	src := bytes.NewReader(stream)
	reader := bufio.NewReaderSize(src, 64*1024)

	b.ReportAllocs()
	b.SetBytes(int64(len(stream) / frames))
	b.ResetTimer()
	for i := 0; i < b.N; i += frames {
		src.Reset(stream)
		reader.Reset(src)
		for {
			line, err := readACPLine(reader, acpMaxLineBytes)
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				var msg rpcMessage
				if json.Unmarshal(trimmed, &msg) == nil {
					prov.handleMessage(msg)
				}
			}
			if err != nil {
				break
			}
		}
		drainUpdates(updates, turn)
		turn.builder.Reset()
		turn.summaries = turn.summaries[:0]
	}
}

func benchOpenCodeSSE(deltas int) []byte {
	var buf strings.Builder
	event := func(typ, data string) {
		fmt.Fprintf(&buf, "event: message\ndata: {\"type\":%q,\"data\":%s}\n\n", typ, data)
	}
	event("session.tool.called", `{"sessionID":"ses_bench","id":"tool_1","name":"bash","input":{"command":"go test ./...","description":"Run tests"}}`)
	for i := range deltas {
		event("session.text.delta", fmt.Sprintf(`{"sessionID":"ses_bench","assistantMessageID":"msg_1","ordinal":%d,"delta":"Hello, this is a streamed token chunk "}`, i%2))
	}
	event("session.tool.success", `{"sessionID":"ses_bench","id":"tool_1","content":[{"type":"text","text":"ok  github.com/example/pkg  0.123s\nPASS"}]}`)
	return []byte(buf.String())
}

// BenchmarkOpenCodeSSEStream measures SSE framing, envelope decode, session
// routing, and translate for a mostly-text stream. One op is one event.
func BenchmarkOpenCodeSSEStream(b *testing.B) {
	const deltas = 126
	stream := benchOpenCodeSSE(deltas)
	frames := deltas + 2
	p := NewOpenCode(OpenCodeConfig{BaseURL: "http://127.0.0.1:1"})
	events, unsubscribe := p.subscribe("ses_bench")
	defer unsubscribe()
	emit, _ := benchSink()
	active := map[string]struct{}{}
	src := bytes.NewReader(stream)

	b.ReportAllocs()
	b.SetBytes(int64(len(stream) / frames))
	b.ResetTimer()
	for i := 0; i < b.N; i += frames {
		src.Reset(stream)
		st := newOpenCodeStreamState()
		if _, err := scanSSE(src, p.handleSSEPayload); err != nil {
			b.Fatal(err)
		}
		for n := 0; n < frames; n++ {
			ev := <-events
			if _, err := p.translate(ev, st, "ses_bench", "thr", "model", active, emit); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkOpenCodeTranslateTextDelta(b *testing.B) {
	p := NewOpenCode(OpenCodeConfig{BaseURL: "http://127.0.0.1:1"})
	emit, _ := benchSink()
	active := map[string]struct{}{}
	ev := openCodeEvent{Type: "session.text.delta", Data: json.RawMessage(`{"sessionID":"ses_bench","assistantMessageID":"msg_1","ordinal":0,"delta":"Hello, this is a streamed token chunk "}`)}
	b.ReportAllocs()
	st := newOpenCodeStreamState()
	for i := 0; b.Loop(); i++ {
		if i%4096 == 0 {
			st = newOpenCodeStreamState()
		}
		_, _ = p.translate(ev, st, "ses_bench", "thr", "model", active, emit)
	}
}

func BenchmarkTruncateOneLine(b *testing.B) {
	short := "ok  github.com/example/pkg  0.123s\nPASS"
	long := strings.Repeat("line of tool output with   some spacing\n", 4096)
	b.Run("short", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = truncate(oneLine(short), 200)
		}
	})
	b.Run("long", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = truncate(oneLine(long), 200)
		}
	})
	b.Run("short_truncateLine", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = truncateLine(short, 200)
		}
	})
	b.Run("long_truncateLine", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = truncateLine(long, 200)
		}
	})
}
