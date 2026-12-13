package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type openCodeEvent struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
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

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 32*1024), 8*1024*1024)
	received := false
	var payload strings.Builder
	discarding := false
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			// A blank line terminates one SSE event. W3C SSE allows the data
			// payload to span several `data:` lines; joining them with "\n"
			// keeps a multi-line JSON frame intact.
			if payload.Len() > 0 && !discarding {
				if o.handleSSEPayload(payload.String()) {
					received = true
				}
			}
			payload.Reset()
			discarding = false
		case strings.HasPrefix(line, "data:"):
			if discarding {
				continue
			}
			if payload.Len() > 0 {
				payload.WriteByte('\n')
			}
			payload.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			if payload.Len() > maxSSEEventBytes {
				// A hostile or broken server must not grow this builder without
				// bound; drop the frame and resume at the next blank line.
				payload.Reset()
				discarding = true
			}
		}
	}
	if payload.Len() > 0 && !discarding && o.handleSSEPayload(payload.String()) {
		received = true
	}
	if err := scanner.Err(); err != nil {
		return received, err
	}
	return received, nil
}

// handleSSEPayload decodes and dispatches one complete event. It reports
// whether a usable event was seen.
func (o *OpenCodeProvider) handleSSEPayload(payload string) bool {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return false
	}
	var ev openCodeEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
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
	o.mu.Lock()
	targets := make([]chan openCodeEvent, 0, len(o.subs))
	for _, subs := range o.subs {
		for _, ch := range subs {
			targets = append(targets, ch)
		}
	}
	o.mu.Unlock()

	ev := openCodeEvent{Type: eventReconnected}
	for _, ch := range targets {
		select {
		case ch <- ev:
		default:
			// Control signal: never lose it to a full queue. Drop the oldest
			// frame so the turn reconciles promptly instead of waiting for the
			// idle timeout.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func (o *OpenCodeProvider) dispatch(ev openCodeEvent) {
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
	if sessionID == "" {
		return // server.connected / usage events without a session
	}

	// Snapshot the subscribers under the lock and deliver outside it. Turns for
	// different sessions therefore never wait on the provider mutex.
	o.mu.Lock()
	targets := make([]chan openCodeEvent, 0, 2)
	seen := make(map[chan openCodeEvent]struct{}, 2)
	addSubs := func(id string) {
		for _, ch := range o.subs[id] {
			if _, ok := seen[ch]; ok {
				continue
			}
			seen[ch] = struct{}{}
			targets = append(targets, ch)
		}
	}
	addSubs(sessionID)
	if ev.Type == "session.created" && data.ParentID != "" {
		// A subagent runs as its own child session. Its creation is announced
		// to the parent's subscribers so the parent turn can mirror it as a
		// delegated thread (docs/PROTOCOL.md, SSE stream section).
		addSubs(data.ParentID)
	}
	o.mu.Unlock()

	// Terminal and form events decide whether a turn can finish: losing one
	// would hang the turn or leave the UI without its question popup.
	critical := isOpenCodeTerminal(ev.Type) || strings.HasPrefix(ev.Type, "form.")
	for _, ch := range targets {
		select {
		case ch <- ev:
		default:
			if critical {
				// Evict the oldest queued frame so the critical one always fits.
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- ev:
				default:
				}
			}
		}
	}
}

func (o *OpenCodeProvider) subscribe(sessionID string) (<-chan openCodeEvent, func()) {
	o.mu.Lock()
	o.nextSubID++
	id := o.nextSubID
	ch := make(chan openCodeEvent, 256)
	if o.subs[sessionID] == nil {
		o.subs[sessionID] = make(map[uint64]chan openCodeEvent)
	}
	o.subs[sessionID][id] = ch
	o.mu.Unlock()

	unsubscribe := func() {
		o.mu.Lock()
		if m := o.subs[sessionID]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(o.subs, sessionID)
			}
		}
		o.mu.Unlock()
	}
	return ch, unsubscribe
}
