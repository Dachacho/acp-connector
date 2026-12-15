package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type openCodeEvent struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
	// decoded is Data already decoded by dispatch, shared read-only by every
	// subscriber so translate does not parse the same bytes again. Nil when
	// the event was not routed through dispatch or decoding was not clean.
	decoded *openCodeEventData
}

type openCodeEventData struct {
	SessionID          string          `json:"sessionID"`
	ParentID           string          `json:"parentID"`
	Title              string          `json:"title"`
	AssistantMessageID string          `json:"assistantMessageID"`
	Ordinal            int             `json:"ordinal"`
	Delta              string          `json:"delta"`
	Text               string          `json:"text"`
	Name               string          `json:"name"`
	ID                 string          `json:"id"`
	Input              json.RawMessage `json:"input"`
	Content            json.RawMessage `json:"content"`
	Reason             string          `json:"reason"`
	Error              json.RawMessage `json:"error"`
	Cost               float64         `json:"cost"`
	Tokens             *struct {
		Input     int64 `json:"input"`
		Output    int64 `json:"output"`
		Reasoning int64 `json:"reasoning"`
		Cache     struct {
			Read  int64 `json:"read"`
			Write int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
	// Form carries the Form API payload on form.created. The session id for a
	// form event is nested under data.form.sessionID, not data.sessionID.
	Form *openCodeForm `json:"form"`
}

// eventReconnected is delivered to active turns when the shared SSE stream
// reconnects. Events emitted while it was down are lost, so the turn
// reconciles against the persisted message list instead of waiting forever.
const eventReconnected = "__reconnected"

func (o *OpenCodeProvider) streamLoop(ctx context.Context) {
	defer o.wg.Done()
	backoff := 100 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		received, _ := o.readStream(ctx)
		o.markDisconnected()
		if ctx.Err() != nil {
			return
		}
		// A clean EOF is not progress: the server may keep closing the stream.
		// Grow the backoff whenever a connection produced no events so the loop
		// does not spin at 100ms.
		if received {
			backoff = 100 * time.Millisecond
		} else if backoff < 2*time.Second {
			backoff *= 2
			if backoff > 2*time.Second {
				backoff = 2 * time.Second
			}
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (o *OpenCodeProvider) readStream(ctx context.Context) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.baseURL+"/api/event", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	o.applyAuth(req)

	resp, err := o.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, fmt.Errorf("opencode: event stream: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}

	if o.markConnected() {
		// This is a reconnect, not the first connection: events emitted while
		// the stream was down are unrecoverable, so ask every active turn to
		// reconcile against the persisted messages.
		o.broadcastReconnect()
	}

	return scanSSE(resp.Body, o.handleSSEPayload)
}

// sseScratchMax bounds the payload buffer scanSSE keeps between events, so a
// single huge frame does not stay pinned for the life of the stream.
const sseScratchMax = 256 * 1024

var sseDataPrefix = []byte("data:")

// scanSSE splits an SSE byte stream into complete event payloads and hands
// each to handle. The payload slice is reused and only valid during the call.
// It reports whether handle accepted any event.
func scanSSE(body io.Reader, handle func([]byte) bool) (bool, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 32*1024), 8*1024*1024)
	received := false
	var payload []byte
	discarding := false
	for scanner.Scan() {
		line := scanner.Bytes()
		switch {
		case len(line) == 0:
			// A blank line terminates one SSE event. W3C SSE allows the data
			// payload to span several `data:` lines; joining them with "\n"
			// keeps a multi-line JSON frame intact.
			if len(payload) > 0 && !discarding {
				if handle(payload) {
					received = true
				}
			}
			payload = payload[:0]
			if cap(payload) > sseScratchMax {
				payload = nil
			}
			discarding = false
		case bytes.HasPrefix(line, sseDataPrefix):
			if discarding {
				continue
			}
			if len(payload) > 0 {
				payload = append(payload, '\n')
			}
			line = line[len(sseDataPrefix):]
			if len(line) > 0 && line[0] == ' ' {
				line = line[1:]
			}
			payload = append(payload, line...)
			if len(payload) > maxSSEEventBytes {
				// A hostile or broken server must not grow this buffer without
				// bound; drop the frame and resume at the next blank line.
				payload = nil
				discarding = true
			}
		}
	}
	if len(payload) > 0 && !discarding && handle(payload) {
		received = true
	}
	if err := scanner.Err(); err != nil {
		return received, err
	}
	return received, nil
}

// handleSSEPayload decodes and dispatches one complete event. It reports
// whether a usable event was seen. payload is not retained.
func (o *OpenCodeProvider) handleSSEPayload(payload []byte) bool {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return false
	}
	var ev openCodeEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return false
	}
	o.dispatch(ev)
	return true
}

func (o *OpenCodeProvider) markConnected() (reconnect bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	reconnect = o.everConnected
	o.connected = true
	o.everConnected = true
	if o.connectWait != nil {
		close(o.connectWait)
		o.connectWait = nil
	}
	return reconnect
}

func (o *OpenCodeProvider) markDisconnected() {
	o.mu.Lock()
	o.connected = false
	o.mu.Unlock()
}

// waitForConnect blocks until the SSE stream is live or timeout elapses, so a
// turn does not prompt before its subscription can receive events.
func (o *OpenCodeProvider) waitForConnect(ctx context.Context, timeout time.Duration) bool {
	o.mu.Lock()
	if o.connected {
		o.mu.Unlock()
		return true
	}
	wait := o.connectWait
	if wait == nil {
		wait = make(chan struct{})
		o.connectWait = wait
	}
	o.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-wait:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	case <-o.closedCh:
		return false
	}
}

func (o *OpenCodeProvider) broadcastReconnect() {
	// Control signal: never lose it to a full queue. Drop the oldest frame so
	// the turn reconciles promptly instead of waiting for the idle timeout.
	o.broker.broadcast(openCodeEvent{Type: eventReconnected}, true)
}

func (o *OpenCodeProvider) dispatch(ev openCodeEvent) {
	// Decode the body once for routing and for every subscriber's translate.
	// Form events are left to translate (it adjusts the form per turn), and a
	// body that does not decode cleanly takes the original routing-only decode
	// so translate's lenient handling is unchanged.
	ev.decoded = nil
	if len(ev.Data) > 0 && !strings.HasPrefix(ev.Type, "form.") {
		full := new(openCodeEventData)
		if json.Unmarshal(ev.Data, full) == nil {
			ev.decoded = full
			sessionID := full.SessionID
			if sessionID == "" && full.Form != nil {
				sessionID = full.Form.SessionID
			}
			o.route(ev, sessionID, full.ParentID)
			return
		}
	}
	var data struct {
		SessionID string `json:"sessionID"`
		ParentID  string `json:"parentID"`
		Form      *struct {
			SessionID string `json:"sessionID"`
		} `json:"form"`
	}
	if len(ev.Data) > 0 {
		_ = json.Unmarshal(ev.Data, &data)
	}
	sessionID := data.SessionID
	if sessionID == "" && data.Form != nil {
		// form.created nests the session id under data.form.sessionID.
		sessionID = data.Form.SessionID
	}
	o.route(ev, sessionID, data.ParentID)
}

// route publishes ev to the subscribers of sessionID (and of parentID for a
// child session.created).
func (o *OpenCodeProvider) route(ev openCodeEvent, sessionID, parentID string) {
	if sessionID == "" {
		return // server.connected / usage events without a session
	}

	// Child session.created events are announced to both the child's and the
	// parent's subscribers so the parent turn can mirror it as a delegated
	// thread (docs/PROTOCOL.md, SSE stream section).
	sessionIDs := []string{sessionID}
	if ev.Type == "session.created" && parentID != "" {
		sessionIDs = append(sessionIDs, parentID)
	}

	// Terminal and form events decide whether a turn can finish: losing one
	// would hang the turn or leave the UI without its question popup.
	critical := isOpenCodeTerminal(ev.Type) || strings.HasPrefix(ev.Type, "form.")
	o.broker.publish(sessionIDs, ev, critical)
}

func (o *OpenCodeProvider) subscribe(sessionID string) (<-chan openCodeEvent, func()) {
	return o.broker.subscribe(sessionID)
}
