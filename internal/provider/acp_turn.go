package provider

import (
	"encoding/json"
	"strings"
)

type acpTurn struct {
	threadID    string
	model       string
	emit        func(StreamEvent)
	builder     strings.Builder
	summaries   []string
	toolNames   map[string]string
	toolSummary map[string]string
	toolStarted map[string]bool
	contextUsed int64
	contextSize int64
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

func newACPTurn(threadID, model string, emit func(StreamEvent)) *acpTurn {
	return &acpTurn{
		threadID:        threadID,
		model:           model,
		emit:            emit,
		toolNames:       make(map[string]string),
		toolSummary:     make(map[string]string),
		toolStarted:     make(map[string]bool),
		nativeSubagents: make(map[string]*nativeSubagent),
		invokes:         make(map[string]*nativeSubagentInvoke),
	}
}

func (t *acpTurn) text() string { return t.builder.String() }

type acpUpdatePayload struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content"`
	RawOutput     json.RawMessage `json:"rawOutput"`
	ToolCallID    string          `json:"toolCallId"`
	Name          string          `json:"name"`
	Title         string          `json:"title"`
	Status        string          `json:"status"`
	Args          map[string]any  `json:"args"`
	Used          int64           `json:"used"`
	Size          int64           `json:"size"`
}

func (t *acpTurn) apply(raw json.RawMessage) {
	var u acpUpdatePayload
	if err := json.Unmarshal(raw, &u); err != nil {
		return
	}
	switch u.SessionUpdate {
	case "agent_message_chunk":
		text := acpContentText(u.Content)
		if text == "" {
			return
		}
		t.builder.WriteString(text)
		t.emit(StreamEvent{Type: EventTextDelta, ThreadID: t.threadID, Text: text})
	case "agent_thought_chunk":
		text := acpContentText(u.Content)
		if text == "" {
			return
		}
		t.emit(StreamEvent{Type: EventThought, ThreadID: t.threadID, Text: text})
	case "usage_update":
		if u.Used > 0 || u.Size > 0 {
			t.contextUsed = u.Used
			t.contextSize = u.Size
			t.emit(StreamEvent{
				Type:     EventUsage,
				ThreadID: t.threadID,
				Usage: &UsageInfo{
					Provider:    "acp",
					Model:       t.model,
					ContextUsed: u.Used,
					ContextSize: u.Size,
				},
			})
		}
	case "tool_call":
		t.handleToolUpdate(u, true)
	case "tool_call_update":
		t.handleToolUpdate(u, false)
	}
}

// handleToolUpdate routes one tool_call/tool_call_update. ACP-native
// subagents report their child tools on the parent session with a
// `<subagent-uuid>:<call-id>` id: those never enter the parent's flat tool
// list. invoke_subagent itself is represented by the subagent card instead of
// a parent tool row.
func (t *acpTurn) handleToolUpdate(u acpUpdatePayload, initial bool) {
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

	terminal := u.Status == "completed" || u.Status == "failed"
	if initial || (!terminal && !t.toolStarted[id]) {
		t.startTool(u)
	}
	if terminal {
		t.finishTool(u)
		if isManageSubagentsTool(name) {
			t.handleManageSubagents(u)
		}
	}
}

func (t *acpTurn) startTool(u acpUpdatePayload) {
	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = "tool"
	}
	summary := acpArgsSummary(u.Args)
	if summary == "" {
		summary = truncate(oneLine(u.Title), 160)
	}
	if id := strings.TrimSpace(u.ToolCallID); id != "" {
		t.toolNames[id] = name
		t.toolSummary[id] = summary
		t.toolStarted[id] = true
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
	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = t.toolNames[id]
	}
	if name == "" {
		name = "tool"
	}
	output := acpToolOutputText(u.Content)
	emitSummary := truncate(oneLine(output), 200)
	if emitSummary == "" {
		emitSummary = truncate(oneLine(u.Title), 200)
	}
	t.emit(StreamEvent{
		Type:     EventToolEnd,
		ThreadID: t.threadID,
		ToolID:   u.ToolCallID,
		ToolName: name,
		Status:   u.Status,
		Summary:  emitSummary,
	})

	line := t.toolSummary[id]
	if line == "" {
		line = oneLine(output)
	}
	if line == "" {
		line = "no output"
	}
	t.summaries = append(t.summaries, truncate(name+": "+line, 200))
}

func acpContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		return ""
	}
	return content.Text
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
	if text := acpToolOutputText(u.Content); text != "" {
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

func acpArgsSummary(args map[string]any) string {
	for _, key := range []string{
		"toolSummary", "CommandLine", "command", "cmd",
		"Path", "path", "filePath", "file_path",
		"Target", "target", "pattern", "Pattern",
		"query", "Query", "url", "Url", "URL",
		"Directory", "directory", "Prompt", "prompt",
		"Description", "description",
	} {
		if value, ok := args[key].(string); ok && strings.TrimSpace(value) != "" {
			return truncate(oneLine(value), 160)
		}
	}
	return ""
}
