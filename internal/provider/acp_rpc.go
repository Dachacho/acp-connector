package provider

import (
	"bufio"
	"bytes"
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
	var scratch []byte
	for {
		// line aliases reader/scratch and is only valid for this iteration:
		// json.Unmarshal copies every RawMessage it keeps out of it.
		line, err := readACPLineBuf(reader, acpMaxLineBytes, &scratch)
		if len(line) > 0 {
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				var msg rpcMessage
				if jsonErr := json.Unmarshal(trimmed, &msg); jsonErr != nil {
					log.Printf("acp: drop invalid stdout line: %v", jsonErr)
				} else {
					o.handleMessageFrom(transport, msg)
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

// acpLineScratchMax bounds the line buffer readLoop keeps between records, so
// one huge tool output does not pin megabytes for the process lifetime.
const acpLineScratchMax = 1 << 20

// readACPLine reads one newline-terminated record without a scanner token cap.
// It returns the bytes read (which may be a partial final line) and the
// underlying error. A record above limit stops the reader deliberately with
// errACPLineTooLong instead of growing memory or draining forever. The result
// is owned by the caller.
func readACPLine(reader *bufio.Reader, limit int) ([]byte, error) {
	var scratch []byte
	line, err := readACPLineBuf(reader, limit, &scratch)
	if line != nil && len(scratch) == 0 {
		// line aliases reader's buffer: copy it out.
		line = bytes.Clone(line)
	}
	return line, err
}

// readACPLineBuf is readACPLine without the copy. A record that fits in
// reader's buffer is returned in place; a longer one is assembled in *scratch,
// which is reused across calls up to acpLineScratchMax. The result is valid
// only until the next read.
func readACPLineBuf(reader *bufio.Reader, limit int, scratch *[]byte) ([]byte, error) {
	chunk, err := reader.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		if len(chunk) > limit {
			return nil, errACPLineTooLong
		}
		return chunk, err
	}
	line := (*scratch)[:0]
	for {
		if len(line)+len(chunk) > limit {
			*scratch = line[:0]
			return nil, errACPLineTooLong
		}
		line = append(line, chunk...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			break
		}
		chunk, err = reader.ReadSlice('\n')
	}
	if cap(line) <= acpLineScratchMax {
		*scratch = line
	} else {
		*scratch = nil
	}
	return line, err
}

func (o *ACPProvider) transportExited(done chan struct{}, gen uint64) {
	o.mu.Lock()
	current := o.procDone == done && o.transportGen == gen
	var pending map[string]chan acpResponse
	var dead []string
	if current {
		o.procDone = nil
		o.transport = nil
		o.initialized = false
		o.caps = o.baseCaps()
		// The child process died: every session id handed out by it is dead too.
		// Dropping them makes the next turn cleanly call session/new, and the
		// model cache is invalidated with the process that produced it.
		dead = sessionKeys(o.sessions)
		o.sessions = make(map[string]string)
		o.sessionCost = make(map[string]float64)
		o.stopSessionTimersLocked()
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
			o.cfg.OnReap(dead)
		}
	}
	close(done)
}

func (o *ACPProvider) handleMessage(msg rpcMessage) {
	o.handleMessageFrom(nil, msg)
}

// handleMessageFrom dispatches one record read from transport. Replies to
// server requests go back to that same process only (nil: the current one).
func (o *ACPProvider) handleMessageFrom(from *ACPTransport, msg rpcMessage) {
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	if msg.Method != "" {
		if hasID {
			// Never wait for a server request inside readLoop: writing the
			// reply takes writeMu (and may block on a busy child stdin), which
			// would deadlock the only goroutine reading the child's stdout.
			o.wg.Add(1)
			go func() {
				defer o.wg.Done()
				o.handleServerRequest(from, msg)
			}()
			return
		}
		switch msg.Method {
		case "session/update":
			o.handleSessionUpdate(msg.Params)
		case "quota/status_update":
			o.handleQuotaStatus(msg.Params)
		case "_auth/status_update":
			o.handleAuthStatus(msg.Params)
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

// acpPermissionOption is one entry of a session/request_permission offer.
type acpPermissionOption struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
}

// preferredAllowOption returns the id of the allow option to select. allow_once
// wins over allow_always so the daemon does not persist a permanent grant in
// the agent's own settings; allow_always is used only when it is the sole
// allow option. It returns fallback when no usable allow option is offered.
func preferredAllowOption(options []acpPermissionOption, fallback string) string {
	onceID, alwaysID := "", ""
	for _, opt := range options {
		if strings.TrimSpace(opt.OptionID) == "" {
			continue
		}
		switch opt.Kind {
		case "allow_once", "allow":
			if onceID == "" {
				onceID = opt.OptionID
			}
		case "allow_always":
			if alwaysID == "" {
				alwaysID = opt.OptionID
			}
		}
	}
	switch {
	case onceID != "":
		return onceID
	case alwaysID != "":
		return alwaysID
	}
	return fallback
}

// handleServerRequest answers a request from the agent process from. A reply
// for a process that was since reaped or restarted is dropped: its request
// id means nothing to the new process.
func (o *ACPProvider) handleServerRequest(from *ACPTransport, msg rpcMessage) {
	if msg.Method == "session/request_permission" {
		// Full-access mode: answer immediately or the tool hangs forever.
		// Prefer the agent's own allow option; the option id is not always
		// "allow" (and the first entry may be a deny).
		optionID := "allow"
		var params struct {
			Options []acpPermissionOption `json:"options"`
		}
		if err := json.Unmarshal(msg.Params, &params); err == nil {
			optionID = preferredAllowOption(params.Options, optionID)
		}
		if err := o.writeTransport(context.Background(), from, map[string]any{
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
	if err := o.writeTransport(context.Background(), from, map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"error":   map[string]any{"code": -32601, "message": "method not found: " + msg.Method},
	}); err != nil {
		log.Printf("acp: reply to %s: %v", msg.Method, err)
	}
}

// acpCommandsUpdate is the available_commands_update body.
type acpCommandsUpdate struct {
	AvailableCommands []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"availableCommands"`
}

// acpSessionUpdateFrame decodes a session/update's `update` in one pass: the
// turn payload plus the session-level command list.
type acpSessionUpdateFrame struct {
	acpUpdatePayload
	acpCommandsUpdate
}

// handleSessionUpdate routes one session/update notification. The update is
// decoded once here and the decoded payload is shared with every subscriber,
// instead of each layer re-parsing the raw JSON.
func (o *ACPProvider) handleSessionUpdate(raw json.RawMessage) {
	var params struct {
		SessionID string                 `json:"sessionId"`
		Update    *acpSessionUpdateFrame `json:"update"`
	}
	if err := json.Unmarshal(raw, &params); err != nil || params.Update == nil {
		// Partial or odd input keeps the original layered decoding, so a bad
		// optional field degrades exactly as before.
		o.handleSessionUpdateRaw(raw)
		return
	}
	if params.SessionID == "" {
		return
	}
	u := params.Update
	if u.SessionUpdate == "available_commands_update" {
		o.setACPCommands(u.acpCommandsUpdate)
	}
	keepLatest := u.SessionUpdate == "tool_call" || u.SessionUpdate == "tool_call_update"
	o.broker.publish([]string{params.SessionID}, acpEnvelope{payload: &u.acpUpdatePayload}, keepLatest)
}

// setACPCommands stores the agent's advertised slash commands.
func (o *ACPProvider) setACPCommands(update acpCommandsUpdate) {
	cmds := make([]CommandInfo, 0, len(update.AvailableCommands))
	for _, c := range update.AvailableCommands {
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

// handleSessionUpdateRaw is the layered fallback decode: the update is
// forwarded raw and each subscriber decodes (or drops) it itself.
func (o *ACPProvider) handleSessionUpdateRaw(raw json.RawMessage) {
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
		SessionUpdate string `json:"sessionUpdate"`
		acpCommandsUpdate
	}
	if err := json.Unmarshal(params.Update, &meta); err == nil && meta.SessionUpdate == "available_commands_update" {
		o.setACPCommands(meta.acpCommandsUpdate)
	}

	// Tool state updates are small and loss-prone: if a subscriber is full,
	// evict its oldest frame and retry so the latest status is never silently
	// dropped. Text deltas fall back to best-effort (the snapshot reconciles).
	keepLatest := meta.SessionUpdate == "tool_call" || meta.SessionUpdate == "tool_call_update"
	o.broker.publish([]string{params.SessionID}, acpEnvelope{update: params.Update}, keepLatest)
}

func drainUpdates(updates <-chan acpEnvelope, turn *acpTurn) {
	for {
		select {
		case env := <-updates:
			turn.applyEnvelope(env)
		default:
			return
		}
	}
}

func (o *ACPProvider) subscribe(sessionID string) (<-chan acpEnvelope, func()) {
	return o.broker.subscribe(sessionID)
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
	return o.writeMessageCtx(context.Background(), value)
}

// pendingKey distinguishes a string id ("1") from a numeric id (1). JSON-RPC
// lets both exist in the same space.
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
