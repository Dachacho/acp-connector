package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type openCodeMessage struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Outcome string `json:"outcome"`
	Time    struct {
		Created int64 `json:"created"`
	} `json:"time"`
	Content []openCodeMessagePart `json:"content"`
}

type openCodeMessagePart struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
	State struct {
		Status  string          `json:"status"`
		Input   json.RawMessage `json:"input"`
		Output  json.RawMessage `json:"output"`
		Content json.RawMessage `json:"content"`
	} `json:"state"`
}

// sessionMessages fetches the persisted message list (newest first). It decodes
// straight into the small message shape so the (potentially long) transcript is
// streamed rather than buffered as one RawMessage.
func (o *OpenCodeProvider) sessionMessages(ctx context.Context, sessionID string) ([]openCodeMessage, error) {
	var payload struct {
		Data []openCodeMessage `json:"data"`
	}
	if err := o.request(ctx, http.MethodGet,
		"/api/session/"+url.PathEscape(sessionID)+"/message", nil, &payload); err != nil {
		return nil, err
	}
	return payload.Data, nil
}

// reconcileFinishedTranscript reconstructs a fast-finishing child session's
// assistant text and tool summaries from the persisted message list. The list
// is newest-first, so messages are walked oldest-first to preserve the
// chronological order in which assistant output was produced.
func (o *OpenCodeProvider) reconcileFinishedTranscript(ctx context.Context, sessionID string) (string, []string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	messages, err := o.sessionMessages(reqCtx, sessionID)
	if err != nil {
		return "", nil, err
	}
	outcome := ""
	for _, msg := range messages {
		if msg.Type == "idle" && msg.Outcome != "" {
			outcome = msg.Outcome
			break
		}
	}
	var text strings.Builder
	var summaries []string
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		if msg.Type != "assistant" {
			continue
		}
		for _, part := range msg.Content {
			switch part.Type {
			case "text":
				text.WriteString(part.Text)
			case "tool":
				summaries = append(summaries, openCodePersistedToolSummary(part))
			}
		}
	}
	if outcome == "" {
		outcome = "succeeded"
	}
	return text.String(), summaries, openCodeOutcomeError(outcome)
}

// persistedToolOutput extracts a readable one-line tool result from the
// persisted state, which may be a plain string or a content-part array.
func persistedToolOutput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	if out := firstContentText(raw); out != "" {
		return out
	}
	var obj struct {
		Text    string          `json:"text"`
		Output  json.RawMessage `json:"output"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		if obj.Text != "" {
			return obj.Text
		}
		if text := persistedToolOutput(obj.Output); text != "" {
			return text
		}
		if out := firstContentText(obj.Content); out != "" {
			return out
		}
	}
	return oneLine(string(raw))
}

// openCodePersistedToolSummary renders one persisted tool part the same way
// the live stream does: "name: input-or-output summary".
func openCodePersistedToolSummary(part openCodeMessagePart) string {
	input := part.Input
	if len(input) == 0 {
		input = part.State.Input
	}
	name := openCodeToolName(part.Name, input)
	start := summarizeToolInput(input)
	output := persistedToolOutput(part.State.Output)
	if output == "" {
		output = persistedToolOutput(part.State.Content)
	}
	line := toolCompletionLine(start, oneLine(output))
	return truncate(name+": "+line, 200)
}

// latestIdleMessageID returns the newest persisted idle record, used as the
// baseline a later reconcile must differ from.
func (o *OpenCodeProvider) latestIdleMessageID(ctx context.Context, sessionID string) string {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	messages, err := o.sessionMessages(reqCtx, sessionID)
	if err != nil {
		return ""
	}
	for _, msg := range messages {
		if msg.Type == "idle" && msg.Outcome != "" {
			return msg.ID
		}
	}
	return ""
}

// reconcileOutcome asks the server whether the prompt actually finished while
// the SSE stream was down or silent. A new idle record (or, without a baseline,
// one created after the prompt) is the terminal signal. When no terminal record
// exists, toolActive reports whether the newest assistant record for this
// prompt still has a tool executing, which is live work rather than a wedge.
func (o *OpenCodeProvider) reconcileOutcome(ctx context.Context, sessionID, baselineIdle string, promptedAt int64) (outcome string, toolActive bool, ok bool) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	messages, err := o.sessionMessages(reqCtx, sessionID)
	if err != nil {
		return "", false, false
	}
	for _, msg := range messages {
		if msg.Type != "idle" || msg.Outcome == "" {
			continue
		}
		if baselineIdle != "" {
			if msg.ID == baselineIdle {
				return "", false, false // the previous turn's idle record, not ours
			}
			return msg.Outcome, false, true
		}
		// The baseline lookup failed: require a timestamp after the prompt
		// (with 1s of clock tolerance) so a stale record is not mistaken for
		// this turn.
		if msg.Time.Created >= promptedAt-1000 {
			return msg.Outcome, false, true
		}
		return "", false, false
	}
	return "", runningToolSince(messages, promptedAt), false
}

// runningToolSince reports whether the newest assistant record for this prompt
// still has a tool in flight. Only that record counts: an older turn's crashed
// tool must not keep a new turn alive.
func runningToolSince(messages []openCodeMessage, promptedAt int64) bool {
	for _, msg := range messages {
		if msg.Type != "assistant" {
			continue
		}
		if promptedAt > 0 && msg.Time.Created < promptedAt-1000 {
			return false // newest assistant record predates this prompt
		}
		for _, part := range msg.Content {
			if part.Type == "tool" && part.State.Status == "running" {
				return true
			}
		}
		return false
	}
	return false
}

// sessionRunning reports whether the server still considers the session busy
// (busy was set and no idle record has landed since). A model that reasons for
// minutes without streaming deltas is working, not stuck.
func (o *OpenCodeProvider) sessionRunning(ctx context.Context, sessionID string) bool {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var payload struct {
		Data struct {
			Time struct {
				Busy int64 `json:"busy"`
				Idle int64 `json:"idle"`
			} `json:"time"`
		} `json:"data"`
	}
	if err := o.request(reqCtx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID), nil, &payload); err != nil {
		return false
	}
	return payload.Data.Time.Busy > 0 && payload.Data.Time.Idle < payload.Data.Time.Busy
}
