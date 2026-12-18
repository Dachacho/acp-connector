// Command demo records the fixture behind the clickable demo on the site.
//
// It runs the real httpapi server and store against a small throwaway git
// repo, with scripted stand-ins for the four agents, plays a short scenario
// through the HTTP API, and writes every response the web UI asks for (plus
// the live event streams of a few turns) to one JSON file. site/demo/demo.js
// replays that file in the browser, so the demo is the real UI on real
// server output with nothing running behind it.
//
// Dev-only, like e2e/server: never built into the ramen binary.
//
//	go run ./e2e/demo -out site/demo/fixture.json
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Dachacho/ramen/internal/httpapi"
	"github.com/Dachacho/ramen/internal/mcp"
	"github.com/Dachacho/ramen/internal/provider"
	"github.com/Dachacho/ramen/internal/store"
)

// shownRoot replaces the temp directory in every recorded payload.
const shownRoot = "/Users/you/code"

const installLine = "curl -fsSL https://raw.githubusercontent.com/Dachacho/ramen/main/install.sh | sh"

type delegator interface {
	DelegateTask(ctx context.Context, req mcp.DelegateRequest) (mcp.DelegateStatus, error)
}

type step struct {
	tool    string // tool name; empty for a text step
	summary string
	status  string
	text    string
	write   map[string]string // files to write (relative to cwd) when the tool runs
	child   *mcp.DelegateRequest
}

type script struct{ steps []step }

// scripted is a provider.Provider that plays a fixed script per prompt.
type scripted struct {
	name     string
	models   []provider.ModelInfo
	scripts  map[string]script
	fallback func(prompt string) script
	toolTime time.Duration
	d        atomic.Pointer[delegator]
	sessions atomic.Int64
}

func (p *scripted) Name() string { return p.name }
func (p *scripted) Models(context.Context, string) ([]provider.ModelInfo, error) {
	return p.models, nil
}
func (p *scripted) Capabilities() provider.Capabilities {
	return provider.Capabilities{PersistentSessions: true, SupportsMCP: true}
}
func (p *scripted) Cancel(context.Context, string) error { return nil }
func (p *scripted) Close() error                         { return nil }

func (p *scripted) Send(ctx context.Context, sp provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
	sessionID := sp.SessionID
	if sessionID == "" {
		sessionID = fmt.Sprintf("%s-session-%d", p.name, p.sessions.Add(1))
	}
	prompt := sp.Prompt
	if i := strings.LastIndex(prompt, "</context_handoff>"); i >= 0 {
		prompt = prompt[i+len("</context_handoff>"):]
	}
	prompt = strings.TrimSpace(prompt)
	sc, ok := p.scripts[prompt]
	if !ok {
		sc = p.fallback(prompt)
	}
	var out strings.Builder
	var tools []string
	for i, st := range sc.steps {
		if st.tool == "" {
			for _, word := range strings.SplitAfter(st.text, " ") {
				pause(ctx, wordTime)
				emit(provider.StreamEvent{Type: provider.EventTextDelta, ThreadID: sp.ThreadID, Text: word})
				out.WriteString(word)
			}
			continue
		}
		id := fmt.Sprintf("call-%d", i)
		emit(provider.StreamEvent{Type: provider.EventToolStart, ThreadID: sp.ThreadID, ToolID: id, ToolName: st.tool, Status: "running", Summary: st.summary})
		pause(ctx, p.toolTime)
		for rel, body := range st.write {
			path := filepath.Join(sp.CWD, rel)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return sessionID, out.String(), tools, err
			}
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				return sessionID, out.String(), tools, err
			}
		}
		status := firstNonEmpty(st.status, "completed")
		summary := st.summary
		if st.child != nil {
			d := p.d.Load()
			if d == nil {
				return sessionID, out.String(), tools, errors.New("delegation not wired")
			}
			req := *st.child
			req.ParentThreadID = sp.ThreadID
			req.CWD = sp.CWD
			req.Wait = true
			res, err := (*d).DelegateTask(ctx, req)
			if err != nil {
				return sessionID, out.String(), tools, err
			}
			summary = res.Status
		}
		emit(provider.StreamEvent{Type: provider.EventToolEnd, ThreadID: sp.ThreadID, ToolID: id, ToolName: st.tool, Status: status, Summary: summary})
		tools = append(tools, st.tool+": "+st.summary)
	}
	return sessionID, out.String(), tools, nil
}

// Pacing for the recorded scenario, so turns show believable durations.
var (
	wordTime = 25 * time.Millisecond
	toolTime = 1200 * time.Millisecond
)

// pause paces a scripted turn so recorded durations look like real ones.
func pause(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func text(s string) step { return step{text: s} }
func tool(name, summary string) step {
	return step{tool: name, summary: summary}
}
func edit(rel, body string) step {
	return step{tool: "edit", summary: rel, write: map[string]string{rel: body}}
}

// liveReply is what any prompt typed into the demo streams back.
func liveReply(agent string) func(string) script {
	return func(string) script {
		return script{steps: []step{
			tool("read", "main.go"),
			text("this is the demo, so nothing actually runs here. in the real app " + agent +
				" would be working on that in your repo right now, on your own sub.\n\n" +
				"want the real thing?\n\n```sh\n" + installLine + "\n```\n\nthen run `ramen` and click the link it prints."),
		}}
	}
}

const mainGo = `package main

import (
	"flag"
	"fmt"
	"time"
)

func main() {
	minutes := flag.Int("minutes", 3, "how long to steep")
	flag.Parse()
	wait := time.Duration(*minutes) * time.Minute
	fmt.Printf("noodles in %s\n", wait)
	time.Sleep(wait)
	fmt.Println("ready. eat.")
}
`

const mainGoStrong = `package main

import (
	"flag"
	"fmt"
	"time"
)

// steep returns how long the noodles sit; strong adds 30 seconds.
func steep(minutes int, strong bool) time.Duration {
	wait := time.Duration(minutes) * time.Minute
	if strong {
		wait += 30 * time.Second
	}
	return wait
}

func main() {
	minutes := flag.Int("minutes", 3, "how long to steep")
	strong := flag.Bool("strong", false, "steep 30s longer for a stronger broth")
	flag.Parse()
	wait := steep(*minutes, *strong)
	fmt.Printf("noodles in %s\n", wait)
	time.Sleep(wait)
	fmt.Println("ready. eat.")
}
`

const mainTest = `package main

import (
	"testing"
	"time"
)

func TestSteep(t *testing.T) {
	cases := []struct {
		minutes int
		strong  bool
		want    time.Duration
	}{
		{3, false, 3 * time.Minute},
		{3, true, 3*time.Minute + 30*time.Second},
		{4, true, 4*time.Minute + 30*time.Second},
	}
	for _, c := range cases {
		if got := steep(c.minutes, c.strong); got != c.want {
			t.Errorf("steep(%d, %v) = %s, want %s", c.minutes, c.strong, got, c.want)
		}
	}
}
`

const readme = "# noodle-timer\n\na tiny timer for instant noodles.\n\n```sh\nnoodle-timer\n```\n\nevery bowl takes 3 minutes.\n"

const readmeFixed = "# noodle-timer\n\na tiny timer for instant noodles.\n\n```sh\nnoodle-timer              # 3 minutes\nnoodle-timer -minutes 4    # thicker noodles\nnoodle-timer -strong       # +30s for a stronger broth\n```\n"

const progressGo = `package main

import (
	"fmt"
	"strings"
	"time"
)

// progress draws a 20-cell bar for elapsed out of total.
func progress(elapsed, total time.Duration) string {
	cells := int(20 * elapsed / total)
	if cells > 20 {
		cells = 20
	}
	return fmt.Sprintf("[%s%s] %s", strings.Repeat("#", cells), strings.Repeat(".", 20-cells), (total - elapsed).Round(time.Second))
}
`

func providers() map[string]*scripted {
	claude := &scripted{
		name: store.ProviderClaude,
		models: []provider.ModelInfo{
			{Provider: store.ProviderClaude, ID: "opus", Label: "Opus", ReasoningEfforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
			{Provider: store.ProviderClaude, ID: "sonnet", Label: "Sonnet", ReasoningEfforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
			{Provider: store.ProviderClaude, ID: "haiku", Label: "Haiku", ReasoningEfforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
		},
		fallback: liveReply("claude code"),
		scripts: map[string]script{
			"add a --strong flag that steeps 30s longer. keep it tiny and add a test": {steps: []step{
				tool("read", "main.go"),
				text("pulling the math into a `steep` helper so it's testable, then adding the flag.\n\n"),
				edit("main.go", mainGoStrong),
				edit("main_test.go", mainTest),
				tool("bash", "go test ./..."),
				text("done.\n\n- `steep(minutes, strong)` returns the wait, `--strong` adds 30s\n- `main_test.go` covers plain, strong, and a longer strong bowl\n- `go test ./...` passes\n\n```sh\nnoodle-timer -strong\n# noodles in 3m30s\n```"),
			}},
			"fix the readme so it matches the real flags. keep it short": {steps: []step{
				tool("read", "README.md"),
				tool("read", "main.go"),
				edit("README.md", readmeFixed),
				text("readme now lists `-minutes` and `-strong` with one line each, and drops the \"every bowl takes 3 minutes\" line."),
			}},
			"now make it show a progress bar while it waits": {steps: []step{
				tool("read", "main.go"),
				edit("progress.go", progressGo),
				tool("bash", "go build ./..."),
				text("added `progress.go` with a 20-cell bar:\n\n```\n[#########...........] 1m48s\n```\n\nnext step would be redrawing it once a second from `main`. want me to wire that in?"),
			}},
		},
	}
	codex := &scripted{
		name: store.ProviderCodex,
		models: []provider.ModelInfo{
			{Provider: store.ProviderCodex, ID: "gpt-6.3-astra", Label: "GPT-6.3 Astra", ReasoningEfforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
		},
		fallback: liveReply("codex"),
		scripts: map[string]script{
			"the readme still says 3 minutes for everything. hand the fix to claude, then check it": {steps: []step{
				tool("read", "README.md"),
				tool("bash", "go run . -h"),
				text("readme is out of date: it doesn't mention `-minutes` or `-strong`. handing it to claude.\n\n"),
				{tool: "delegate_task", summary: "fix the readme", child: &mcp.DelegateRequest{
					Title:    "readme matches the flags",
					Task:     "fix the readme so it matches the real flags. keep it short",
					Provider: store.ProviderClaude,
					Model:    "sonnet#effort=low",
				}},
				tool("read", "README.md"),
				text("checked claude's change: the usage block now matches `go run . -h` exactly, and the wrong \"3 minutes\" line is gone. nothing else touched."),
			}},
		},
	}
	gemini := &scripted{
		name: store.ProviderACP,
		models: []provider.ModelInfo{
			{Provider: store.ProviderACP, ID: "gemini-4-neon-medium", Label: "Gemini 4 Neon (Medium)"},
			{Provider: store.ProviderACP, ID: "gemini-4-neon-high", Label: "Gemini 4 Neon (High)"},
		},
		fallback: liveReply("gemini"),
		scripts: map[string]script{
			"how does this timer work? short version": {steps: []step{
				tool("read", "main.go"),
				text("it's one file:\n\n| step | what happens |\n| --- | --- |\n| flags | `-minutes` (default 3) |\n| wait | `time.Sleep` for that long |\n| done | prints `ready. eat.` |\n\nno goroutines, no config. the only thing missing is feedback while it waits."),
			}},
		},
	}
	opencode := &scripted{
		name: store.ProviderOpenCode,
		models: []provider.ModelInfo{
			{Provider: store.ProviderOpenCode, ID: "opencode-go/muse-ember-1.1-free", Label: "Muse Ember 1.1 (free)"},
		},
		fallback: liveReply("opencode"),
		scripts: map[string]script{
			"what would you name this if it wasn't noodle-timer?": {steps: []step{
				text("a few, shortest first:\n\n1. `slurp`\n2. `brothclock`\n3. `three-minutes` (until `-strong` ruins it)\n\ni'd keep `noodle-timer`. it says what it does."),
			}},
		},
	}
	return map[string]*scripted{
		store.ProviderClaude:   claude,
		store.ProviderCodex:    codex,
		store.ProviderACP:      gemini,
		store.ProviderOpenCode: opencode,
	}
}

type recorder struct {
	base   string
	client *http.Client
	gets   map[string]json.RawMessage
}

func (r *recorder) call(method, path string, body any) (json.RawMessage, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, r.base+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return json.RawMessage("null"), nil
	}
	return json.RawMessage(b), nil
}

func (r *recorder) get(path string) {
	b, err := r.call(http.MethodGet, path, nil)
	if err != nil {
		log.Printf("skip %s: %v", path, err)
		return
	}
	// Keys are stored decoded; the demo shim decodes request paths the same way.
	key, err := url.PathUnescape(path)
	if err != nil {
		key = path
	}
	r.gets[key] = b
}

// turn sends a prompt and returns the thread's stream events up to the turn's
// end, read from the same SSE endpoint the UI subscribes to.
func (r *recorder) turn(threadID string, body map[string]any) ([]json.RawMessage, json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/api/threads/"+threadID+"/events", nil)
	if err != nil {
		return nil, nil, err
	}
	res, err := r.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<22)
	// Wait for the connected frame so no event of the turn is missed.
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			break
		}
	}
	sent, err := r.call(http.MethodPost, "/api/threads/"+threadID+"/messages", body)
	if err != nil {
		return nil, nil, err
	}
	var events []json.RawMessage
	for sc.Scan() {
		line := sc.Text()
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		events = append(events, json.RawMessage(data))
		var ev struct{ Type string }
		_ = json.Unmarshal([]byte(data), &ev)
		if ev.Type == string(provider.EventDone) || ev.Type == string(provider.EventError) {
			return events, sent, nil
		}
	}
	return events, sent, fmt.Errorf("stream for %s ended early: %v", threadID, sc.Err())
}

type liveTurn struct {
	Sent   json.RawMessage   `json:"sent"`
	Events []json.RawMessage `json:"events"`
	// Detail is the thread after the turn, for the messages it persisted.
	Detail json.RawMessage `json:"detail"`
}

type fixture struct {
	Root string `json:"root"`
	// Open is the thread shown when the demo loads.
	Open string                     `json:"open"`
	Gets map[string]json.RawMessage `json:"gets"`
	// Live holds one recorded reply per agent, replayed for anything typed.
	Live map[string]liveTurn `json:"live"`
}

func git(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=you", "GIT_AUTHOR_EMAIL=you@example.com",
		"GIT_COMMITTER_NAME=you", "GIT_COMMITTER_EMAIL=you@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %v: %v: %s", args, err, out)
	}
	return nil
}

func main() {
	out := flag.String("out", "site/demo/fixture.json", "where to write the fixture")
	fast := flag.Bool("fast", false, "skip the pacing that gives turns believable durations (tests)")
	flag.Parse()
	if *fast {
		wordTime, toolTime = 0, 0
	}
	if err := run(*out); err != nil {
		log.Fatal(err)
	}
}

func run(out string) error {
	tmp, err := os.MkdirTemp("", "ramen-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	tmp, _ = filepath.EvalSymlinks(tmp)
	// A throwaway HOME keeps the recorder's machine out of the fixture (slash
	// commands, agent settings). Mobile status is written by hand below.
	if err := os.Setenv("HOME", tmp); err != nil {
		return err
	}
	code := filepath.Join(tmp, "code")
	repo := filepath.Join(code, "noodle-timer")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		return err
	}
	for name, body := range map[string]string{"main.go": mainGo, "README.md": readme, "go.mod": "module noodle-timer\n\ngo 1.27\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	if err := git(repo, "init", "-q", "-b", "main"); err != nil {
		return err
	}
	if err := git(repo, "add", "."); err != nil {
		return err
	}
	if err := git(repo, "commit", "-q", "-m", "noodle timer"); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Join(tmp, "data"), 0o755); err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(tmp, "data", "state.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	scripts := providers()
	provs := map[string]provider.Provider{}
	for name, p := range scripts {
		p.toolTime = toolTime
		provs[name] = p
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	base := "http://" + ln.Addr().String()
	logger := log.New(os.Stderr, "demo: ", 0)
	api := httpapi.New(httpapi.Config{
		Store:          st,
		Providers:      provs,
		MCPBaseURL:     base,
		ListenAddr:     ln.Addr().String(),
		WorktreeRoot:   filepath.Join(code, ".worktrees"),
		ProjectRoots:   []string{code},
		AttachmentsDir: filepath.Join(tmp, "data", "attachments"),
		PickFolder:     func(context.Context) (string, bool, error) { return repo, false, nil },
		OpenTarget:     func(context.Context, string, int) error { return nil },
		Logger:         logger,
	})
	defer api.Close()
	var d delegator = api
	for _, p := range scripts {
		p.d.Store(&d)
	}
	srv := &http.Server{Handler: api, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	r := &recorder{base: base, client: &http.Client{}, gets: map[string]json.RawMessage{}}
	newThread := func(body map[string]any) (string, error) {
		b, err := r.call(http.MethodPost, "/api/threads", body)
		if err != nil {
			return "", err
		}
		var t struct {
			ID     string `json:"id"`
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		if err := json.Unmarshal(b, &t); err != nil {
			return "", err
		}
		return firstNonEmpty(t.ID, t.Thread.ID), nil
	}
	send := func(id, content string, extra map[string]any) error {
		body := map[string]any{"content": content}
		for k, v := range extra {
			body[k] = v
		}
		_, _, err := r.turn(id, body)
		return err
	}

	// Oldest first: the sidebar shows the newest on top.
	naming, err := newThread(map[string]any{"cwd": repo, "title": "what to call it", "activeProvider": store.ProviderOpenCode, "activeModel": "opencode-go/muse-ember-1.1-free"})
	if err != nil {
		return err
	}
	if err := send(naming, "what would you name this if it wasn't noodle-timer?", nil); err != nil {
		return err
	}
	explain, err := newThread(map[string]any{"cwd": repo, "title": "how the timer works", "activeProvider": store.ProviderACP, "activeModel": "gemini-4-neon-medium"})
	if err != nil {
		return err
	}
	if err := send(explain, "how does this timer work? short version", nil); err != nil {
		return err
	}
	// Same thread, switched to claude halfway through.
	if err := send(explain, "now make it show a progress bar while it waits", map[string]any{"provider": store.ProviderClaude, "model": "haiku#effort=medium"}); err != nil {
		return err
	}
	readmeThread, err := newThread(map[string]any{"cwd": repo, "title": "readme vs the real flags", "activeProvider": store.ProviderCodex, "activeModel": "gpt-6.3-astra#effort=medium"})
	if err != nil {
		return err
	}
	if err := send(readmeThread, "the readme still says 3 minutes for everything. hand the fix to claude, then check it", nil); err != nil {
		return err
	}
	strong, err := newThread(map[string]any{"cwd": repo, "title": "--strong flag", "activeProvider": store.ProviderClaude, "activeModel": "opus#effort=medium", "createWorktree": true, "branch": "strong-broth"})
	if err != nil {
		return err
	}
	if err := send(strong, "add a --strong flag that steeps 30s longer. keep it tiny and add a test", nil); err != nil {
		return err
	}

	for _, p := range []string{"/api/health", "/api/prefs", "/api/models", "/api/projects", "/api/threads", "/api/usage"} {
		r.get(p)
	}
	var list struct {
		Threads []struct {
			ID  string `json:"id"`
			CWD string `json:"cwd"`
		} `json:"threads"`
	}
	if err := json.Unmarshal(r.gets["/api/threads"], &list); err != nil {
		return err
	}
	r.gets["/api/mobile/status"] = json.RawMessage(`{"enabled":false,"mode":"off","tailscale":{"installed":false,"running":false},"lan":{"available":false},"pairing":null}`)
	// Delegated children are not in the list; pull them from each parent.
	for _, t := range list.Threads {
		b, err := r.call(http.MethodGet, "/api/threads/"+t.ID, nil)
		if err != nil {
			return err
		}
		var detail struct {
			Children []struct {
				ID  string `json:"id"`
				CWD string `json:"cwd"`
			} `json:"children"`
		}
		if err := json.Unmarshal(b, &detail); err != nil {
			return err
		}
		list.Threads = append(list.Threads, detail.Children...)
	}
	cwds := map[string]bool{}
	for _, t := range list.Threads {
		id := t.ID
		cwds[t.CWD] = true
		for _, p := range []string{"", "/queue", "/checkpoint", "/diff?view=summary", "/diff?view=files", "/git/status"} {
			r.get("/api/threads/" + id + p)
		}
		for _, prov := range []string{store.ProviderClaude, store.ProviderCodex, store.ProviderACP, store.ProviderOpenCode} {
			r.get("/api/threads/" + id + "/handoff?provider=" + prov)
		}
	}
	for cwd := range cwds {
		r.get("/api/commands?cwd=" + url.QueryEscape(cwd))
	}

	// One live reply per agent, on scratch threads that are then deleted.
	live := map[string]liveTurn{}
	for _, p := range scripts {
		p.toolTime = 0
	}
	for _, prov := range []string{store.ProviderClaude, store.ProviderCodex, store.ProviderACP, store.ProviderOpenCode} {
		model := scripts[prov].models[0].ID
		id, err := newThread(map[string]any{"cwd": repo, "activeProvider": prov, "activeModel": model})
		if err != nil {
			return err
		}
		events, sent, err := r.turn(id, map[string]any{"content": "LIVE_PROMPT"})
		if err != nil {
			return err
		}
		detail, err := r.call(http.MethodGet, "/api/threads/"+id, nil)
		if err != nil {
			return err
		}
		live[prov] = liveTurn{Sent: sent, Events: events, Detail: detail}
		if _, err := r.call(http.MethodDelete, "/api/threads/"+id, nil); err != nil {
			return err
		}
	}

	f := fixture{Root: shownRoot, Open: readmeThread, Gets: r.gets, Live: live}
	b, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return err
	}
	// Hide the temp directory behind a normal-looking home path.
	b = bytes.ReplaceAll(b, []byte(code), []byte(shownRoot))
	b = bytes.ReplaceAll(b, []byte(tmp), []byte("/Users/you"))
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
		return err
	}
	keys := make([]string, 0, len(r.gets))
	for k := range r.gets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	log.Printf("wrote %s: %d responses, %d live replies", out, len(keys), len(live))
	return nil
}
