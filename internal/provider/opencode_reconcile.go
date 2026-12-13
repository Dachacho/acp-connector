package provider

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

type openCodeMessage struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Outcome string `json:"outcome"`
	Time    struct {
		Created int64 `json:"created"`
	} `json:"time"`
	Content []struct {
		Type  string `json:"type"`
		State struct {
			Status string `json:"status"`
		} `json:"state"`
	} `json:"content"`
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
