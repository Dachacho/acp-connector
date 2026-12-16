package provider

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// idleReleasedTurn runs one turn on conn until the turn idle timeout releases
// it while the agent still owes the session/prompt response, and returns that
// prompt request.
func idleReleasedTurn(t *testing.T, prov *ACPProvider, conn *fakeACPConn) rpcMessage {
	t.Helper()
	_, first := startACPSend(prov, SendParams{CWD: "/tmp/drain", Prompt: "first"})
	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/drain", "")
	prompt := conn.next(t)
	if prompt.Method != "session/prompt" {
		t.Fatalf("request = %q, want session/prompt", prompt.Method)
	}
	if res := waitACPResult(t, first); res.err == nil || !strings.Contains(res.err.Error(), "idle") {
		t.Fatalf("first Send error = %v, want idle timeout", res.err)
	}
	if msg := conn.next(t); msg.Method != "session/cancel" {
		t.Fatalf("request = %q, want session/cancel", msg.Method)
	}
	return prompt
}

func TestACPReleasedTurnDrainsBeforeNextPrompt(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory:  func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:     time.Hour,
		TurnIdleTimeout: 50 * time.Millisecond,
	})
	defer prov.Close()
	oldPrompt := idleReleasedTurn(t, prov, conn)

	collector, second := startACPSend(prov, SendParams{SessionID: "sess-1", CWD: "/tmp/drain", Prompt: "second"})
	// The old prompt is still running: the new one must not overlap it.
	select {
	case msg := <-conn.lines:
		t.Fatalf("sent %q while the previous prompt was still running", msg.Method)
	case res := <-second:
		t.Fatalf("second Send returned early: %+v", res)
	case <-time.After(100 * time.Millisecond):
	}
	// Late output of the abandoned prompt, then its answer.
	conn.notify("session/update", acpUpdate("agent_message_chunk", map[string]any{
		"content": map[string]any{"type": "text", "text": "STALE"},
	}))
	conn.reply(oldPrompt.ID, map[string]any{"stopReason": "cancelled"})

	prompt := conn.next(t)
	if prompt.Method != "session/prompt" {
		t.Fatalf("request = %q, want the second session/prompt", prompt.Method)
	}
	conn.notify("session/update", acpUpdate("agent_message_chunk", map[string]any{
		"content": map[string]any{"type": "text", "text": "fresh"},
	}))
	conn.reply(prompt.ID, map[string]any{"stopReason": "end_turn"})
	res := waitACPResult(t, second)
	if res.err != nil || res.text != "fresh" {
		t.Fatalf("second turn = %q, %v; want only fresh output", res.text, res.err)
	}
	for _, event := range collector.snapshot() {
		if strings.Contains(event.Text, "STALE") {
			t.Fatalf("stale update leaked into the next turn: %+v", event)
		}
	}
}

func TestACPDrainWaitKillsWedgedAgent(t *testing.T) {
	first, second := newFakeACPConn(t), newFakeACPConn(t)
	var spawned atomic.Int32
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) {
			if spawned.Add(1) == 1 {
				return first.transport(), nil
			}
			return second.transport(), nil
		},
		IdleTimeout:     time.Hour,
		TurnIdleTimeout: 50 * time.Millisecond,
		DrainWait:       50 * time.Millisecond,
	})
	defer prov.Close()
	idleReleasedTurn(t, prov, first)

	// The agent never answers the abandoned prompt: the next turn kills it
	// and starts over on a fresh process instead of hanging.
	_, next := startACPSend(prov, SendParams{SessionID: "sess-1", CWD: "/tmp/drain", Prompt: "again"})
	select {
	case <-first.killed:
	case <-time.After(5 * time.Second):
		t.Fatal("wedged agent was never killed")
	}
	second.handleInitialize(t)
	second.handleSessionNew(t, "/tmp/drain", "")
	prompt := second.next(t)
	if prompt.Method != "session/prompt" {
		t.Fatalf("request = %q, want session/prompt on the new process", prompt.Method)
	}
	second.reply(prompt.ID, map[string]any{"stopReason": "end_turn"})
	if res := waitACPResult(t, next); res.err != nil {
		t.Fatalf("turn after restart: %v", res.err)
	}
}

func TestACPBusySuspendsTurnIdleTimeout(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory:  func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:     time.Hour,
		TurnIdleTimeout: 10 * time.Millisecond,
	})
	defer prov.Close()

	checks := make(chan struct{}, 16)
	busy := func() bool {
		select {
		case checks <- struct{}{}:
		default:
		}
		return true
	}
	_, result := startACPSend(prov, SendParams{CWD: "/tmp/busy", Prompt: "ask", Busy: busy})
	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/busy", "")
	prompt := conn.next(t)
	for range 3 {
		select {
		case <-checks:
		case <-time.After(5 * time.Second):
			t.Fatal("idle timer never consulted Busy")
		}
	}
	conn.reply(prompt.ID, map[string]any{"stopReason": "end_turn"})
	if res := waitACPResult(t, result); res.err != nil {
		t.Fatalf("busy turn aborted: %v", res.err)
	}
}

func TestACPRunningToolSuspendsTurnIdleTimeout(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory:  func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:     time.Hour,
		TurnIdleTimeout: 15 * time.Millisecond,
	})
	defer prov.Close()

	_, result := startACPSend(prov, SendParams{CWD: "/tmp/tool-busy", Prompt: "run tests"})
	conn.handleInitialize(t)
	conn.handleSessionNew(t, "/tmp/tool-busy", "")
	_ = conn.next(t) // session/prompt

	conn.notify("session/update", acpUpdate("tool_call", map[string]any{
		"toolCallId": "tool-long",
		"title":      "Bash",
		"status":     "in_progress",
	}))

	// While the tool is running, silence must not trip the turn idle timeout.
	select {
	case res := <-result:
		t.Fatalf("turn aborted while tool was running: %+v", res)
	case <-time.After(60 * time.Millisecond):
	}

	// Once the tool finishes, silence resumes normal idle timeout behavior.
	conn.notify("session/update", acpUpdate("tool_call_update", map[string]any{
		"toolCallId": "tool-long",
		"status":     "completed",
	}))
	if res := waitACPResult(t, result); res.err == nil || !strings.Contains(res.err.Error(), "idle") {
		t.Fatalf("after tool completed, Send error = %v, want idle timeout", res.err)
	}
}

// blockingStdin never reads: every write blocks until Close.
func newBlockedProvider(t *testing.T, writeTimeout time.Duration) (*ACPProvider, chan struct{}, *io.PipeReader) {
	t.Helper()
	reader, writer := io.Pipe()
	killed := make(chan struct{})
	prov := NewACP(ACPConfig{IdleTimeout: time.Hour, WriteTimeout: writeTimeout})
	prov.mu.Lock()
	prov.transport = &ACPTransport{
		Stdin: writer,
		Kill: func() error {
			close(killed)
			return writer.Close()
		},
	}
	prov.mu.Unlock()
	t.Cleanup(func() { _ = reader.Close() })
	return prov, killed, reader
}

func TestACPWriteTimeoutKillsAgent(t *testing.T) {
	prov, killed, _ := newBlockedProvider(t, 20*time.Millisecond)
	err := prov.sendNotification("session/cancel", map[string]any{"sessionId": "s"})
	if !errors.Is(err, errACPWriteTimeout) {
		t.Fatalf("write error = %v, want errACPWriteTimeout", err)
	}
	select {
	case <-killed:
	default:
		t.Fatal("wedged agent was not killed")
	}
}

func TestACPCancelHonorsContext(t *testing.T) {
	prov, _, reader := newBlockedProvider(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- prov.Cancel(ctx, "s") }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Cancel = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Cancel ignored its context")
	}
	// The write is still in flight and must keep writeMu until it returns.
	if prov.writeMu.TryLock() {
		t.Fatal("writeMu released while a write was still in flight")
	}
	_ = reader.Close()
}

// A sign-in failure on session/load is reported, not hidden behind a fresh
// session; a missing session still falls back to session/new.
func TestACPSessionLoadErrorHandling(t *testing.T) {
	for _, tc := range []struct {
		name        string
		code        int
		message     string
		wantNew     bool
		wantErrPart string
	}{
		{name: "auth required", code: -32000, message: "Authentication required", wantErrPart: "sign in"},
		{name: "missing session", code: -32002, message: "Resource not found", wantNew: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := newFakeACPConn(t)
			prov := NewACP(ACPConfig{
				CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
				IdleTimeout:    time.Hour,
				AuthHint:       "Run the agent once to sign in.",
			})
			defer func() { _ = prov.Close() }()
			_, result := startACPSend(prov, SendParams{SessionID: "sess-saved", CWD: "/tmp/load", Prompt: "go"})
			conn.handleInitializeWithCapabilities(t, map[string]any{"loadSession": true})
			load := conn.next(t)
			if load.Method != "session/load" {
				t.Fatalf("request = %q, want session/load", load.Method)
			}
			conn.replyError(load.ID, tc.code, tc.message)
			if !tc.wantNew {
				res := waitACPResult(t, result)
				if res.err == nil || !strings.Contains(res.err.Error(), tc.wantErrPart) {
					t.Fatalf("Send error = %v, want it to mention %q", res.err, tc.wantErrPart)
				}
				return
			}
			conn.handleSessionNew(t, "/tmp/load", "")
			prompt := conn.next(t)
			if prompt.Method != "session/prompt" {
				t.Fatalf("request = %q, want session/prompt", prompt.Method)
			}
			conn.reply(prompt.ID, map[string]any{"stopReason": "end_turn"})
			if res := waitACPResult(t, result); res.err != nil {
				t.Fatalf("fallback turn: %v", res.err)
			}
		})
	}
}

// OnReap must name only the sessions the dead process served, on both the
// idle-reap and the unexpected-exit path, so the caller never clears a
// session id that a newer process handed out in the meantime.
func TestACPOnReapNamesOnlyDeadProcessSessions(t *testing.T) {
	for _, path := range []string{"reap", "exit"} {
		t.Run(path, func(t *testing.T) {
			conn := newFakeACPConn(t)
			got := make(chan []string, 1)
			prov := NewACP(ACPConfig{
				CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
				IdleTimeout:    time.Hour,
				OnReap:         func(ids []string) { got <- ids },
			})
			defer prov.Close()

			done := make(chan struct{})
			prov.mu.Lock()
			prov.transport = conn.transport()
			prov.sessions = map[string]string{"old-a": "", "old-b": ""}
			prov.procDone = done
			gen := prov.transportGen
			prov.mu.Unlock()

			if path == "reap" {
				prov.reap()
			} else {
				prov.transportExited(done, gen)
			}

			var ids []string
			select {
			case ids = <-got:
			case <-time.After(5 * time.Second):
				t.Fatal("OnReap not called")
			}
			sort.Strings(ids)
			if strings.Join(ids, ",") != "old-a,old-b" {
				t.Fatalf("OnReap ids = %v, want [old-a old-b]", ids)
			}
		})
	}
}
