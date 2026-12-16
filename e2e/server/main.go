// Command server is a dev-only E2E daemon: the real httpapi server, a real
// SQLite store, and the embedded web UI, backed by a deterministic scripted
// provider instead of OpenCode/ACP. It is never built into the production
// binary; Playwright specs under e2e/tests spawn it per test.
//
// Prompt triggers understood by the scripted provider:
//
//	SLOW:<text>      streams a few tokens, then blocks until the turn is cancelled.
//	HOLD_ERROR:<key> fails when released instead of completing normally.
//	HOLD:<key>       streams a few tokens, then blocks until POST /e2e/release?key=<key>
//	                 (or cancel), then finishes cleanly.
//	ASK:<question>   calls Server.AskQuestion with two options ("Alpha", "Beta"),
//	                 then streams the selected answer.
//	ERROR:<message>  streams a token then returns an error.
//	TOOLFAIL:<text>  emits one failed bash tool call, then streams a recovery reply.
//	DELEGATE:<task>  delegates <task> to a child thread via Server.DelegateTask
//	                 (wait=true), then reports the child's summary.
//	ASYNC:<task>     delegates <task> without waiting and ends the turn; the
//	                 server then wakes the parent with the child's result.
//	[subagent results] anywhere: replies "Got subagent results."
//	anything else    streams a deterministic echo reply and finishes.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Dachacho/acp-connector/internal/httpapi"
	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	mockModelID = "mock-model"
	// tokenDelay paces streamed tokens so the browser renders intermediate
	// deltas. Turns stay short and deterministic regardless of the value.
	tokenDelay = 15 * time.Millisecond
)

// delegator is the slice of *httpapi.Server the scripted provider needs.
type delegator interface {
	DelegateTask(ctx context.Context, req mcp.DelegateRequest) (mcp.DelegateStatus, error)
	AskQuestion(ctx context.Context, req mcp.AskQuestionRequest) (mcp.AskQuestionResult, error)
}

// scriptedProvider is a deterministic provider.Provider for browser tests.
type scriptedProvider struct {
	name      string
	delegator atomic.Pointer[delegatorBox]
	sessions  atomic.Int64
	holdMu    sync.Mutex
	holds     map[string]chan struct{}
}

func (p *scriptedProvider) holdChan(key string) chan struct{} {
	p.holdMu.Lock()
	defer p.holdMu.Unlock()
	if p.holds == nil {
		p.holds = make(map[string]chan struct{})
	}
	ch, ok := p.holds[key]
	if !ok {
		ch = make(chan struct{})
		p.holds[key] = ch
	}
	return ch
}

func (p *scriptedProvider) releaseHold(key string) {
	p.holdMu.Lock()
	defer p.holdMu.Unlock()
	if p.holds == nil {
		p.holds = make(map[string]chan struct{})
	}
	ch, ok := p.holds[key]
	if !ok {
		ch = make(chan struct{})
		p.holds[key] = ch
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
}

type delegatorBox struct{ d delegator }

func (p *scriptedProvider) Name() string { return p.name }

func (p *scriptedProvider) Models(context.Context, string) ([]provider.ModelInfo, error) {
	label := "Mock Model"
	if p.name != store.ProviderOpenCode {
		label = "Mock " + p.name
	}
	return []provider.ModelInfo{{Provider: p.name, ID: mockModelID, Label: label}}, nil
}

func (p *scriptedProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{PersistentSessions: true}
}

func (p *scriptedProvider) Cancel(context.Context, string) error { return nil }
func (p *scriptedProvider) Close() error                         { return nil }

func (p *scriptedProvider) Send(ctx context.Context, sp provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
	sessionID := sp.SessionID
	if sessionID == "" {
		sessionID = fmt.Sprintf("mock-session-%d", p.sessions.Add(1))
	}
	prompt := userPrompt(sp.Prompt)
	var out strings.Builder
	stream := func(tokens ...string) error {
		for _, tok := range tokens {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(tokenDelay):
			}
			emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: sp.ThreadID, Text: tok})
			out.WriteString(tok)
		}
		return nil
	}

	switch {
	case strings.HasPrefix(prompt, "SLOW:"):
		if err := stream("Working ", "slowly ", "on ", "it"); err != nil {
			return sessionID, out.String(), nil, err
		}
		// Block until the user cancels: the test controls the turn's end.
		<-ctx.Done()
		return sessionID, out.String(), nil, ctx.Err()

	case strings.HasPrefix(prompt, "HOLD:"), strings.HasPrefix(prompt, "HOLD_ERROR:"):
		mode, key, _ := strings.Cut(prompt, ":")
		key = strings.TrimSpace(key)
		if err := stream("Holding ", key); err != nil {
			return sessionID, out.String(), nil, err
		}
		select {
		case <-p.holdChan(key):
		case <-ctx.Done():
			return sessionID, out.String(), nil, ctx.Err()
		}
		if mode == "HOLD_ERROR" {
			return sessionID, out.String(), nil, errors.New("simulated boom")
		}
		if err := stream(" released"); err != nil {
			return sessionID, out.String(), nil, err
		}
		return sessionID, out.String(), nil, nil

	case strings.HasPrefix(prompt, "ASK:"):
		q := strings.TrimSpace(strings.TrimPrefix(prompt, "ASK:"))
		if q == "" {
			q = "Pick an option"
		}
		box := p.delegator.Load()
		if box == nil {
			return sessionID, "", nil, errors.New("question asker not wired")
		}
		res, err := box.d.AskQuestion(ctx, mcp.AskQuestionRequest{
			ParentThreadID: sp.ThreadID,
			Questions: []mcp.QuestionItem{{
				Question: q,
				Options:  []string{"Alpha", "Beta"},
			}},
		})
		if err != nil {
			return sessionID, out.String(), nil, err
		}
		if res.Cancelled {
			if err := stream("Question cancelled"); err != nil {
				return sessionID, out.String(), nil, err
			}
			return sessionID, out.String(), nil, nil
		}
		choice := ""
		if len(res.Answers) > 0 {
			if len(res.Answers[0].Selected) > 0 {
				choice = strings.Join(res.Answers[0].Selected, ", ")
			} else {
				choice = res.Answers[0].Other
			}
		}
		if err := stream("Answered: ", choice); err != nil {
			return sessionID, out.String(), nil, err
		}
		return sessionID, out.String(), nil, nil

	case strings.HasPrefix(prompt, "ERROR:"):
		msg := strings.TrimSpace(strings.TrimPrefix(prompt, "ERROR:"))
		if msg == "" {
			msg = "mock provider failure"
		}
		if err := stream("Starting "); err != nil {
			return sessionID, out.String(), nil, err
		}
		return sessionID, out.String(), nil, errors.New(msg)

	case strings.HasPrefix(prompt, "TOOLFAIL:"):
		detail := strings.TrimSpace(strings.TrimPrefix(prompt, "TOOLFAIL:"))
		if detail == "" {
			detail = "rg missing"
		}
		emit(provider.StreamEvent{Type: provider.EventToolStart, ThreadID: sp.ThreadID, ToolID: "call-fail", ToolName: "bash", Status: "running", Summary: detail})
		emit(provider.StreamEvent{Type: provider.EventToolEnd, ThreadID: sp.ThreadID, ToolID: "call-fail", ToolName: "bash", Status: "failed", Summary: "exit status 1"})
		if err := stream("Recovered ", "after ", "the tool error."); err != nil {
			return sessionID, out.String(), nil, err
		}
		return sessionID, out.String(), []string{"bash: " + detail}, nil

	case strings.HasPrefix(prompt, "DELEGATE:"):
		task := strings.TrimSpace(strings.TrimPrefix(prompt, "DELEGATE:"))
		box := p.delegator.Load()
		if box == nil {
			return sessionID, "", nil, errors.New("delegation not wired")
		}
		emit(provider.StreamEvent{Type: provider.EventToolStart, ThreadID: sp.ThreadID, ToolID: "call-delegate", ToolName: "delegate_task", Status: "running"})
		childPrompt := "CHILD:" + task
		if strings.HasPrefix(task, "HOLD:") {
			childPrompt = task
			if err := stream("Before delegation. "); err != nil {
				return sessionID, out.String(), nil, err
			}
		}
		status, err := box.d.DelegateTask(ctx, mcp.DelegateRequest{
			ParentThreadID: sp.ThreadID,
			Title:          "Mock subagent",
			Task:           childPrompt,
			Provider:       p.name,
			Model:          mockModelID,
			CWD:            sp.CWD,
			Wait:           true,
		})
		if err != nil {
			emit(provider.StreamEvent{Type: provider.EventToolEnd, ThreadID: sp.ThreadID, ToolID: "call-delegate", ToolName: "delegate_task", Status: "failed", Summary: err.Error()})
			return sessionID, out.String(), nil, err
		}
		emit(provider.StreamEvent{Type: provider.EventToolEnd, ThreadID: sp.ThreadID, ToolID: "call-delegate", ToolName: "delegate_task", Status: "completed", Summary: status.Status})
		if err := stream("Delegation ", "finished: ", status.Status); err != nil {
			return sessionID, out.String(), nil, err
		}
		return sessionID, out.String(), []string{"delegate_task: " + status.Status}, nil

	case strings.Contains(prompt, "[subagent results]"):
		if err := stream("Got ", "subagent ", "results."); err != nil {
			return sessionID, out.String(), nil, err
		}
		return sessionID, out.String(), nil, nil

	case strings.HasPrefix(prompt, "ASYNC:"):
		task := strings.TrimSpace(strings.TrimPrefix(prompt, "ASYNC:"))
		box := p.delegator.Load()
		if box == nil {
			return sessionID, "", nil, errors.New("delegation not wired")
		}
		status, err := box.d.DelegateTask(ctx, mcp.DelegateRequest{
			ParentThreadID: sp.ThreadID,
			Title:          "Async subagent",
			Task:           "CHILD:" + task,
			Provider:       p.name,
			Model:          mockModelID,
			CWD:            sp.CWD,
		})
		if err != nil {
			return sessionID, out.String(), nil, err
		}
		if err := stream("Dispatched ", status.TaskID, "; ending turn."); err != nil {
			return sessionID, out.String(), nil, err
		}
		return sessionID, out.String(), nil, nil

	case strings.HasPrefix(prompt, "CHILD:"):
		task := strings.TrimSpace(strings.TrimPrefix(prompt, "CHILD:"))
		if err := stream("Child ", "handled: ", task); err != nil {
			return sessionID, out.String(), nil, err
		}
		return sessionID, out.String(), nil, nil

	default:
		if err := stream("Echo: ", prompt); err != nil {
			return sessionID, out.String(), nil, err
		}
		return sessionID, out.String(), nil, nil
	}
}

// userPrompt drops the server's <context_handoff> prefix (sent when a provider
// session missed earlier turns, e.g. after a cancel) so triggers and echoes
// only see what the user typed.
func userPrompt(raw string) string {
	const closeTag = "</context_handoff>"
	if i := strings.LastIndex(raw, closeTag); i >= 0 {
		raw = raw[i+len(closeTag):]
	}
	return strings.TrimSpace(raw)
}

func main() {
	if err := run(); err != nil {
		log.Fatalf("e2e-server: %v", err)
	}
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:0", "listen address")
	dbPath := flag.String("db", "", "SQLite database path (required)")
	projectRoot := flag.String("project-root", "", "directory scanned for projects (defaults to the db directory)")
	extraProvider := flag.String("extra-provider", "", "register a second scripted provider under this name (e.g. codex) for provider-switch specs")
	flag.Parse()
	if *dbPath == "" {
		return errors.New("-db is required")
	}
	dataDir := filepath.Dir(*dbPath)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	if *projectRoot == "" {
		*projectRoot = dataDir
	}

	logger := log.New(os.Stderr, "e2e-server: ", log.LstdFlags)
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	// Mirror cmd/server: a killed daemon must not leave threads running.
	if n, err := st.ResetRunningThreads(); err != nil {
		logger.Printf("reset running threads: %v", err)
	} else if n > 0 {
		logger.Printf("reset %d running thread(s)", n)
	}

	mock := &scriptedProvider{name: store.ProviderOpenCode}
	providers := map[string]provider.Provider{store.ProviderOpenCode: mock}
	var extra *scriptedProvider
	if name := strings.TrimSpace(*extraProvider); name != "" && name != store.ProviderOpenCode {
		extra = &scriptedProvider{name: name}
		providers[name] = extra
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	base := "http://" + ln.Addr().String()

	api := httpapi.New(httpapi.Config{
		Store:          st,
		Providers:      providers,
		MCPBaseURL:     base,
		ListenAddr:     ln.Addr().String(),
		WorktreeRoot:   filepath.Join(dataDir, "worktrees"),
		ProjectRoots:   []string{*projectRoot},
		AttachmentsDir: filepath.Join(dataDir, "attachments"),
		PickFolder: func(context.Context) (string, bool, error) {
			return *projectRoot, false, nil
		},
		OpenTarget: func(context.Context, string, int) error { return nil },
		Logger:     logger,
	})
	mock.delegator.Store(&delegatorBox{d: api})
	if extra != nil {
		extra.delegator.Store(&delegatorBox{d: api})
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/e2e/release" && r.Method == http.MethodPost {
			key := strings.TrimSpace(r.URL.Query().Get("key"))
			mock.releaseHold(key)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		api.ServeHTTP(w, r)
	})

	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	var once sync.Once
	go func() { serveErr <- server.Serve(ln) }()
	// The spawning test reads this line to learn the bound address.
	fmt.Printf("E2E_LISTENING %s\n", base)

	shutdown := func() {
		once.Do(func() {
			api.Close()
			sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := server.Shutdown(sctx); err != nil {
				_ = server.Close()
			}
		})
	}
	select {
	case <-ctx.Done():
		shutdown()
		return nil
	case err := <-serveErr:
		shutdown()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
