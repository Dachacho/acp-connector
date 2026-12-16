package provider

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
)

// ImageAttachment points at one image on disk. Adapters read the bytes only
// while building the outbound request, so base64 never sits in process memory
// between the HTTP handler and the provider call.
type ImageAttachment struct {
	Name     string
	MimeType string
	Path     string
}

// AttachmentMeta is the lightweight attachment shape echoed to the UI on
// queued prompts, live user messages, and thread snapshots.
type AttachmentMeta struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
	URL      string `json:"url,omitempty"`
	// RelPath is server-internal so a queued prompt can be dispatched later
	// without re-uploading or holding image bytes in RAM.
	RelPath string `json:"-"`
}

// attachmentDataURL encodes one on-disk image as an OpenCode data URI.
func attachmentDataURL(att ImageAttachment) (string, error) {
	data, err := attachmentBase64(att)
	if err != nil {
		return "", err
	}
	return "data:" + att.MimeType + ";base64," + data, nil
}

// attachmentBase64 encodes one on-disk image as raw base64 (ACP's wire shape).
func attachmentBase64(att ImageAttachment) (string, error) {
	data, err := os.ReadFile(att.Path)
	if err != nil {
		return "", fmt.Errorf("attachment %q: %w", att.Name, err)
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

type EventType string

const (
	EventTextDelta EventType = "text_delta"
	EventThought   EventType = "thought_delta"
	EventToolStart EventType = "tool_start"
	EventToolEnd   EventType = "tool_end"
	EventSubagent  EventType = "subagent_update"
	// EventChildSession announces an OpenCode child session (a subagent) on
	// its parent's stream. The orchestrator mirrors it as a delegated thread.
	EventChildSession EventType = "child_session"
	EventDone         EventType = "done"
	EventError        EventType = "error"
	// EventSnapshotRequired tells a reconnecting client that the replay ring
	// evicted the events after its Last-Event-ID, so it must re-read the thread
	// snapshot (GET /api/threads/{id}) instead of replaying the stream.
	EventSnapshotRequired EventType = "snapshot_required"
	// EventThreadUpdated announces a server-side thread mutation (auto title).
	EventThreadUpdated EventType = "thread_updated"
	// EventUsage streams live context window and turn token/cost telemetry.
	EventUsage EventType = "usage_update"
	// EventQuestion asks the user to answer one or more interactive questions.
	EventQuestion EventType = "question"
	// EventQuestionResolved clears an answered or cancelled question prompt.
	EventQuestionResolved EventType = "question_resolved"
	// EventQueueUpdated announces the per-thread prompt queue changed.
	EventQueueUpdated EventType = "queue_updated"
	// EventUserMessage announces a user prompt that was dispatched server-side
	// (a queued item or a send-now turn), so every open tab can append the
	// bubble without a reload. Text carries the prompt, ToolID the message id.
	EventUserMessage EventType = "user_message"
)

// SubagentToolUpdate is one native ACP subagent tool call surfaced inside its
// parent turn. The ACP wire prefixes these ids with the subagent UUID, so the
// UI needs the call-local id to group and update them without leaking the
// prefixed call into the parent's flat tool list.
type SubagentToolUpdate struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Summary string `json:"summary,omitempty"`
}

// QueuedPrompt is one follow-up prompt waiting behind an active turn.
type QueuedPrompt struct {
	ModelMentions []ModelMention   `json:"modelMentions,omitempty"`
	ID            string           `json:"id"`
	Content       string           `json:"content"`
	Provider      string           `json:"provider,omitempty"`
	Model         string           `json:"model,omitempty"`
	CreatedAt     int64            `json:"createdAt"`
	Attachments   []AttachmentMeta `json:"attachments,omitempty"`
}

// QueueState is the full queue snapshot published on queue_updated. The
// pointer field on StreamEvent guarantees Items serializes as [] on a clear,
// so a client can distinguish "empty" from "field omitted".
type QueueState struct {
	Items  []QueuedPrompt `json:"items"`
	Paused bool           `json:"paused"`
}

// UsageInfo carries context window and token/cost telemetry emitted by a
// provider during or at the end of a turn.
type UsageInfo struct {
	Provider          string  `json:"provider,omitempty"`
	Model             string  `json:"model,omitempty"`
	InputTokens       int64   `json:"inputTokens,omitempty"`
	OutputTokens      int64   `json:"outputTokens,omitempty"`
	CachedReadTokens  int64   `json:"cachedReadTokens,omitempty"`
	CachedWriteTokens int64   `json:"cachedWriteTokens,omitempty"`
	ThoughtTokens     int64   `json:"thoughtTokens,omitempty"`
	TotalTokens       int64   `json:"totalTokens,omitempty"`
	ContextUsed       int64   `json:"contextUsed,omitempty"`
	ContextSize       int64   `json:"contextSize,omitempty"`
	CostUSD           float64 `json:"costUsd,omitempty"`
	Final             bool    `json:"final,omitempty"`
}

// CommandInfo describes a slash command or skill advertised by a provider or
// discovered in the workspace.
type CommandInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind,omitempty"`   // native | acp | command | skill
	Source      string `json:"source,omitempty"` // ui | acp | project | user
	Path        string `json:"path,omitempty"`
}

// TierInfo captures subscription tier metadata reported by ACP (e.g. Google AI Pro).
type TierInfo struct {
	Name       string `json:"name,omitempty"`
	ID         string `json:"id,omitempty"`
	UpgradeURI string `json:"upgradeUri,omitempty"`
}

// QuotaWindow is one subscription usage window (rolling, weekly, monthly, ...).
type QuotaWindow struct {
	Label            string  `json:"label"`
	UsedPercent      float64 `json:"usedPercent"`
	RemainingPercent float64 `json:"remainingPercent"`
	Limited          bool    `json:"limited,omitempty"`
	ResetsAt         int64   `json:"resetsAt,omitempty"`
}

// QuotaBudget is one dollar-denominated budget reported by a provider.
type QuotaBudget struct {
	ID       string  `json:"id,omitempty"`
	LimitUSD float64 `json:"limitUsd"`
	SpentUSD float64 `json:"spentUsd"`
	ResetsAt int64   `json:"resetsAt,omitempty"`
}

// QuotaInfo is a provider's subscription quota snapshot. Source is "live" when
// the numbers come from a provider endpoint and "tier" when only the observed
// subscription tier is known.
type QuotaInfo struct {
	Provider  string        `json:"provider"`
	Plan      string        `json:"plan,omitempty"`
	Source    string        `json:"source,omitempty"`
	UsageURL  string        `json:"usageUrl,omitempty"`
	Windows   []QuotaWindow `json:"windows,omitempty"`
	Budgets   []QuotaBudget `json:"budgets,omitempty"`
	FetchedAt int64         `json:"fetchedAt,omitempty"`
}

// QuotaProvider is an optional Provider capability: it reports subscription
// quota without spawning a turn. Providers that do not implement it are simply
// skipped by the usage API.
type QuotaProvider interface {
	Quota(ctx context.Context) (*QuotaInfo, error)
}

// PassiveQuotaProvider is an optional Provider capability: it returns the
// latest already-known in-memory quota snapshot without spawning an idle
// subprocess or issuing a network probe.
type PassiveQuotaProvider interface {
	PassiveQuota() *QuotaInfo
}

// quotaWindowFromPercent normalizes a wire percentage into a QuotaWindow.
func quotaWindowFromPercent(label string, percent float64, limited bool, resetsAt int64) QuotaWindow {
	used := clampPercent(percent)
	return QuotaWindow{
		Label:            label,
		UsedPercent:      used,
		RemainingPercent: 100 - used,
		Limited:          limited,
		ResetsAt:         resetsAt,
	}
}

func clampPercent(percent float64) float64 {
	if percent < 0 {
		return 0
	}
	if percent > 100 {
		return 100
	}
	return percent
}

// cloneQuotaInfo returns a copy whose slices can be mutated by the caller.
func cloneQuotaInfo(q *QuotaInfo) *QuotaInfo {
	if q == nil {
		return nil
	}
	cp := *q
	cp.Windows = append([]QuotaWindow(nil), q.Windows...)
	cp.Budgets = append([]QuotaBudget(nil), q.Budgets...)
	return &cp
}

// QuestionItem is a single multiple-choice question presented to the user.
type QuestionItem struct {
	Question      string   `json:"question"`
	Options       []string `json:"options"`
	IsMultiSelect bool     `json:"isMultiSelect,omitempty"`
}

// PendingQuestion is an interactive question prompt waiting for a user reply.
type PendingQuestion struct {
	ID        string         `json:"id"`
	ThreadID  string         `json:"threadId"`
	Questions []QuestionItem `json:"questions"`
	CreatedAt int64          `json:"createdAt"`
}

// QuestionAnswer is the user's selection for one provider-originated question.
// Question echoes the prompt shown in the UI, Selected holds the option labels
// the user chose, and Other carries a free-form answer.
type QuestionAnswer struct {
	Question string   `json:"question"`
	Selected []string `json:"selected,omitempty"`
	Other    string   `json:"other,omitempty"`
}

// QuestionReply is the UI's response to a provider-originated prompt: either
// one answer per question or an explicit cancellation.
type QuestionReply struct {
	Answers   []QuestionAnswer `json:"answers,omitempty"`
	Cancelled bool             `json:"cancelled,omitempty"`
}

// QuestionResponder is an optional Provider capability: it forwards a user's
// reply for a provider-originated interactive prompt back to the provider.
// Providers that do not implement it keep compiling unchanged.
type QuestionResponder interface {
	AnswerQuestion(ctx context.Context, sessionID, questionID string, reply QuestionReply) error
}

// SessionWatcher is an optional Provider capability: it mirrors an existing
// provider session without prompting it. The orchestrator uses it to present a
// subagent's child session as a delegated thread while the parent turn runs.
type SessionWatcher interface {
	WatchSession(ctx context.Context, sessionID, threadID, model string, emit func(StreamEvent)) (string, []string, error)
}

// SubagentTiming is stamped by the connector in Unix milliseconds.
type SubagentTiming struct {
	StartedAt  int64 `json:"startedAt,omitempty"`
	FinishedAt int64 `json:"finishedAt,omitempty"`
}

type StreamEvent struct {
	SubagentTiming
	Type     EventType `json:"type"`
	ThreadID string    `json:"threadId"`
	// Seq is the per-thread monotonic stream sequence stamped by the hub. It is
	// emitted as the SSE `id:` so clients can resume with Last-Event-ID/after.
	Seq int64 `json:"seq,omitempty"`
	// TurnID identifies the turn that produced the event.
	TurnID string `json:"turnId,omitempty"`
	Text   string `json:"text,omitempty"`
	// Offset is the UTF-16 code-unit length of the turn text before this delta,
	// matching JavaScript's string.length so clients can splice deltas exactly.
	Offset   int    `json:"offset,omitempty"`
	ToolID   string `json:"toolId,omitempty"`
	ToolName string `json:"toolName,omitempty"`
	Status   string `json:"status,omitempty"`
	Summary  string `json:"summary,omitempty"`
	Error    string `json:"error,omitempty"`
	// ChildThreadID names the delegated thread a subagent_update describes.
	// ToolID stays populated (with the task id) so older clients keep working.
	ChildThreadID string `json:"childThreadId,omitempty"`
	// ChildSessionID carries the provider-side session id of a child session
	// on child_session events. It is not a thread id; the orchestrator maps it
	// to the mirrored thread it creates.
	ChildSessionID string `json:"childSessionId,omitempty"`
	// Provider and Model identify a delegated child's target agent on
	// subagent_update events so the UI can render its icon and model label.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Native marks a subagent_update that describes an ACP-native subagent
	// (invoke_subagent) rather than an MCP-delegated child thread.
	Native bool `json:"native,omitempty"`
	// SubagentTool carries one native subagent tool call on subagent_update.
	SubagentTool *SubagentToolUpdate `json:"subagentTool,omitempty"`
	// Usage carries live context and token telemetry on usage_update events.
	Usage *UsageInfo `json:"usage,omitempty"`
	// Question carries the interactive prompt payload on question events.
	Question *PendingQuestion `json:"question,omitempty"`
	// Queue carries the full queue snapshot on queue_updated events. It is a
	// pointer so an empty cleared queue still serializes `items: []`.
	Queue *QueueState `json:"queue,omitempty"`
	// Attachments carries user-message thumbnails on user_message events.
	Attachments []AttachmentMeta `json:"attachments,omitempty"`
}

type ModelInfo struct {
	ReasoningEfforts []string `json:"reasoningEfforts,omitempty"`
	DefaultEffort    string   `json:"defaultEffort,omitempty"`
	Provider         string   `json:"provider"` // "opencode" | "acp" | "codex"
	ID               string   `json:"id"`
	Label            string   `json:"label"`
}

// modelCall is one in-flight model catalog probe shared by concurrent callers.
type modelCall struct {
	done   chan struct{}
	models []ModelInfo
	err    error
}

// cloneModelInfos returns a copy whose nested slices a caller may mutate
// without corrupting a provider's model cache.
func cloneModelInfos(models []ModelInfo) []ModelInfo {
	if models == nil {
		return nil
	}
	out := make([]ModelInfo, len(models))
	copy(out, models)
	for i := range out {
		if len(out[i].ReasoningEfforts) > 0 {
			out[i].ReasoningEfforts = append([]string(nil), out[i].ReasoningEfforts...)
		}
	}
	return out
}

type SendParams struct {
	ThreadID  string
	SessionID string // empty => create new provider session
	CWD       string
	Model     string
	Prompt    string
	MCPURL    string // optional HTTP MCP endpoint for ACP delegation
	// RecoverContext rebuilds the bounded transcript prefix when a saved
	// provider session has vanished. Providers call it lazily, only after a
	// verified missing-session error, so normal turns never pay for the query.
	RecoverContext func() (string, error)
	// Attachments are images read from disk only while building the outbound
	// request.
	Attachments []ImageAttachment
	// Busy reports whether the caller has a long blocking tool call of its
	// own in flight for this turn (for example ask_question). Providers do
	// not treat silence as an idle turn while it returns true.
	Busy func() bool
}

// Capabilities describes optional runtime features a provider supports so the
// orchestrator and delegation layer can route without hardcoding provider names.
type Capabilities struct {
	// SupportsMCP reports whether the provider accepts SendParams.MCPURL.
	SupportsMCP bool
	// PersistentSessions reports whether saved provider session IDs survive
	// a daemon restart. Ephemeral stdio providers set this false so startup
	// clears stale session IDs.
	PersistentSessions bool
	// SupportsImages reports whether SendParams.Attachments can be sent.
	SupportsImages bool
	// SupportsSessionLoad reports whether the provider can reload a saved
	// session ID into a new process (e.g. ACP session/load).
	SupportsSessionLoad bool
	// SupportsSessionClose reports whether the agent can end one session
	// (ACP session/close) without killing the whole process.
	SupportsSessionClose bool
}

// CapableProvider is an optional Provider capability interface. Providers that
// do not implement it fall back to conservative defaults.
type CapableProvider interface {
	Capabilities() Capabilities
}

// CapabilitiesOf returns p's declared capabilities, or conservative defaults
// when p does not implement CapableProvider.
func CapabilitiesOf(p Provider) Capabilities {
	if cp, ok := p.(CapableProvider); ok {
		return cp.Capabilities()
	}
	return Capabilities{}
}

type Provider interface {
	Name() string
	Models(ctx context.Context, cwd string) ([]ModelInfo, error)
	Send(ctx context.Context, p SendParams, emit func(StreamEvent)) (sessionID string, finalText string, toolSummaries []string, err error)
	Cancel(ctx context.Context, sessionID string) error
	Close() error
}

// ModelMention binds a composer token to an exact delegation target.
type ModelMention struct {
	Token    string `json:"token"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Label    string `json:"label"`
}
