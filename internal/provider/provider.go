package provider

import "context"

type EventType string

const (
	EventTextDelta EventType = "text_delta"
	EventThought   EventType = "thought_delta"
	EventToolStart EventType = "tool_start"
	EventToolEnd   EventType = "tool_end"
	EventSubagent  EventType = "subagent_update"
	EventDone      EventType = "done"
	EventError     EventType = "error"
)

type StreamEvent struct {
	Type     EventType `json:"type"`
	ThreadID string    `json:"threadId"`
	Text     string    `json:"text,omitempty"`
	ToolID   string    `json:"toolId,omitempty"`
	ToolName string    `json:"toolName,omitempty"`
	Status   string    `json:"status,omitempty"`
	Summary  string    `json:"summary,omitempty"`
	Error    string    `json:"error,omitempty"`
	// ChildThreadID names the delegated thread a subagent_update describes.
	// ToolID stays populated (with the task id) so older clients keep working.
	ChildThreadID string `json:"childThreadId,omitempty"`
}

type ModelInfo struct {
	Provider string `json:"provider"` // "opencode" | "acp"
	ID       string `json:"id"`
	Label    string `json:"label"`
}

type SendParams struct {
	ThreadID  string
	SessionID string // empty => create new provider session
	CWD       string
	Model     string
	Prompt    string
	MCPURL    string // optional HTTP MCP endpoint for ACP delegation
}

type Provider interface {
	Name() string
	Models(ctx context.Context, cwd string) ([]ModelInfo, error)
	Send(ctx context.Context, p SendParams, emit func(StreamEvent)) (sessionID string, finalText string, toolSummaries []string, err error)
	Cancel(ctx context.Context, sessionID string) error
	Close() error
}
