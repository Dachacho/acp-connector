package provider

import (
	"bytes"
	"encoding/json"
	"strings"
)

type acpTurn struct {
	// provider names the ACP instance ("acp", "claude") on usage events.
	provider    string
	threadID    string
	model       string
	emit        func(StreamEvent)
	builder     strings.Builder
	summaries   []string
	toolNames   map[string]string
	toolSummary map[string]string
	toolStarted map[string]bool
	activeTools map[string]struct{}
	contextUsed int64
	contextSize int64
	// costSeen is the cumulative session cost already accounted for, so a
	// usage_update's running total becomes a per-turn delta (turnCost),
	// reported once on the turn's final usage event.
	costSeen float64
	turnCost float64
	// nativeSubagents tracks invoke_subagent children so their prefixed tool
	// calls can be grouped and every one is finalized when the turn ends.
	nativeSubagents map[string]*nativeSubagent
	// invokes keeps the invoke_subagent arguments by parent tool-call id: the
	// completion update may omit the args that carried Role/TypeName/Prompt.
	invokes map[string]*nativeSubagentInvoke
}

// nativeSubagent is one ACP-native subagent observed on the parent session.
type nativeSubagent struct {
	title   string
	status  string
	summary string
}

// nativeSubagentInvoke is the start payload of one invoke_subagent tool call.
type nativeSubagentInvoke struct {
	role     string
	typeName string
	prompt   string
}

// newACPTurn returns an empty turn. Every map is allocated lazily: most turns
// are text-only and never touch tool or subagent state.
func newACPTurn(threadID, model string, emit func(StreamEvent)) *acpTurn {
	return &acpTurn{
		provider: "acp",
		threadID: threadID,
		model:    model,
		emit:     emit,
	}
}

// ensureToolMaps allocates the tool bookkeeping maps on the first tool
// update. Reads from the nil maps before then are safe.
func (t *acpTurn) ensureToolMaps() {
	if t.toolNames == nil {
		t.toolNames = make(map[string]string)
		t.toolSummary = make(map[string]string)
		t.toolStarted = make(map[string]bool)
		t.activeTools = make(map[string]struct{})
	}
}

func (t *acpTurn) hasActiveTools() bool { return len(t.activeTools) > 0 }

// isACPToolTerminal reports whether an ACP tool-call status ends the call.
func isACPToolTerminal(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "failed", "cancelled", "canceled", "error":
		return true
	}
	return false
}

func (t *acpTurn) text() string { return t.builder.String() }

type acpUpdatePayload struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       acpContent      `json:"content"`
	RawOutput     json.RawMessage `json:"rawOutput"`
	ToolCallID    string          `json:"toolCallId"`
	Name          string          `json:"name"`
	Title         string          `json:"title"`
	Status        string          `json:"status"`
	Args          map[string]any  `json:"args"`
	// RawInput carries the tool arguments on claude-agent-acp updates; they
	// arrive on a tool_call_update after a placeholder tool_call.
	RawInput map[string]any `json:"rawInput"`
	Used     int64          `json:"used"`
	Size     int64          `json:"size"`
	Cost     *struct {
		Amount   float64 `json:"amount"`
		Currency string  `json:"currency"`
	} `json:"cost"`
}

// acpContent is an update's `content`: a single ContentBlock object on
// message/thought chunks, an array of tool-call content on tool updates.
// Decoding it in place avoids copying a chunk's content into a RawMessage and
// parsing it a second time on the hottest path (one text delta per token).
type acpContent struct {
	// text is the `text` of an object content block.
	text string
	// raw is any non-object content (tool-call arrays), kept for
	// acpToolOutputText.
	raw json.RawMessage
}

func (c *acpContent) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	if data[0] == '{' {
		var block struct {
			Text string `json:"text"`
		}
		// Like the former second-pass decode, a malformed block is just
		// textless; it never fails the enclosing update.
		if json.Unmarshal(data, &block) == nil {
			c.text = block.Text
		}
		return nil
	}
	c.raw = append(c.raw[:0], data...)
	return nil
}

// apply decodes one raw session/update `update` object and folds it in.
func (t *acpTurn) apply(raw json.RawMessage) {
	var u acpUpdatePayload
	if err := json.Unmarshal(raw, &u); err != nil {
		return
	}
	t.applyUpdate(&u)
}

// applyEnvelope folds in one brokered update, reusing the payload the reader
// already decoded when there is one.
func (t *acpTurn) applyEnvelope(env acpEnvelope) {
	if env.payload != nil {
		t.applyUpdate(env.payload)
		return
	}
	t.apply(env.update)
}

// applyUpdate folds in one decoded update. p may be shared with other
// subscribers and is treated as read-only.
func (t *acpTurn) applyUpdate(p *acpUpdatePayload) {
	switch p.SessionUpdate {
	case "agent_message_chunk":
		text := p.Content.text
		if text == "" {
			return
		}
		t.builder.WriteString(text)
		t.emit(StreamEvent{Type: EventTextDelta, ThreadID: t.threadID, Text: text})
	case "agent_thought_chunk":
		text := p.Content.text
		if text == "" {
			return
		}
		t.emit(StreamEvent{Type: EventThought, ThreadID: t.threadID, Text: text})
	case "usage_update":
		u := p
		if u.Used > 0 || u.Size > 0 {
			t.contextUsed = u.Used
			t.contextSize = u.Size
			usage := &UsageInfo{
				Provider:    t.provider,
				Model:       t.model,
				ContextUsed: u.Used,
				ContextSize: u.Size,
			}
			if u.Cost != nil && (u.Cost.Currency == "" || u.Cost.Currency == "USD") && u.Cost.Amount > t.costSeen {
				t.turnCost += u.Cost.Amount - t.costSeen
				t.costSeen = u.Cost.Amount
			}
			usage.CostUSD = t.turnCost
			t.emit(StreamEvent{Type: EventUsage, ThreadID: t.threadID, Usage: usage})
		}
	case "tool_call":
		t.handleToolUpdate(*p, true)
	case "tool_call_update":
		t.handleToolUpdate(*p, false)
	}
}

// handleToolUpdate routes one tool_call/tool_call_update. ACP-native
// subagents report their child tools on the parent session with a
// `<subagent-uuid>:<call-id>` id: those never enter the parent's flat tool
// list. invoke_subagent itself is represented by the subagent card instead of
// a parent tool row.
func (t *acpTurn) handleToolUpdate(u acpUpdatePayload, initial bool) {
	t.ensureToolMaps()
	u.Name = acpToolName(u.Name)
	id := strings.TrimSpace(u.ToolCallID)
	name := strings.TrimSpace(u.Name)
	if id != "" && name != "" {
		t.toolNames[id] = name
	}
	if name == "" {
		name = t.toolNames[id]
	}
	if name == "" {
		name = "tool"
	}

	if subID, callID, ok := t.splitNativeSubagentToolID(id); ok {
		t.handleNativeSubagentTool(u, subID, callID, name)
		return
	}
	if isInvokeSubagentTool(name) {
		t.handleInvokeSubagent(u)
		return
	}

	terminal := isACPToolTerminal(u.Status)
	if initial || (!terminal && !t.toolStarted[id]) {
		t.startTool(u)
	} else if !terminal && id != "" {
		// Claude opens a tool with a placeholder title ("Terminal",
		// "Preparing file…") and sends the real arguments later: refresh the
		// running row once a better label exists.
		if summary := acpToolLabel(u); summary != "" && summary != t.toolSummary[id] && !isPlaceholderTitle(summary) {
			t.toolSummary[id] = summary
			t.emit(StreamEvent{Type: EventToolStart, ThreadID: t.threadID, ToolID: u.ToolCallID, ToolName: name, Summary: summary})
		}
	}
	if terminal {
		t.finishTool(u)
		if isManageSubagentsTool(name) {
			t.handleManageSubagents(u)
		}
	}
}

func (t *acpTurn) startTool(u acpUpdatePayload) {
	id := strings.TrimSpace(u.ToolCallID)
	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = t.toolNames[id]
	}
	if name == "" {
		name = "tool"
	}
	summary := acpToolLabel(u)
	if id != "" {
		t.toolNames[id] = name
		t.toolSummary[id] = summary
		t.toolStarted[id] = true
		t.activeTools[id] = struct{}{}
	}
	t.emit(StreamEvent{
		Type:     EventToolStart,
		ThreadID: t.threadID,
		ToolID:   u.ToolCallID,
		ToolName: name,
		Summary:  summary,
	})
}

func (t *acpTurn) finishTool(u acpUpdatePayload) {
	id := strings.TrimSpace(u.ToolCallID)
	delete(t.activeTools, id)
	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = t.toolNames[id]
	}
	if name == "" {
		name = "tool"
	}
	// Claude reports results in rawOutput rather than content.
	output := acpToolOutput(u)
	emitSummary := truncateLine(output, 200)
	if emitSummary == "" {
		emitSummary = truncateLine(u.Title, 200)
	}
	t.emit(StreamEvent{
		Type:     EventToolEnd,
		ThreadID: t.threadID,
		ToolID:   u.ToolCallID,
		ToolName: name,
		Status:   u.Status,
		Summary:  emitSummary,
	})

	line := toolCompletionLine(t.toolSummary[id], output)
	t.summaries = append(t.summaries, truncate(name+": "+line, 200))
}

func acpToolOutputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var parts []struct {
		Type    string `json:"type"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	for _, part := range parts {
		if part.Content.Text != "" {
			return part.Content.Text
		}
	}
	return ""
}

// acpToolOutput prefers the normalized content block and falls back to
// rawOutput, which some tools use for their structured result.
func acpToolOutput(u acpUpdatePayload) string {
	if text := acpToolOutputText(u.Content.raw); text != "" {
		return text
	}
	if len(u.RawOutput) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(u.RawOutput, &text); err == nil {
		return text
	}
	return string(u.RawOutput)
}

// acpToolLabel is the one-line description of a tool call: its arguments
// (Antigravity `args`, Claude `rawInput`), else its title.
func acpToolLabel(u acpUpdatePayload) string {
	if summary := summarizeToolArgs(u.Args, acpToolArgKeys...); summary != "" {
		return summary
	}
	if summary := summarizeToolArgs(u.RawInput, acpToolArgKeys...); summary != "" {
		return summary
	}
	return truncateLine(u.Title, 160)
}

// isPlaceholderTitle reports a title Claude shows before arguments stream in.
func isPlaceholderTitle(title string) bool {
	return title == "Terminal" || strings.HasSuffix(title, "…") || strings.HasSuffix(title, "...")
}

// acpToolName shortens Claude's MCP tool names ("mcp__acp-connector__
// delegate_task") to the tool itself, matching how Antigravity names them.
func acpToolName(name string) string {
	name = strings.TrimSpace(name)
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		if _, tool, ok := strings.Cut(rest, "__"); ok && tool != "" {
			return tool
		}
	}
	return name
}

var acpToolArgKeys = []string{
	"toolSummary", "CommandLine", "command", "cmd",
	"Path", "path", "filePath", "file_path",
	"Target", "target", "pattern", "Pattern",
	"query", "Query", "url", "Url", "URL",
	"Directory", "directory", "Prompt", "prompt",
	"Description", "description",
}
