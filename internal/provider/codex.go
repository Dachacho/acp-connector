package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Each request owns one app-server process. Codex persists the thread on disk,
// so idle conversations need neither a process nor a connection pool.
type Codex struct{ binary string }

func NewCodex(binary string) *Codex { return &Codex{binary: binary} }

func (*Codex) Name() string { return "codex" }

func (*Codex) Close() error { return nil }

// The orchestrator cancels the Send context before calling Cancel. It works
// even on the first turn, before a session ID is available.
func (*Codex) Cancel(context.Context, string) error { return nil }

type codexRPC struct {
	cmd   *exec.Cmd
	in    io.WriteCloser
	enc   *json.Encoder
	lines *bufio.Scanner
	seq   int
}

type codexFrame struct {
	ID             json.RawMessage
	Method         string
	Params, Result json.RawMessage
	Error          *struct{ Message string }
}

type codexParams map[string]any

func (c *Codex) open(ctx context.Context) (*codexRPC, error) {
	cmd := exec.CommandContext(ctx, c.binary, "app-server", "-c", `model_provider="openai"`)
	// The npm launcher may spawn a native child.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("start Codex: %w", err)
	}
	rpc := &codexRPC{cmd: cmd, in: in, enc: json.NewEncoder(in), lines: bufio.NewScanner(out)}
	rpc.lines.Buffer(make([]byte, 65536), 8<<20)
	if err = rpc.initialize(); err != nil {
		rpc.close()
		return nil, err
	}
	return rpc, nil
}

func (r *codexRPC) close() {
	r.in.Close()
	// Give the server a chance to flush its session on EOF.
	timer := time.AfterFunc(2*time.Second, func() { _ = r.cmd.Cancel() })
	defer timer.Stop()
	_ = r.cmd.Wait()
}

func (r *codexRPC) initialize() error {
	if err := r.call("initialize", codexParams{"clientInfo": codexParams{"name": "acp_connector", "version": "1"}}, nil); err != nil {
		return err
	}
	if err := r.enc.Encode(codexParams{"method": "initialized"}); err != nil {
		return err
	}
	var auth struct{ Account struct{ Type string } }
	if err := r.call("account/read", codexParams{}, &auth); err != nil {
		return err
	}
	if auth.Account.Type != "chatgpt" {
		return errors.New("Codex requires ChatGPT sign-in. Run codex login on the connector host and choose ChatGPT")
	}
	return nil
}

func (r *codexRPC) read() (codexFrame, error) {
	for r.lines.Scan() {
		var f codexFrame
		if err := json.Unmarshal(r.lines.Bytes(), &f); err != nil {
			return f, fmt.Errorf("Codex response: %w", err)
		}
		if f.Method == "" || len(f.ID) == 0 {
			return f, nil
		}
		// Never leave a server request pending or silently grant permissions.
		if err := r.enc.Encode(codexParams{"id": f.ID, "error": codexParams{"code": -32601, "message": "unsupported client request"}}); err != nil {
			return f, err
		}
	}
	if err := r.lines.Err(); err != nil {
		return codexFrame{}, err
	}
	return codexFrame{}, errors.New("Codex app-server closed unexpectedly")
}

func (r *codexRPC) call(method string, params codexParams, dst any) error {
	r.seq++
	if err := r.enc.Encode(codexParams{"id": r.seq, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		f, err := r.read()
		if err != nil {
			return err
		}
		if string(f.ID) != fmt.Sprint(r.seq) {
			continue
		}
		if f.Error != nil {
			return fmt.Errorf("Codex %s: %s", method, f.Error.Message)
		}
		if dst == nil {
			return nil
		}
		return json.Unmarshal(f.Result, dst)
	}
}

func (c *Codex) Models(ctx context.Context, _ string) ([]ModelInfo, error) {
	r, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	defer r.close()
	var models []ModelInfo
	params := codexParams{}
	for {
		var page struct {
			Data []struct {
				Model, DisplayName, DefaultReasoningEffort string
				SupportedReasoningEfforts                  []struct{ ReasoningEffort string }
				Hidden                                     bool
			}
			NextCursor string
		}
		if err := r.call("model/list", params, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			if !m.Hidden && m.Model != "" {
				info := ModelInfo{Provider: c.Name(), ID: m.Model, Label: m.DisplayName, DefaultEffort: m.DefaultReasoningEffort}
				for _, option := range m.SupportedReasoningEfforts {
					if option.ReasoningEffort != "" {
						info.ReasoningEfforts = append(info.ReasoningEfforts, option.ReasoningEffort)
					}
				}
				models = append(models, info)
			}
		}
		if page.NextCursor == "" {
			return models, nil
		}
		params["cursor"] = page.NextCursor
	}
}

func (c *Codex) Send(ctx context.Context, p SendParams, emit func(StreamEvent)) (string, string, []string, error) {
	r, err := c.open(ctx)
	if err != nil {
		return "", "", nil, err
	}
	defer r.close()
	method := "thread/start"
	params := codexParams{"cwd": p.CWD, "sandbox": "workspace-write", "approvalPolicy": "never", "modelProvider": "openai"}
	model, effort, _ := strings.Cut(p.Model, "#effort=")
	if model != "" && model != "default" {
		params["model"] = model
	}
	if p.SessionID != "" {
		method = "thread/resume"
		params["threadId"] = p.SessionID
		params["excludeTurns"] = true
	}
	var session struct{ Thread struct{ ID string } }
	if err = r.call(method, params, &session); err != nil {
		return "", "", nil, err
	}
	id := session.Thread.ID
	if id == "" || p.SessionID != "" && p.SessionID != id {
		return "", "", nil, errors.New("Codex returned an unexpected thread ID")
	}
	input := []codexParams{{"type": "text", "text": p.Prompt}}
	for _, a := range p.Attachments {
		input = append(input, codexParams{"type": "localImage", "path": a.Path})
	}
	var started struct{ Turn struct{ ID string } }
	turn := codexParams{"threadId": id, "input": input}
	if effort != "" {
		turn["effort"] = effort
	}
	if err = r.call("turn/start", turn, &started); err != nil {
		return "", "", nil, err
	}
	if started.Turn.ID == "" {
		return "", "", nil, errors.New("Codex returned no turn ID")
	}
	text, tools, err := r.stream(id, started.Turn.ID, func(e StreamEvent) { e.ThreadID = p.ThreadID; emit(e) })
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return id, text, tools, err
}

type codexTokens struct{ InputTokens, OutputTokens, CachedInputTokens, ReasoningOutputTokens, TotalTokens int64 }

type codexUpdate struct {
	ThreadID, TurnID, Delta, ItemID string
	Item                            struct{ ID, Type, Text, Status, Command, Tool string }
	Turn                            struct {
		ID, Status string
		Error      struct{ Message string }
	}
	TokenUsage struct {
		Last, Total        codexTokens
		ModelContextWindow int64
	}
}

func (r *codexRPC) stream(thread, turn string, emit func(StreamEvent)) (string, []string, error) {
	var text strings.Builder
	var tools []string
	var lastItem string
	var first, total codexTokens
	var window, used int64
	var haveUsage bool
	write := func(id, delta string) {
		if delta == "" {
			return
		}
		if text.Len() > 0 && lastItem != id {
			delta = "\n\n" + delta
		}
		lastItem = id
		text.WriteString(delta)
		emit(StreamEvent{Type: EventTextDelta, Text: delta})
	}
	for {
		f, err := r.read()
		if err != nil {
			return "", nil, err
		}
		switch f.Method {
		case "item/agentMessage/delta", "item/started", "item/completed", "thread/tokenUsage/updated", "turn/completed":
		default:
			continue
		}
		var u codexUpdate
		if err = json.Unmarshal(f.Params, &u); err != nil {
			return "", nil, err
		}
		if u.ThreadID != thread || u.TurnID != "" && u.TurnID != turn {
			continue
		}
		switch f.Method {
		case "item/agentMessage/delta":
			write(u.ItemID, u.Delta)
		case "item/started", "item/completed":
			item := u.Item
			if item.Type == "agentMessage" {
				if f.Method == "item/completed" && lastItem != item.ID {
					write(item.ID, item.Text)
				}
				continue
			}
			var summary string
			switch item.Type {
			case "commandExecution":
				summary = item.Command
			case "fileChange":
				summary = "Edit files"
			case "mcpToolCall":
				summary = item.Tool
			case "webSearch":
				summary = "Web search"
			default:
				continue
			}
			if len(summary) > 500 {
				summary = strings.ToValidUTF8(summary[:500], "") + "…"
			}
			e := StreamEvent{Type: EventToolStart, ToolID: item.ID, ToolName: item.Type, Summary: summary, Status: "running"}
			if f.Method == "item/completed" {
				e.Type = EventToolEnd
				e.Status = item.Status
				if e.Status == "" {
					e.Status = "completed"
				}
				tools = append(tools, summary)
			}
			emit(e)
		case "thread/tokenUsage/updated":
			usage := u.TokenUsage
			if !haveUsage {
				t, l := usage.Total, usage.Last
				first = codexTokens{
					InputTokens:           t.InputTokens - l.InputTokens,
					OutputTokens:          t.OutputTokens - l.OutputTokens,
					CachedInputTokens:     t.CachedInputTokens - l.CachedInputTokens,
					ReasoningOutputTokens: t.ReasoningOutputTokens - l.ReasoningOutputTokens,
					TotalTokens:           t.TotalTokens - l.TotalTokens,
				}
				haveUsage = true
			}
			total = usage.Total
			window = usage.ModelContextWindow
			used = usage.Last.TotalTokens
		case "turn/completed":
			if u.Turn.ID != turn {
				continue
			}
			if u.Turn.Status == "interrupted" {
				return "", nil, context.Canceled
			}
			if u.Turn.Status != "completed" {
				return "", nil, fmt.Errorf("Codex turn %s: %s", u.Turn.Status, u.Turn.Error.Message)
			}
			if haveUsage {
				emit(StreamEvent{Type: EventUsage, Usage: &UsageInfo{
					Provider: "codex", Final: true,
					InputTokens:      total.InputTokens - first.InputTokens,
					OutputTokens:     total.OutputTokens - first.OutputTokens,
					CachedReadTokens: total.CachedInputTokens - first.CachedInputTokens,
					ThoughtTokens:    total.ReasoningOutputTokens - first.ReasoningOutputTokens,
					TotalTokens:      total.TotalTokens - first.TotalTokens,
					ContextUsed:      used, ContextSize: window,
				}})
			}
			return text.String(), tools, nil
		}
	}
}
