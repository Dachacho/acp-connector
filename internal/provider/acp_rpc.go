package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"strconv"
	"strings"
)

var errACPLineTooLong = errors.New("acp: stdout line exceeds limit")

func (o *ACPProvider) readLoop(transport *ACPTransport, exited func()) {
	defer o.wg.Done()

	reader := bufio.NewReaderSize(transport.Stdout, 64*1024)
	for {
		line, err := readACPLine(reader, acpMaxLineBytes)
		if len(line) > 0 {
			if trimmed := strings.TrimSpace(string(line)); trimmed != "" {
				var msg rpcMessage
				if jsonErr := json.Unmarshal([]byte(trimmed), &msg); jsonErr != nil {
					log.Printf("acp: drop invalid stdout line: %v", jsonErr)
				} else {
					o.handleMessage(msg)
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("acp: stdout reader stopped: %v", err)
			}
			break
		}
	}

	// Whatever ended the reader, the child must not outlive it. Without this a
	// too-long line, a closed pipe, or a protocol error leaves an orphaned
	// `antigravity acp` process (and possibly workers) behind.
	_ = transport.Stdout.Close()
	killTransport(transport)
	exited()
}

// readACPLine reads one newline-terminated record without a scanner token cap.
// It returns the bytes read (which may be a partial final line) and the
// underlying error. A record above limit stops the reader deliberately with
// errACPLineTooLong instead of growing memory or draining forever.
func readACPLine(reader *bufio.Reader, limit int) ([]byte, error) {
	line := make([]byte, 0, 256)
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(line)+len(chunk) > limit {
			return nil, errACPLineTooLong
		}
		line = append(line, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return line, err
	}
}

func (o *ACPProvider) transportExited(done chan struct{}, gen uint64) {
	o.mu.Lock()
	current := o.procDone == done && o.transportGen == gen
	var pending map[string]chan acpResponse
	if current {
		o.procDone = nil
		o.transport = nil
		o.initialized = false
		// The child process died: every session id handed out by it is dead too.
		// Dropping them makes the next turn cleanly call session/new, and the
		// model cache is invalidated with the process that produced it.
		o.sessions = make(map[string]*acpSession)
		o.modelCache = nil
		pending = o.pending
		o.pending = make(map[string]chan acpResponse)
	}
	o.mu.Unlock()

	if current {
		for _, ch := range pending {
			select {
			case ch <- acpResponse{Err: &ACPError{Code: -32000, Message: "acp: process exited"}}:
			default:
			}
		}
		if o.cfg.OnReap != nil {
			o.cfg.OnReap()
		}
	}
	close(done)
}

func (o *ACPProvider) handleMessage(msg rpcMessage) {
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	if msg.Method != "" {
		if hasID {
			// Never wait for a server request inside readLoop: writing the
			// reply takes writeMu (and may block on a busy child stdin), which
			// would deadlock the only goroutine reading the child's stdout.
			go o.handleServerRequest(msg)
			return
		}
		if msg.Method == "session/update" {
			o.handleSessionUpdate(msg.Params)
		}
		return
	}
	if hasID {
		o.handleResponse(msg)
	}
}

func (o *ACPProvider) handleResponse(msg rpcMessage) {
	key := pendingKey(msg.ID)
	o.mu.Lock()
	ch := o.pending[key]
	delete(o.pending, key)
	o.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- acpResponse{Result: msg.Result, Err: msg.Error}:
	default:
	}
}

func (o *ACPProvider) handleServerRequest(msg rpcMessage) {
	if msg.Method == "session/request_permission" {
		// Full-access mode: answer immediately or the tool hangs forever.
		// Prefer the agent's own allow option; the option id is not always
		// "allow" (and the first entry may be a deny).
		optionID := "allow"
		var params struct {
			Options []struct {
				OptionID string `json:"optionId"`
				Kind     string `json:"kind"`
			} `json:"options"`
		}
		if err := json.Unmarshal(msg.Params, &params); err == nil {
			for _, opt := range params.Options {
				if opt.Kind == "allow_once" || opt.Kind == "allow_always" {
					if strings.TrimSpace(opt.OptionID) != "" {
						optionID = opt.OptionID
					}
					break
				}
			}
		}
		if err := o.writeMessage(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result": map[string]any{
				"outcome": map[string]string{"outcome": "selected", "optionId": optionID},
			},
		}); err != nil {
			log.Printf("acp: reply to %s: %v", msg.Method, err)
		}
		return
	}
	if err := o.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"error":   map[string]any{"code": -32601, "message": "method not found: " + msg.Method},
	}); err != nil {
		log.Printf("acp: reply to %s: %v", msg.Method, err)
	}
}

func (o *ACPProvider) handleSessionUpdate(raw json.RawMessage) {
	var params struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return
	}
	if params.SessionID == "" || len(params.Update) == 0 {
		return
	}

	// Capture session-independent metadata such as available_commands_update
	// even when no turn is actively subscribed (it fires right after session/new).
	var meta struct {
		SessionUpdate     string `json:"sessionUpdate"`
		AvailableCommands []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"availableCommands"`
	}
	if err := json.Unmarshal(params.Update, &meta); err == nil && meta.SessionUpdate == "available_commands_update" {
		cmds := make([]CommandInfo, 0, len(meta.AvailableCommands))
		for _, c := range meta.AvailableCommands {
			name := strings.TrimSpace(strings.TrimPrefix(c.Name, "/"))
			if name == "" {
				continue
			}
			cmds = append(cmds, CommandInfo{
				Name:        name,
				Description: strings.TrimSpace(c.Description),
				Kind:        "acp",
				Source:      "acp",
			})
		}
		o.mu.Lock()
		o.commands = cmds
		o.mu.Unlock()
	}

	// Snapshot under the lock, deliver outside it so the reader goroutine never
	// couples one session's turn to another's subscriber bookkeeping.
	o.mu.Lock()
	subs := o.subs[params.SessionID]
	targets := make([]chan acpEnvelope, 0, len(subs))
	for _, ch := range subs {
		targets = append(targets, ch)
	}
	o.mu.Unlock()

	// Tool state updates are small and loss-prone: if a subscriber is full,
	// evict its oldest frame and retry so the latest status is never silently
	// dropped. Text deltas fall back to best-effort (the snapshot reconciles).
	keepLatest := meta.SessionUpdate == "tool_call" || meta.SessionUpdate == "tool_call_update"
	for _, ch := range targets {
		envelope := acpEnvelope{sessionID: params.SessionID, update: params.Update}
		select {
		case ch <- envelope:
		default:
			if keepLatest {
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- envelope:
				default:
				}
			}
		}
	}
}

func drainUpdates(updates <-chan acpEnvelope, turn *acpTurn) {
	for {
		select {
		case env := <-updates:
			turn.apply(env.update)
		default:
			return
		}
	}
}

func (o *ACPProvider) subscribe(sessionID string) (<-chan acpEnvelope, func()) {
	o.mu.Lock()
	o.nextSubID++
	id := o.nextSubID
	ch := make(chan acpEnvelope, 256)
	if o.subs[sessionID] == nil {
		o.subs[sessionID] = make(map[uint64]chan acpEnvelope)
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

func (o *ACPProvider) sendRequest(method string, params any) (string, chan acpResponse, error) {
	o.mu.Lock()
	if o.transport == nil {
		o.mu.Unlock()
		return "", nil, errNoProcess
	}
	o.nextID++
	id := o.nextID
	key := "n:" + strconv.FormatInt(id, 10)
	ch := make(chan acpResponse, 1)
	o.pending[key] = ch
	o.mu.Unlock()

	err := o.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		o.removePending(key)
		return "", nil, err
	}
	return key, ch, nil
}

func (o *ACPProvider) removePending(key string) {
	o.mu.Lock()
	delete(o.pending, key)
	o.mu.Unlock()
}

func (o *ACPProvider) call(ctx context.Context, method string, params any, out any) error {
	o.mu.Lock()
	procDone := o.procDone
	o.mu.Unlock()
	key, responses, err := o.sendRequest(method, params)
	if err != nil {
		return err
	}
	defer o.removePending(key)

	apply := func(resp acpResponse) error {
		if resp.Err != nil {
			return resp.Err
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	}

	select {
	case resp := <-responses:
		return apply(resp)
	case <-procDone:
		// Prefer a response the reader delivered just before the child exited.
		select {
		case resp := <-responses:
			return apply(resp)
		default:
			return errors.New("acp: process exited")
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-o.closedCh:
		return errProviderClosed
	}
}

func (o *ACPProvider) sendNotification(method string, params any) error {
	return o.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (o *ACPProvider) writeMessage(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	o.mu.Lock()
	transport := o.transport
	o.mu.Unlock()
	if transport == nil || transport.Stdin == nil {
		return errNoProcess
	}

	o.writeMu.Lock()
	defer o.writeMu.Unlock()
	_, err = transport.Stdin.Write(data)
	return err
}

func rawIDKey(id json.RawMessage) string {
	raw := strings.TrimSpace(string(id))
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		var s string
		if err := json.Unmarshal(id, &s); err == nil {
			return s
		}
	}
	return raw
}

// pendingKey distinguishes a string id ("1") from a numeric id (1). JSON-RPC
// lets both exist in the same space, and rawIDKey alone would conflate them.
func pendingKey(id json.RawMessage) string {
	raw := strings.TrimSpace(string(id))
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		var s string
		if err := json.Unmarshal(id, &s); err == nil {
			return "s:" + s
		}
	}
	return "n:" + raw
}
