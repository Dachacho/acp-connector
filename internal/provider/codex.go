package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Codex keeps one warm app-server process after a clean turn so follow-up
// turns skip the cold spawn, initialize and account/read tax. Idle warm
// processes are reaped after IdleTimeout so idle conversations use no RAM.
type Codex struct {
	binary string
	// TurnIdleTimeout aborts a turn that receives no app-server events for
	// this long. Defaults to 4m; tests inject short values.
	TurnIdleTimeout time.Duration
	// IdleTimeout closes a warm app-server process after this long unused.
	// Defaults to 2m; tests inject short values.
	IdleTimeout time.Duration

	poolMu    sync.Mutex
	warm      *codexRPC
	warmTimer *time.Timer
	closed    bool
	// active holds checked-out processes so Close can kill their groups, and
	// lifeCtx (cancelled by Close) parents background work like model probes.
	active     map[*codexRPC]struct{}
	lifeCtx    context.Context
	lifeCancel context.CancelFunc

	// quota caches the rate-limit snapshot reported during a turn, so the
	// usage drawer does not spawn a process for numbers we already saw.
	mu            sync.Mutex
	quota         *QuotaInfo
	quotaAt       time.Time
	quotaNegUntil time.Time
	quotaNegErr   error
	quotaFlight   quotaFlight

	// modelsMu guards the short-lived model catalog cache and the in-flight
	// probe shared so /api/models bursts spawn one process.
	modelsMu       sync.Mutex
	modelsCache    []ModelInfo
	modelsCachedAt time.Time
	modelsFlight   *modelCall
}

const (
	// A cancelled turn is asked to stop and given this long to persist its
	// partial rollout before the process group is killed.
	codexInterruptGrace = 1200 * time.Millisecond
	// Bound how long a cancellation waits to write turn/interrupt before it
	// kills the process group. A wedged stdin writer must not deadlock Cancel.
	codexInterruptWriteTimeout = 250 * time.Millisecond
	codexQuotaTTL              = 30 * time.Second
	codexQuotaProbeTimeout     = 15 * time.Second
	codexModelsTTL             = 60 * time.Second
	// Bound on how long an idle thread may wait for its terminal frame.
	codexIdleSettle     = 3 * time.Second
	codexToolSummaryMax = 500
	codexSubagentMax    = 280
	// Bound notifications buffered while an RPC response is pending. Deltas are
	// coalesced first; if critical frames still exceed either bound the turn
	// fails explicitly instead of losing content.
	codexPendingMax      = 256
	codexPendingMaxBytes = 8 << 20
	codexStderrMax       = 4 << 10
	codexIdleTimeout     = 2 * time.Minute
	codexReadBuffer      = 64
)

// codexStderr keeps the most recent bytes of the child's stderr so an
// unexpected EOF can explain the crash without unbounded memory use.
type codexStderr struct {
	mu  sync.Mutex
	buf []byte
}

func (s *codexStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) >= codexStderrMax {
		s.buf = append(s.buf[:0], p[len(p)-codexStderrMax:]...)
	} else {
		s.buf = append(s.buf, p...)
		if len(s.buf) > codexStderrMax {
			s.buf = append(s.buf[:0], s.buf[len(s.buf)-codexStderrMax:]...)
		}
	}
	return len(p), nil
}

func (s *codexStderr) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.buf)
}

func NewCodex(binary string) *Codex {
	return &Codex{binary: binary, TurnIdleTimeout: defaultTurnIdleTimeout, IdleTimeout: codexIdleTimeout}
}

func (*Codex) Name() string { return "codex" }

func (*Codex) Capabilities() Capabilities {
	return Capabilities{SupportsMCP: true, PersistentSessions: true, SupportsImages: true}
}

// Close shuts down the warm app-server, kills the process groups of every
// checked-out one (their owners then unwind on a dead transport), cancels
// background probes, and makes later checkouts fail.
func (c *Codex) Close() error {
	c.poolMu.Lock()
	c.closed = true
	if c.lifeCancel != nil {
		c.lifeCancel()
	}
	if c.warmTimer != nil {
		c.warmTimer.Stop()
		c.warmTimer = nil
	}
	w := c.warm
	c.warm = nil
	active := make([]*codexRPC, 0, len(c.active))
	for r := range c.active {
		active = append(active, r)
	}
	c.poolMu.Unlock()
	for _, r := range active {
		_ = r.killGroup()
	}
	if w != nil {
		w.close()
	}
	return nil
}

// life returns a context that Close cancels.
func (c *Codex) life() context.Context {
	c.poolMu.Lock()
	defer c.poolMu.Unlock()
	if c.lifeCtx == nil {
		c.lifeCtx, c.lifeCancel = context.WithCancel(context.Background())
		if c.closed {
			c.lifeCancel()
		}
	}
	return c.lifeCtx
}

// trackLocked records a checked-out process; poolMu must be held.
func (c *Codex) trackLocked(r *codexRPC) {
	if c.active == nil {
		c.active = make(map[*codexRPC]struct{})
	}
	c.active[r] = struct{}{}
}

func (c *Codex) untrack(r *codexRPC) {
	c.poolMu.Lock()
	delete(c.active, r)
	c.poolMu.Unlock()
}

// discard closes a checked-out process that will not return to the pool.
func (c *Codex) discard(r *codexRPC) {
	c.untrack(r)
	r.close()
}

// Cancel is intentionally empty: the orchestrator cancels the Send context
// first, and that cancellation is what interrupts the turn inside stream.
func (*Codex) Cancel(context.Context, string) error { return nil }

type codexReadResult struct {
	frame codexFrame
	err   error
}

type codexRPC struct {
	cmd   *exec.Cmd
	in    io.WriteCloser
	enc   *json.Encoder
	lines *bufio.Scanner
	seq   int
	// reused is true when checkout handed back a warm process, so a dead
	// process can be replaced once before surfacing a transport error.
	reused bool

	// writeMu guards enc/in and the closed flag: a cancellation writes while the
	// turn goroutine may already be closing stdin, and encoding on a closed pipe
	// both races and errors.
	writeMu sync.Mutex
	closed  bool
	// killMu guards reaped, so a late cancel cannot signal a reaped process
	// group whose pid may have been reused.
	killMu  sync.Mutex
	reaped  bool
	stateMu sync.Mutex
	// threadID/turnID identify the turn to interrupt when the context dies.
	threadID string
	turnID   string
	// turnDone closes when the current turn finishes, bounding the interrupt
	// grace after a cancellation.
	turnDone chan struct{}
	// pending holds notifications read while call waits for a response. Dropping
	// them would lose quota snapshots or turn progress that arrives before the
	// matching response.
	pending      []codexFrame
	pendingBytes int
	// reads is fed by the single persistent stdout reader goroutine. Reusing a
	// warm process across turns is only safe when one goroutine owns Scan().
	reads      chan codexReadResult
	readerStop chan struct{}
	readerDone chan struct{}
	readerOnce sync.Once
	// done closes once the stream finishes or stdin closes.
	done     chan struct{}
	doneOnce sync.Once
	stderr   codexStderr
}

func (r *codexRPC) markDone() {
	r.doneOnce.Do(func() {
		if r.done != nil {
			close(r.done)
		}
	})
}

func (r *codexRPC) startTurn() chan struct{} {
	turnDone := make(chan struct{})
	r.stateMu.Lock()
	r.turnDone = turnDone
	r.stateMu.Unlock()
	return turnDone
}

func (r *codexRPC) finishTurn(turnDone chan struct{}) {
	close(turnDone)
	r.stateMu.Lock()
	if r.turnDone == turnDone {
		r.turnDone = nil
	}
	r.stateMu.Unlock()
}

func (r *codexRPC) isClosed() bool {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	return r.closed
}

type codexFrame struct {
	ID             json.RawMessage
	Method         string
	Params, Result json.RawMessage
	Error          *struct{ Message string }
}

type codexParams map[string]any

func (c *Codex) open(ctx context.Context) (*codexRPC, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Do not use CommandContext: the warm process outlives the first turn's ctx.
	cmd := exec.Command(c.binary, "app-server", "-c", `model_provider="openai"`)
	// The agent never needs the connector's own credentials.
	cmd.Env = sanitizedEnv(os.Environ())
	// The npm launcher may spawn a native child.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Abandoned pipes must not wedge Wait once the child is signalled.
	cmd.WaitDelay = 3 * time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	rpc := &codexRPC{
		cmd:        cmd,
		in:         in,
		enc:        json.NewEncoder(in),
		lines:      bufio.NewScanner(out),
		done:       make(chan struct{}),
		reads:      make(chan codexReadResult, codexReadBuffer),
		readerStop: make(chan struct{}),
		readerDone: make(chan struct{}),
	}
	rpc.lines.Buffer(make([]byte, 65536), 8<<20)
	cmd.Stderr = &rpc.stderr
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("start Codex: %w", err)
	}
	go rpc.readLoop()
	// Watch cancellation during startup too: a cancel before turn/start kills
	// the process group so initialize cannot hang.
	stopStartup := rpc.watchContext(ctx, nil)
	err = rpc.initialize()
	stopStartup()
	if err != nil {
		rpc.close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		rpc.close()
		return nil, err
	}
	return rpc, nil
}

// setTarget records the turn a cancellation should interrupt.
func (r *codexRPC) setTarget(thread, turn string) {
	r.stateMu.Lock()
	r.threadID, r.turnID = thread, turn
	r.stateMu.Unlock()
}

// interrupt asks the server to stop the current turn and reports whether the
// request was actually delivered. It runs on the cancellation goroutine, so a
// closed stdin must be a quiet no-op rather than a blocking write.
func (r *codexRPC) interrupt() bool {
	r.stateMu.Lock()
	thread, turn := r.threadID, r.turnID
	r.stateMu.Unlock()
	if thread == "" || turn == "" {
		return false
	}
	err := r.send(codexParams{
		"method": "turn/interrupt",
		"params": codexParams{"threadId": thread, "turnId": turn},
	})
	return err == nil
}

// watchContext interrupts and then kills the process group if ctx is cancelled
// before the turn finishes. Calling the returned stop func before ctx is dead
// simply stops the watcher. turnDone may be nil when no turn is in progress.
func (r *codexRPC) watchContext(ctx context.Context, turnDone <-chan struct{}) func() {
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
		case <-watchStop:
			return
		}
		// Writing turn/interrupt takes writeMu and can block forever if the
		// child's stdin pipe is full. Bound that write so killGroup always runs.
		delivered := make(chan bool, 1)
		go func() { delivered <- r.interrupt() }()
		writeTimer := time.NewTimer(codexInterruptWriteTimeout)
		defer writeTimer.Stop()
		ok := false
		select {
		case ok = <-delivered:
		case <-writeTimer.C:
		}
		if ok {
			graceTimer := time.NewTimer(codexInterruptGrace)
			defer graceTimer.Stop()
			if turnDone != nil {
				select {
				case <-turnDone:
				case <-graceTimer.C:
				}
			} else {
				<-graceTimer.C
			}
		}
		_ = r.killGroup()
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(watchStop)
			<-watchDone
		})
	}
}

func (r *codexRPC) send(value any) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.closed {
		return io.ErrClosedPipe
	}
	return r.enc.Encode(value)
}

// closeStdin shuts the write side exactly once. Closing under writeMu makes it
// mutually exclusive with send, so no encoder write can race the close.
func (r *codexRPC) closeStdin() {
	r.writeMu.Lock()
	if !r.closed {
		r.closed = true
		if r.in != nil {
			_ = r.in.Close()
		}
	}
	r.writeMu.Unlock()
	r.markDone()
}

// killGroup SIGKILLs the process group unless Wait already reaped it.
func (r *codexRPC) killGroup() error {
	r.killMu.Lock()
	defer r.killMu.Unlock()
	if r.reaped || r.cmd == nil || r.cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL)
}

func (r *codexRPC) close() {
	// Close stdin first: the server sees EOF and can flush its session.
	r.closeStdin()
	r.readerOnce.Do(func() {
		if r.readerStop != nil {
			close(r.readerStop)
		}
	})
	// Give the server a chance to flush its session on EOF before the group is
	// killed; the timer is stopped once Wait returns.
	timer := time.AfterFunc(2*time.Second, func() { _ = r.killGroup() })
	if r.readerDone != nil {
		<-r.readerDone
	}
	if r.cmd != nil {
		_ = r.cmd.Wait()
	}
	r.killMu.Lock()
	r.reaped = true
	r.killMu.Unlock()
	timer.Stop()
}

func (r *codexRPC) initialize() error {
	if err := r.call("initialize", codexParams{"clientInfo": codexParams{"name": "acp_connector", "version": "1"}}, nil); err != nil {
		return err
	}
	if err := r.send(codexParams{"method": "initialized"}); err != nil {
		return err
	}
	var auth struct{ Account struct{ Type string } }
	if err := r.call("account/read", codexParams{}, &auth); err != nil {
		return err
	}
	switch auth.Account.Type {
	case "chatgpt":
		return nil
	case "":
		return errors.New("Codex is not signed in. Run `codex login` on the connector host")
	default:
		return fmt.Errorf("Codex requires ChatGPT sign-in (found %q). Run `codex login` and choose ChatGPT", auth.Account.Type)
	}
}

func (r *codexRPC) closeError(err error) error {
	if err != nil {
		return err
	}
	msg := "Codex app-server closed unexpectedly"
	if tail := strings.TrimSpace(r.stderr.String()); tail != "" {
		msg += ": " + tail
	}
	return errors.New(msg)
}

func (r *codexRPC) readLoop() {
	defer close(r.readerDone)
	defer close(r.reads)
	for r.lines.Scan() {
		var f codexFrame
		if err := json.Unmarshal(r.lines.Bytes(), &f); err != nil {
			r.sendReadResult(codexReadResult{err: fmt.Errorf("Codex response: %w", err)})
			return
		}
		// Never leave a server request pending or silently grant permissions.
		if f.Method != "" && len(f.ID) > 0 {
			if err := r.send(codexParams{"id": f.ID, "error": codexParams{"code": -32601, "message": "unsupported client request"}}); err != nil {
				r.sendReadResult(codexReadResult{frame: f, err: err})
				return
			}
		}
		if !r.sendReadResult(codexReadResult{frame: f}) {
			return
		}
	}
	r.sendReadResult(codexReadResult{err: r.closeError(r.lines.Err())})
}

func (r *codexRPC) sendReadResult(res codexReadResult) bool {
	if r.readerStop != nil {
		select {
		case <-r.readerStop:
			return false
		default:
		}
	}
	select {
	case r.reads <- res:
		return true
	case <-r.readerStop:
		return false
	}
}

func (r *codexRPC) frameFromRead(res codexReadResult, ok bool) (codexFrame, error) {
	if !ok {
		return codexFrame{}, r.closeError(nil)
	}
	if res.err != nil {
		return codexFrame{}, res.err
	}
	return res.frame, nil
}

func (r *codexRPC) read() (codexFrame, error) {
	if r.reads != nil {
		res, ok := <-r.reads
		return r.frameFromRead(res, ok)
	}
	for r.lines.Scan() {
		var f codexFrame
		if err := json.Unmarshal(r.lines.Bytes(), &f); err != nil {
			return f, fmt.Errorf("Codex response: %w", err)
		}
		if f.Method == "" || len(f.ID) == 0 {
			return f, nil
		}
		// Never leave a server request pending or silently grant permissions.
		if err := r.send(codexParams{"id": f.ID, "error": codexParams{"code": -32601, "message": "unsupported client request"}}); err != nil {
			return f, err
		}
	}
	return codexFrame{}, r.closeError(r.lines.Err())
}

func (r *codexRPC) call(method string, params codexParams, dst any) error {
	r.seq++
	if err := r.send(codexParams{"id": r.seq, "method": method, "params": params}); err != nil {
		return err
	}
	want := fmt.Sprint(r.seq)
	for {
		f, err := r.read()
		if err != nil {
			return err
		}
		if string(f.ID) != want {
			if f.Method != "" {
				// A notification raced the response. Keep it for the stream
				// instead of discarding provider state it carries.
				if err := r.queuePending(f); err != nil {
					return err
				}
			}
			continue
		}
		if f.Error != nil {
			return fmt.Errorf("Codex %s: %s", method, f.Error.Message)
		}
		if dst == nil {
			return nil
		}
		return json.Unmarshal(f.Result, dst)
	}
}

func codexFrameSize(f codexFrame) int {
	return len(f.ID) + len(f.Method) + len(f.Params) + len(f.Result)
}

func codexDeltaMethod(method string) bool {
	switch method {
	case "item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		return true
	default:
		return false
	}
}

func codexCriticalNotification(method string) bool {
	switch method {
	case "item/agentMessage/delta",
		"item/reasoning/summaryTextDelta",
		"item/reasoning/textDelta",
		"item/started", "item/completed",
		"thread/tokenUsage/updated",
		"thread/status/changed",
		"error",
		"turn/completed":
		return true
	default:
		return false
	}
}

// codexDeltaPayload is the mergeable subset of one streaming delta notification.
type codexDeltaPayload struct {
	ThreadID     string `json:"threadId"`
	TurnID       string `json:"turnId"`
	ItemID       string `json:"itemId"`
	Delta        string `json:"delta"`
	ContentIndex *int   `json:"contentIndex,omitempty"`
	SummaryIndex *int   `json:"summaryIndex,omitempty"`
}

func codexParseDelta(f codexFrame) (codexDeltaPayload, bool) {
	var d codexDeltaPayload
	if err := json.Unmarshal(f.Params, &d); err != nil {
		return d, false
	}
	return d, true
}

func codexSameDeltaStream(a, b codexDeltaPayload) bool {
	return a.ThreadID == b.ThreadID && a.TurnID == b.TurnID && a.ItemID == b.ItemID
}

// queuePending retains a notification read while waiting for an RPC response.
// Streaming deltas are coalesced, disposable snapshots are replaced/dropped,
// and critical events fail loudly when even the coalesced queue cannot hold
// them. Silently dropping a delta would return a successful but truncated turn.
func (r *codexRPC) queuePending(f codexFrame) error {
	if codexDeltaMethod(f.Method) {
		if merged, err := r.mergePendingDelta(f); merged {
			return err
		}
	}
	if f.Method == "account/rateLimits/updated" {
		for i := range r.pending {
			if r.pending[i].Method != f.Method {
				continue
			}
			oldSize := codexFrameSize(r.pending[i])
			newSize := codexFrameSize(f)
			if r.pendingBytes-oldSize+newSize > codexPendingMaxBytes {
				return nil // disposable: keep the older snapshot
			}
			r.pending[i] = f
			r.pendingBytes += newSize - oldSize
			return nil
		}
	}

	size := codexFrameSize(f)
	projected := r.pendingBytes + size
	if !codexCriticalNotification(f.Method) && (len(r.pending) >= codexPendingMax || projected > codexPendingMaxBytes) {
		return nil
	}
	if len(r.pending) >= codexPendingMax || projected > codexPendingMaxBytes {
		return fmt.Errorf("Codex notification buffer exceeded: %s needs %d bytes with %d frames queued",
			f.Method, size, len(r.pending))
	}
	r.pending = append(r.pending, f)
	r.pendingBytes = projected
	return nil
}

// mergePendingDelta appends an early streaming delta to an existing matching
// frame. The first bool reports whether a merge was attempted.
func (r *codexRPC) mergePendingDelta(f codexFrame) (bool, error) {
	if len(r.pending) == 0 {
		return false, nil
	}
	next, ok := codexParseDelta(f)
	if !ok {
		return false, nil
	}
	// Only the newest frame may absorb the delta. Merging across an intervening
	// notification would reorder text and tool/progress events.
	prevFrame := r.pending[len(r.pending)-1]
	if prevFrame.Method != f.Method {
		return false, nil
	}
	prev, ok := codexParseDelta(prevFrame)
	if !ok || !codexSameDeltaStream(prev, next) {
		return false, nil
	}
	prev.Delta += next.Delta
	params, err := json.Marshal(prev)
	if err != nil {
		return true, fmt.Errorf("Codex coalesce %s: %w", f.Method, err)
	}
	oldSize := codexFrameSize(prevFrame)
	prevFrame.Params = params
	newSize := codexFrameSize(prevFrame)
	projected := r.pendingBytes - oldSize + newSize
	if projected > codexPendingMaxBytes {
		return true, fmt.Errorf("Codex notification buffer exceeded: coalesced %s needs %d bytes",
			f.Method, projected)
	}
	r.pending[len(r.pending)-1] = prevFrame
	r.pendingBytes = projected
	return true, nil
}

// codexPreTurnTerminal reports notifications that can only describe work
// before turn/start. A stale one from thread/resume or thread/start must not
// terminate the new turn.
func codexPreTurnTerminal(method string) bool {
	switch method {
	case "error", "thread/status/changed", "turn/completed":
		return true
	default:
		return false
	}
}

// codexFrameTurnID extracts the turn id a notification belongs to, if any.
func codexFrameTurnID(f codexFrame) string {
	if len(f.Params) == 0 {
		return ""
	}
	var params struct {
		TurnID string
		Turn   struct{ ID string }
	}
	if err := json.Unmarshal(f.Params, &params); err != nil {
		return ""
	}
	return firstNonEmpty(params.TurnID, params.Turn.ID)
}

// discardPreTurnTerminals drops queued terminal state from the session setup
// calls. Before turn/start (currentTurnID == "") every terminal frame is stale.
// After turn/start, frames from the new turn are kept once its start or a frame
// carrying its turn id appears, so fast turns and immediate errors are not lost.
func (r *codexRPC) discardPreTurnTerminals(currentTurnID string) {
	if len(r.pending) == 0 {
		return
	}
	kept := make([]codexFrame, 0, len(r.pending))
	seenCurrent := false
	for _, f := range r.pending {
		turnID := codexFrameTurnID(f)
		if currentTurnID == "" {
			if !codexPreTurnTerminal(f.Method) {
				kept = append(kept, f)
			}
			continue
		}
		if !seenCurrent {
			if turnID == currentTurnID || (f.Method == "turn/started" && turnID == "") {
				seenCurrent = true
			}
		}
		if seenCurrent {
			if codexPreTurnTerminal(f.Method) && turnID != "" && turnID != currentTurnID {
				continue
			}
			kept = append(kept, f)
			continue
		}
		if !codexPreTurnTerminal(f.Method) {
			kept = append(kept, f)
		}
	}
	r.pending = kept
	r.pendingBytes = 0
	for _, f := range kept {
		r.pendingBytes += codexFrameSize(f)
	}
}

func (r *codexRPC) popPending() (codexFrame, bool) {
	if len(r.pending) == 0 {
		return codexFrame{}, false
	}
	f := r.pending[0]
	r.pending = r.pending[1:]
	r.pendingBytes -= codexFrameSize(f)
	if r.pendingBytes < 0 {
		r.pendingBytes = 0
	}
	return f, true
}

var errCodexReadStopped = errors.New("codex read stopped")

// nextStoppable is next for the turn pump: a warm process reuses its persistent
// stdout reader, so the pump must be able to exit without consuming the next
// turn's frame when the stream returns.
func (r *codexRPC) nextStoppable(stop <-chan struct{}) (codexFrame, error) {
	if f, ok := r.popPending(); ok {
		return f, nil
	}
	if r.reads != nil {
		select {
		case res, ok := <-r.reads:
			return r.frameFromRead(res, ok)
		case <-stop:
			return codexFrame{}, errCodexReadStopped
		}
	}
	return r.read()
}

// checkout returns the warm process when available, otherwise spawns one.
func (c *Codex) checkout(ctx context.Context) (*codexRPC, error) {
	c.poolMu.Lock()
	if c.closed {
		c.poolMu.Unlock()
		return nil, errProviderClosed
	}
	if c.warm != nil {
		r := c.warm
		if c.warmTimer != nil {
			c.warmTimer.Stop()
			c.warmTimer = nil
		}
		c.warm = nil
		r.reused = true
		c.trackLocked(r)
		c.poolMu.Unlock()
		return r, nil
	}
	c.poolMu.Unlock()
	r, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	c.poolMu.Lock()
	if c.closed {
		// Close ran while this process was spawning.
		c.poolMu.Unlock()
		r.close()
		return nil, errProviderClosed
	}
	c.trackLocked(r)
	c.poolMu.Unlock()
	return r, nil
}

// codexTransportDead reports a broken pipe or closed stdout, as opposed to a
// protocol-level error returned by a live server.
func codexTransportDead(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		strings.Contains(err.Error(), "closed unexpectedly") ||
		strings.Contains(err.Error(), "broken pipe")
}

// checkin returns a clean process to the 1-slot warm pool, or closes it when
// the process is dirty, dead, or another warm process already exists.
func (c *Codex) checkin(r *codexRPC) {
	if r == nil {
		return
	}
	c.untrack(r)
	if r.isClosed() {
		r.close()
		return
	}
	r.setTarget("", "")
	r.pending = nil
	r.pendingBytes = 0
	if err := r.drainStaleReads(); err != nil {
		r.close()
		return
	}
	idleTimeout := c.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = codexIdleTimeout
	}
	c.poolMu.Lock()
	if c.closed || c.warm != nil {
		c.poolMu.Unlock()
		r.close()
		return
	}
	c.warm = r
	c.warmTimer = time.AfterFunc(idleTimeout, func() { c.reapWarm(r) })
	c.poolMu.Unlock()
}

func (r *codexRPC) drainStaleReads() error {
	if r.reads == nil {
		return nil
	}
	for {
		select {
		case res, ok := <-r.reads:
			if !ok {
				return r.closeError(nil)
			}
			if res.err != nil {
				return res.err
			}
		default:
			return nil
		}
	}
}

func (c *Codex) reapWarm(target *codexRPC) {
	c.poolMu.Lock()
	if c.warm == target {
		c.warm = nil
		c.warmTimer = nil
		c.poolMu.Unlock()
		target.close()
		return
	}
	c.poolMu.Unlock()
}

func (c *Codex) Models(ctx context.Context, _ string) ([]ModelInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.modelsMu.Lock()
	if c.modelsCache != nil && time.Since(c.modelsCachedAt) < codexModelsTTL {
		cached := cloneModelInfos(c.modelsCache)
		c.modelsMu.Unlock()
		return cached, nil
	}
	call := c.modelsFlight
	if call == nil {
		call = &modelCall{done: make(chan struct{})}
		c.modelsFlight = call
		go func() {
			fetchCtx, cancel := context.WithTimeout(c.life(), 15*time.Second)
			defer cancel()
			models, err := c.fetchModels(fetchCtx)
			c.modelsMu.Lock()
			if err == nil {
				c.modelsCache = cloneModelInfos(models)
				c.modelsCachedAt = time.Now()
			}
			call.models = models
			call.err = err
			c.modelsFlight = nil
			close(call.done)
			c.modelsMu.Unlock()
		}()
	}
	c.modelsMu.Unlock()

	select {
	case <-call.done:
		return cloneModelInfos(call.models), call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Codex) fetchModels(ctx context.Context) ([]ModelInfo, error) {
	retried := false
	for {
		r, err := c.checkout(ctx)
		if err != nil {
			return nil, err
		}
		models, err := c.fetchModelsOn(ctx, r)
		if r.reused && !retried && ctx.Err() == nil && codexTransportDead(err) {
			retried = true
			c.discard(r)
			continue
		}
		if err == nil && ctx.Err() == nil && !r.isClosed() {
			c.checkin(r)
		} else {
			c.discard(r)
		}
		return models, err
	}
}

func (c *Codex) fetchModelsOn(ctx context.Context, r *codexRPC) ([]ModelInfo, error) {
	turnDone := r.startTurn()
	stopWatch := r.watchContext(ctx, turnDone)
	defer func() {
		r.finishTurn(turnDone)
		stopWatch()
	}()
	finish := func(models []ModelInfo) ([]ModelInfo, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return models, nil
	}
	var models []ModelInfo
	params := codexParams{}
	seenCursor := make(map[string]struct{}, 2)
	for {
		var page struct {
			Data []struct {
				Model, DisplayName, DefaultReasoningEffort string
				SupportedReasoningEfforts                  []struct{ ReasoningEffort string }
				Hidden                                     bool
			}
			NextCursor string
		}
		if err := r.call("model/list", params, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			if !m.Hidden && m.Model != "" {
				info := ModelInfo{Provider: c.Name(), ID: m.Model, Label: m.DisplayName, DefaultEffort: m.DefaultReasoningEffort}
				for _, option := range m.SupportedReasoningEfforts {
					if option.ReasoningEffort != "" {
						info.ReasoningEfforts = append(info.ReasoningEfforts, option.ReasoningEffort)
					}
				}
				models = append(models, info)
			}
		}
		if page.NextCursor == "" {
			return finish(models)
		}
		if _, dup := seenCursor[page.NextCursor]; dup {
			// A repeated cursor would page forever.
			return finish(models)
		}
		seenCursor[page.NextCursor] = struct{}{}
		params["cursor"] = page.NextCursor
	}
}

func (c *Codex) Send(ctx context.Context, p SendParams, emit func(StreamEvent)) (string, string, []string, error) {
	if emit == nil {
		emit = func(StreamEvent) {}
	}
	retried := false
	for {
		r, err := c.checkout(ctx)
		if err != nil {
			return "", "", nil, err
		}
		emitted := false
		id, text, tools, err := c.sendOn(ctx, r, p, func(e StreamEvent) {
			emitted = true
			emit(e)
		})
		if r.reused && !retried && !emitted && ctx.Err() == nil && codexTransportDead(err) {
			retried = true
			c.discard(r)
			continue
		}
		if err == nil && ctx.Err() == nil && !r.isClosed() {
			c.checkin(r)
		} else {
			c.discard(r)
		}
		return id, text, tools, err
	}
}

func (c *Codex) sendOn(ctx context.Context, r *codexRPC, p SendParams, emit func(StreamEvent)) (string, string, []string, error) {
	turnDone := r.startTurn()
	stopWatch := r.watchContext(ctx, turnDone)
	defer func() {
		r.finishTurn(turnDone)
		stopWatch()
	}()

	var err error
	params := codexParams{"cwd": p.CWD, "sandbox": "danger-full-access", "approvalPolicy": "never", "modelProvider": "openai"}
	model, effort, _ := strings.Cut(p.Model, "#effort=")
	if model != "" && model != "default" {
		params["model"] = model
	}
	if mcpURL := strings.TrimSpace(p.MCPURL); mcpURL != "" {
		params["config"] = codexParams{
			"mcp_servers": codexParams{
				"acp-connector": codexParams{"url": mcpURL},
			},
		}
	}
	var session struct{ Thread struct{ ID string } }
	recovered := ""
	if p.SessionID != "" {
		params["threadId"] = p.SessionID
		params["excludeTurns"] = true
		// A thread can vanish (fresh ~/.codex, deleted or archived thread). Only
		// that specific error is safe to recover from by starting a new thread;
		// any other resume failure (transient server fault, thread busy in
		// another client) must surface, because silently starting a new thread
		// silently drops the conversation context.
		if err = r.call("thread/resume", params, &session); err != nil {
			if !codexThreadMissing(err) {
				return "", "", nil, err
			}
			// The vanished thread already saw everything up to the local synced
			// cursor. Re-inject that prefix from SQLite so starting over keeps
			// the conversation instead of silently dropping it.
			if p.RecoverContext != nil {
				recovered, err = p.RecoverContext()
				if err != nil {
					return "", "", nil, fmt.Errorf("rebuild Codex context: %w", err)
				}
			}
			delete(params, "threadId")
			delete(params, "excludeTurns")
			err = r.call("thread/start", params, &session)
		}
	} else {
		err = r.call("thread/start", params, &session)
	}
	if err != nil {
		return "", "", nil, err
	}
	id := session.Thread.ID
	if id == "" {
		return "", "", nil, errors.New("Codex returned an unexpected thread ID")
	}

	prompt := p.Prompt
	if recovered != "" {
		prompt = recovered + prompt
	}
	input := []codexParams{{"type": "text", "text": prompt}}
	for _, a := range p.Attachments {
		input = append(input, codexParams{"type": "localImage", "path": a.Path})
	}
	// A failed/idle status queued while resuming the thread describes the
	// previous turn; it must not be mistaken for this turn's terminal state.
	r.discardPreTurnTerminals("")
	var started struct{ Turn struct{ ID string } }
	turn := codexParams{"threadId": id, "input": input}
	if effort != "" {
		turn["effort"] = effort
	}
	if model != "" && model != "default" {
		turn["model"] = model
	}
	if err = r.call("turn/start", turn, &started); err != nil {
		return "", "", nil, err
	}
	if started.Turn.ID == "" {
		return "", "", nil, errors.New("Codex returned no turn ID")
	}
	// A stale idle/failure can also sit behind the resume response and ahead of
	// the turn/start response. Keep anything already belonging to this turn.
	r.discardPreTurnTerminals(started.Turn.ID)
	r.setTarget(id, started.Turn.ID)

	text, tools, err := c.stream(r, id, started.Turn.ID, func(e StreamEvent) { e.ThreadID = p.ThreadID; emit(e) })
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return id, text, tools, err
}

type codexTokens struct {
	InputTokens, OutputTokens, CachedInputTokens, CacheWriteInputTokens,
	ReasoningOutputTokens, TotalTokens int64
}

// codexItem is one item payload in the Codex item union. Missing fields simply
// decode empty.
type codexItem = struct {
	ID, Type, Text, Status, Command, Tool, Server, Query string
	Prompt, AgentPath, AgentThreadID                     string
	Kind                                                 string
	// Content and Summary are polymorphic: reasoning items carry []string,
	// userMessage content carries objects. Decode them per item type.
	Content, Summary  json.RawMessage
	ReceiverThreadIDs []string
	AgentsStates      map[string]struct{ Status, Message string }
	Changes           []struct{ Path string }
	Action            *struct{ Query, URL string }
	CommandActions    []struct{ Type, Command, Path, Query string }
}

// codexUpdate is the union of every notification payload stream reads. Missing
// fields simply decode empty.
type codexUpdate struct {
	ThreadID, TurnID, Delta, ItemID string
	Item                            codexItem
	Turn                            struct {
		ID, Status string
		Error      struct{ Message string }
		Items      []struct{ Type, ID, Text string }
	}
	TokenUsage struct {
		Last, Total        codexTokens
		ModelContextWindow int64
	}
	// thread/status/changed reports the thread lifecycle. Codex does not always
	// send turn/completed — an auth or transport failure ends here instead.
	Status struct{ Type string }
	// error notifications are retry progress ("Reconnecting… 2/5") until
	// willRetry goes false.
	Error      struct{ Message string }
	WillRetry  bool
	RateLimits codexRateLimits
}

type codexRateLimits struct {
	PlanType  string
	Primary   *codexRateWindow
	Secondary *codexRateWindow
}

type codexRateWindow struct {
	UsedPercent        int   `json:"usedPercent"`
	WindowDurationMins int64 `json:"windowDurationMins"`
	ResetsAt           int64 `json:"resetsAt"`
}

// codexThought buffers the reasoning text already streamed for one item.
// strings.Builder keeps many small deltas linear instead of repeatedly copying
// the growing string.
type codexThought struct {
	streamed strings.Builder
	summary  bool
}

type codexThoughts map[string]*codexThought

// delta records one streamed reasoning fragment. Raw text is ignored once the
// item has emitted a human-readable summary.
func (t codexThoughts) delta(id, delta string, summary bool) bool {
	if delta == "" {
		return false
	}
	item := t[id]
	if item == nil {
		item = &codexThought{}
		t[id] = item
	}
	if summary {
		item.summary = true
	} else if item.summary {
		return false
	}
	item.streamed.WriteString(delta)
	return true
}

// complete emits only the part of body that did not already stream and releases
// the item's buffer. The same reasoning arrives again on item/completed.
func (t codexThoughts) complete(id, body string) string {
	body = strings.TrimSpace(body)
	prior := t[id]
	delete(t, id)
	if body == "" {
		return ""
	}
	if prior == nil || prior.streamed.Len() == 0 {
		return body
	}
	streamed := prior.streamed.String()
	if strings.HasPrefix(body, streamed) {
		return body[len(streamed):]
	}
	return ""
}

func (c *Codex) stream(r *codexRPC, thread, turn string, emit func(StreamEvent)) (string, []string, error) {
	defer r.markDone()
	if emit == nil {
		emit = func(StreamEvent) {}
	}
	turnIdle := c.TurnIdleTimeout
	if turnIdle <= 0 {
		turnIdle = defaultTurnIdleTimeout
	}
	var text strings.Builder
	var tools []string
	var lastItem string
	var first, total codexTokens
	var window, used int64
	var haveUsage, usageEmitted bool
	var lastErr string
	// Codex reports idle *before* turn/completed. Ending the turn on idle would
	// report a following failed or interrupted completion as success, so idle
	// only arms a watchdog that bounds a turn which never sends one.
	idleSeen := false
	var idleTimer *time.Timer
	defer func() {
		if idleTimer != nil {
			idleTimer.Stop()
		}
	}()

	// Every terminal path — success, failure, interruption and cancellation —
	// ends here, so usage is published exactly once whenever the turn reported
	// it. Codex reports idle before turn/completed, so neither signal may own it.
	defer func() {
		if !haveUsage || usageEmitted {
			return
		}
		usageEmitted = true
		emit(StreamEvent{Type: EventUsage, Usage: &UsageInfo{
			Provider: "codex", Final: true,
			InputTokens:       total.InputTokens - first.InputTokens,
			OutputTokens:      total.OutputTokens - first.OutputTokens,
			CachedReadTokens:  total.CachedInputTokens - first.CachedInputTokens,
			CachedWriteTokens: total.CacheWriteInputTokens - first.CacheWriteInputTokens,
			ThoughtTokens:     total.ReasoningOutputTokens - first.ReasoningOutputTokens,
			TotalTokens:       total.TotalTokens - first.TotalTokens,
			ContextUsed:       used, ContextSize: window,
		}})
	}()

	// thought tracks what already streamed for one reasoning item, so the
	// completed item can only add content that was never emitted. Codex sends
	// the same reasoning as deltas and again on item/completed.
	thoughts := make(codexThoughts, 4)
	// childThreads maps spawned sub-agent thread IDs to their display title so
	// their item notifications can stream as native subagent tool updates
	// instead of leaking into the parent turn.
	childThreads := make(map[string]string)
	// activeMCP tracks in-flight parent MCP tool calls so long blocking calls
	// (delegate_task wait, wait_tasks, ask_question) do not trip TurnIdleTimeout.
	activeMCP := make(map[string]struct{})
	recordChild := func(id, title string) {
		if id == "" {
			return
		}
		if prev, ok := childThreads[id]; ok && prev != "subagent" && title == "subagent" {
			return
		}
		childThreads[id] = title
	}

	finish := func() (string, []string, error) {
		return text.String(), tools, nil
	}

	write := func(id, delta string) {
		if delta == "" {
			return
		}
		if text.Len() > 0 && lastItem != id {
			delta = "\n\n" + delta
		}
		lastItem = id
		text.WriteString(delta)
		emit(StreamEvent{Type: EventTextDelta, Text: delta})
	}

	// Read in a dedicated pump so the select loop can enforce a turn idle
	// timeout even while the reader is blocked waiting for the next record.
	frames := make(chan codexFrame)
	readErr := make(chan error, 1)
	stopPump := make(chan struct{})
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		for {
			f, err := r.nextStoppable(stopPump)
			if err != nil {
				if errors.Is(err, errCodexReadStopped) {
					return
				}
				select {
				case readErr <- err:
				case <-stopPump:
				}
				return
			}
			select {
			case frames <- f:
			case <-stopPump:
				return
			}
		}
	}()
	defer func() {
		close(stopPump)
		if r.reads != nil {
			<-pumpDone
		}
	}()

	idle := time.NewTimer(turnIdle)
	defer idle.Stop()

	for {
		select {
		case <-idle.C:
			if len(activeMCP) > 0 {
				idle.Reset(turnIdle)
				continue
			}
			r.closeStdin()
			_ = r.killGroup()
			return "", nil, fmt.Errorf("Codex turn idle for %s with no events", turnIdle)
		case err := <-readErr:
			// The watchdog (or the server) closed the stream after idle: the
			// streamed text is the answer unless a retryable error never cleared.
			if idleSeen && lastErr == "" {
				return finish()
			}
			if lastErr != "" {
				return "", nil, errors.New(lastErr)
			}
			return "", nil, err
		case f := <-frames:
			idle.Reset(turnIdle)
			switch f.Method {
			case "item/agentMessage/delta",
				"item/reasoning/summaryTextDelta",
				"item/reasoning/textDelta",
				"item/started", "item/completed",
				"thread/tokenUsage/updated",
				"thread/status/changed",
				"error",
				"turn/completed",
				"account/rateLimits/updated":
			default:
				continue
			}
			var u codexUpdate
			if err := json.Unmarshal(f.Params, &u); err != nil {
				return "", nil, err
			}
			if u.ThreadID != "" && u.ThreadID != thread {
				if childTitle, isChild := childThreads[u.ThreadID]; isChild {
					if f.Method == "item/started" || f.Method == "item/completed" {
						item := u.Item
						switch item.Type {
						case "commandExecution", "fileChange", "mcpToolCall", "webSearch":
							toolName, summary := codexToolDisplay(item)
							summary = truncateLine(summary, codexToolSummaryMax)
							status := "running"
							if f.Method == "item/completed" {
								status = firstNonEmpty(item.Status, "completed")
							}
							emit(StreamEvent{
								Type:     EventSubagent,
								Native:   true,
								ToolID:   u.ThreadID,
								ToolName: childTitle,
								Status:   "running",
								Summary:  truncateLine(toolName+": "+summary, codexSubagentMax),
								SubagentTool: &SubagentToolUpdate{
									ID:      item.ID,
									Name:    toolName,
									Status:  status,
									Summary: summary,
								},
							})
						}
					}
				}
				// Child notifications are surfaced only above; everything else
				// for a child thread (and all foreign threads) must not touch the
				// parent turn's text, tools, errors or completion state.
				continue
			}
			if u.TurnID != "" && u.TurnID != turn {
				continue
			}

			switch f.Method {
			case "item/agentMessage/delta":
				// Content means the retry succeeded; a stale "Reconnecting..." must
				// not fail the turn when the thread later reports idle.
				lastErr = ""
				write(u.ItemID, u.Delta)
			case "item/reasoning/summaryTextDelta":
				lastErr = ""
				if thoughts.delta(u.ItemID, u.Delta, true) {
					emit(StreamEvent{Type: EventThought, Text: u.Delta})
				}
			case "item/reasoning/textDelta":
				// Raw chain-of-thought is only a fallback: models that expose a
				// summary also emit it as summaryTextDelta, and showing both would
				// duplicate the thought.
				lastErr = ""
				if thoughts.delta(u.ItemID, u.Delta, false) {
					emit(StreamEvent{Type: EventThought, Text: u.Delta})
				}
			case "item/started", "item/completed":
				// An item frame is forward progress after a retryable error.
				lastErr = ""
				item := u.Item
				if item.Type == "mcpToolCall" && item.ID != "" {
					if f.Method == "item/started" {
						activeMCP[item.ID] = struct{}{}
					} else {
						delete(activeMCP, item.ID)
					}
				}
				switch item.Type {
				case "agentMessage":
					if f.Method == "item/completed" && lastItem != item.ID {
						write(item.ID, item.Text)
					}
				case "reasoning":
					if f.Method == "item/completed" {
						body := strings.Join(codexStrings(item.Summary), "\n\n")
						if strings.TrimSpace(body) == "" {
							body = strings.Join(codexStrings(item.Content), "\n\n")
						}
						// Deltas normally carry the whole body already; emit only
						// the tail if the completed item turns out longer. The
						// buffer is released whether or not anything remains.
						if rest := thoughts.complete(item.ID, body); rest != "" {
							emit(StreamEvent{Type: EventThought, Text: rest})
						}
					}
				case "collabAgentToolCall":
					// One call can address several agents; an agent's thread id is
					// the stable identity across the calls that drive it, so each
					// agent gets its own card.
					agentIDs := make([]string, 0, len(item.ReceiverThreadIDs))
					for _, id := range item.ReceiverThreadIDs {
						if id != "" {
							agentIDs = append(agentIDs, id)
						}
					}
					if len(agentIDs) == 0 {
						agentIDs = []string{item.ID}
					}
					title := firstNonEmpty(item.AgentPath, "subagent")
					for _, id := range item.ReceiverThreadIDs {
						recordChild(id, title)
					}
					for _, agentID := range agentIDs {
						// A completed collab tool call only means the call itself
						// finished (spawnAgent/sendInput); the subagent may still run.
						status := "running"
						summary := item.Prompt
						if state, ok := item.AgentsStates[agentID]; ok {
							if state.Status != "" {
								status = codexCollabStatus(state.Status)
							}
							summary = firstNonEmpty(state.Message, item.Prompt)
						}
						if status == "running" {
							switch {
							case item.Tool == "closeAgent" && item.Status == "completed":
								status = "done"
							case item.Status == "failed" || item.Status == "interrupted":
								status = codexCollabStatus(item.Status)
							}
						}
						emit(StreamEvent{
							Type:     EventSubagent,
							Native:   true,
							ToolID:   agentID,
							ToolName: title,
							Status:   status,
							Summary:  truncateLine(summary, codexSubagentMax),
						})
					}
				case "subAgentActivity":
					// Summary ends up as the mirror thread's assistant message, so
					// it must carry the prompt (if any), never the raw thread UUID.
					title := firstNonEmpty(item.AgentPath, "subagent")
					recordChild(item.AgentThreadID, title)
					emit(StreamEvent{
						Type:     EventSubagent,
						Native:   true,
						ToolID:   firstNonEmpty(item.AgentThreadID, item.ID),
						ToolName: title,
						Status:   codexActivityStatus(item.Kind),
						Summary:  truncateLine(item.Prompt, codexSubagentMax),
					})
				case "commandExecution", "fileChange", "mcpToolCall", "webSearch":
					toolName, summary := codexToolDisplay(item)
					summary = truncateLine(summary, codexToolSummaryMax)
					e := StreamEvent{Type: EventToolStart, ToolID: item.ID, ToolName: toolName, Summary: summary, Status: "running"}
					if f.Method == "item/completed" {
						e.Type = EventToolEnd
						e.Status = firstNonEmpty(item.Status, "completed")
						tools = append(tools, truncate(toolName+": "+summary, codexToolSummaryMax))
					}
					emit(e)
				}
			case "thread/tokenUsage/updated":
				usage := u.TokenUsage
				if !haveUsage {
					t, l := usage.Total, usage.Last
					first = codexTokens{
						InputTokens:           t.InputTokens - l.InputTokens,
						OutputTokens:          t.OutputTokens - l.OutputTokens,
						CachedInputTokens:     t.CachedInputTokens - l.CachedInputTokens,
						CacheWriteInputTokens: t.CacheWriteInputTokens - l.CacheWriteInputTokens,
						ReasoningOutputTokens: t.ReasoningOutputTokens - l.ReasoningOutputTokens,
						TotalTokens:           t.TotalTokens - l.TotalTokens,
					}
					haveUsage = true
				}
				total = usage.Total
				window = usage.ModelContextWindow
				used = usage.Last.TotalTokens
				emit(StreamEvent{Type: EventUsage, Usage: &UsageInfo{
					Provider:          "codex",
					Final:             false,
					InputTokens:       total.InputTokens - first.InputTokens,
					OutputTokens:      total.OutputTokens - first.OutputTokens,
					CachedReadTokens:  total.CachedInputTokens - first.CachedInputTokens,
					CachedWriteTokens: total.CacheWriteInputTokens - first.CacheWriteInputTokens,
					ThoughtTokens:     total.ReasoningOutputTokens - first.ReasoningOutputTokens,
					TotalTokens:       total.TotalTokens - first.TotalTokens,
					ContextUsed:       used,
					ContextSize:       window,
				}})
			case "account/rateLimits/updated":
				c.cacheQuota(codexQuotaFromSnapshot(u.RateLimits.PlanType, u.RateLimits.Primary, u.RateLimits.Secondary))
			case "error":
				if msg := strings.TrimSpace(u.Error.Message); msg != "" {
					lastErr = msg
				}
				if !u.WillRetry {
					if lastErr == "" {
						lastErr = "Codex reported an unrecoverable error"
					}
					return "", nil, errors.New(lastErr)
				}
			case "thread/status/changed":
				switch u.Status.Type {
				case "systemError":
					// The process stays alive after a fatal turn: waiting for a
					// turn/completed that will never arrive would hang the turn.
					return "", nil, fmt.Errorf("Codex turn failed: %s", firstNonEmpty(lastErr, "system error"))
				case "idle":
					if !idleSeen {
						idleSeen = true
						// turn/completed follows within milliseconds; this only fires
						// for a turn that will never send one, closing stdin so the
						// read loop cannot block forever.
						idleTimer = time.AfterFunc(codexIdleSettle, r.closeStdin)
					}
				}
			case "turn/completed":
				if u.Turn.ID != turn {
					continue
				}
				if u.Turn.Status == "interrupted" {
					return "", nil, context.Canceled
				}
				if u.Turn.Status != "completed" {
					return "", nil, fmt.Errorf("Codex turn %s: %s", u.Turn.Status, firstNonEmpty(u.Turn.Error.Message, lastErr))
				}
				if text.Len() == 0 {
					// No deltas (a resumed or replayed turn): the completed items are
					// authoritative.
					var parts []string
					for _, item := range u.Turn.Items {
						if item.Type == "agentMessage" && strings.TrimSpace(item.Text) != "" {
							parts = append(parts, item.Text)
						}
					}
					joined := strings.Join(parts, "\n\n")
					text.WriteString(joined)
					if joined != "" {
						emit(StreamEvent{Type: EventTextDelta, Text: joined})
					}
				}
				return finish()
			}
		}
	}
}

// codexThreadMissing reports the one resume failure that is safe to recover
// from: the saved thread no longer exists on disk. Verified message from CLI
// 0.164.0 is "no rollout found for thread id <id>". Broader phrases such as
// "does not exist" also describe a bad working directory or a malformed id and
// must surface instead of silently starting a fresh thread.
func codexThreadMissing(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "no rollout found for thread id")
}

// codexStrings decodes a JSON string array, tolerating the object arrays that
// userMessage content uses.
func codexStrings(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// codexToolDisplay normalizes one Codex tool item into the canonical tool name
// and human summary shared by parent tool events, persisted tool rows, and
// native subagent tool updates.
func codexToolDisplay(item codexItem) (toolName, summary string) {
	switch item.Type {
	case "commandExecution":
		command := codexShellCommand(item.Command)
		if command == "" {
			for _, action := range item.CommandActions {
				if command = firstNonEmpty(action.Command, action.Path, action.Query); command != "" {
					break
				}
			}
		}
		return "run_command", command
	case "fileChange":
		paths := make([]string, 0, len(item.Changes))
		seen := make(map[string]struct{}, len(item.Changes))
		for _, change := range item.Changes {
			path := strings.TrimSpace(change.Path)
			if path == "" {
				continue
			}
			if _, ok := seen[path]; ok {
				continue
			}
			seen[path] = struct{}{}
			paths = append(paths, path)
		}
		if len(paths) == 0 {
			return "edit_file", "Edit files"
		}
		return "edit_file", strings.Join(paths, ", ")
	case "mcpToolCall":
		if item.Server != "" && item.Tool != "" {
			return "call_mcp_tool", item.Server + "/" + item.Tool
		}
		return "call_mcp_tool", firstNonEmpty(item.Tool, item.Server)
	case "webSearch":
		query := item.Query
		if item.Action != nil {
			query = firstNonEmpty(item.Query, item.Action.Query, item.Action.URL)
		}
		return "web_search", firstNonEmpty(query, "Web search")
	}
	return item.Type, firstNonEmpty(item.Command, item.Tool, item.Type)
}

// codexShellCommand unwraps Codex's shell wrapper, keeping the inner command
// readable in tool summaries.
func codexShellCommand(command string) string {
	trimmed := strings.TrimSpace(command)
	for _, prefix := range []string{"/bin/zsh -lc ", "/bin/sh -c "} {
		if !strings.HasPrefix(trimmed, prefix) {
			continue
		}
		inner := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		if len(inner) >= 2 && inner[0] == '\'' && inner[len(inner)-1] == '\'' {
			inner = strings.ReplaceAll(inner[1:len(inner)-1], `'\''`, `'`)
		}
		if inner = strings.TrimSpace(inner); inner != "" {
			return inner
		}
	}
	return command
}

func codexCollabStatus(status string) string {
	switch status {
	case "completed":
		return "done"
	case "failed", "errored", "notFound":
		return "error"
	case "interrupted", "shutdown":
		return "cancelled"
	}
	return "running"
}

func codexActivityStatus(kind string) string {
	switch kind {
	case "completed":
		return "done"
	case "interrupted":
		return "cancelled"
	}
	return "running"
}

// cachedQuota returns a fresh successful snapshot or a negative-cache result
// without spawning a process.
func (c *Codex) cachedQuota(now time.Time) (*QuotaInfo, error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.quota != nil && now.Sub(c.quotaAt) < codexQuotaTTL {
		return cloneQuotaInfo(c.quota), nil, true
	}
	if !c.quotaNegUntil.IsZero() && now.Before(c.quotaNegUntil) {
		if c.quota != nil {
			// During an outage keep serving the last good snapshot.
			return cloneQuotaInfo(c.quota), nil, true
		}
		return nil, c.quotaNegErr, true
	}
	return nil, nil, false
}

func (c *Codex) markQuotaNegative(err error) {
	c.mu.Lock()
	c.quotaNegUntil = time.Now().Add(codexQuotaTTL)
	c.quotaNegErr = err
	c.mu.Unlock()
}

// PassiveQuota implements PassiveQuotaProvider. It returns the last known
// in-memory rate-limit snapshot without spawning a Codex app-server.
func (c *Codex) PassiveQuota() *QuotaInfo {
	return c.staleQuota()
}

// staleQuota returns the last good snapshot even after its cache TTL expired.
func (c *Codex) staleQuota() *QuotaInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cloneQuotaInfo(c.quota)
}

// Quota reports the ChatGPT rate-limit windows. A turn already streams this
// snapshot, so the drawer usually answers from cache instead of spawning a
// process. Concurrent callers share one detached probe: a cold app-server spawn
// after the idle reaper closed the warm process outlives the usage request's
// deadline, finishes in the background, and warms the cache for the next poll.
// Failures are negative-cached for codexQuotaTTL and fall back to the last good
// snapshot, so a broken or idle-reaped CLI degrades cleanly instead of blanking.
func (c *Codex) Quota(ctx context.Context) (*QuotaInfo, error) {
	if err := ctx.Err(); err != nil {
		if stale := c.staleQuota(); stale != nil {
			return stale, nil
		}
		return nil, err
	}
	if quota, err, ok := c.cachedQuota(time.Now()); ok {
		return quota, err
	}
	c.quotaFlight.run(ctx, c.life().Done(), codexQuotaProbeTimeout, func(probeCtx context.Context) {
		c.fetchQuota(probeCtx)
	})
	if quota, err, ok := c.cachedQuota(time.Now()); ok {
		return quota, err
	}
	if stale := c.staleQuota(); stale != nil {
		return stale, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

// fetchQuota performs one detached rate-limit probe, caching success or failure.
func (c *Codex) fetchQuota(ctx context.Context) {
	retried := false
	for {
		r, err := c.checkout(ctx)
		if err != nil {
			if ctx.Err() == nil {
				c.markQuotaNegative(err)
			}
			return
		}
		_, err = c.quotaOn(ctx, r)
		if r.reused && !retried && ctx.Err() == nil && codexTransportDead(err) {
			retried = true
			c.discard(r)
			continue
		}
		// Only return an already-warm process to the pool. A process cold-spawned
		// solely for a quota probe is discarded immediately so checking limits
		// never leaves an idle app-server resident in RAM.
		if r.reused && err == nil && ctx.Err() == nil && !r.isClosed() {
			c.checkin(r)
		} else {
			c.discard(r)
		}
		return
	}
}

func (c *Codex) quotaOn(ctx context.Context, r *codexRPC) (*QuotaInfo, error) {
	turnDone := r.startTurn()
	stopWatch := r.watchContext(ctx, turnDone)
	defer func() {
		r.finishTurn(turnDone)
		stopWatch()
	}()
	var out struct {
		RateLimits          codexRateLimits            `json:"rateLimits"`
		RateLimitsByLimitID map[string]codexRateLimits `json:"rateLimitsByLimitId"`
	}
	if err := r.call("account/rateLimits/read", codexParams{}, &out); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		c.markQuotaNegative(err)
		return nil, err
	}
	plan, primary, secondary := out.RateLimits.PlanType, out.RateLimits.Primary, out.RateLimits.Secondary
	if primary == nil && secondary == nil {
		// Map iteration is random, so the reported window would flip between
		// requests. Prefer the default "codex" bucket, then sorted keys.
		if preferred, ok := out.RateLimitsByLimitID["codex"]; ok && (preferred.Primary != nil || preferred.Secondary != nil) {
			plan, primary, secondary = preferred.PlanType, preferred.Primary, preferred.Secondary
		} else {
			keys := make([]string, 0, len(out.RateLimitsByLimitID))
			for key := range out.RateLimitsByLimitID {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			for _, key := range keys {
				limits := out.RateLimitsByLimitID[key]
				if limits.Primary != nil || limits.Secondary != nil {
					plan, primary, secondary = limits.PlanType, limits.Primary, limits.Secondary
					break
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	quota := codexQuotaFromSnapshot(plan, primary, secondary)
	if quota == nil {
		// Signed out or no rate-limit windows is not a missing model catalog;
		// cache the negative result so polls stay cheap and degrade cleanly.
		c.markQuotaNegative(nil)
		return nil, nil
	}
	c.cacheQuota(quota)
	return cloneQuotaInfo(quota), nil
}

func codexQuotaFromSnapshot(plan string, primary, secondary *codexRateWindow) *QuotaInfo {
	if primary == nil && secondary == nil {
		return nil
	}
	quota := &QuotaInfo{Provider: "codex", Plan: plan, Source: "live", FetchedAt: time.Now().UnixMilli()}
	add := func(window *codexRateWindow) {
		if window == nil {
			return
		}
		used := float64(window.UsedPercent)
		windowMs := int64(0)
		if window.ResetsAt > 0 {
			// Codex reports unix seconds; the UI compares against Date.now().
			windowMs = window.ResetsAt * 1000
		}
		quota.Windows = append(quota.Windows, quotaWindowFromPercent(codexWindowLabel(window.WindowDurationMins), used, used >= 100, windowMs))
	}
	add(primary)
	add(secondary)
	return quota
}

func codexWindowLabel(minutes int64) string {
	switch {
	case minutes <= 0:
		return "Rolling"
	case minutes%1440 == 0:
		return fmt.Sprintf("%dd", minutes/1440)
	case minutes%60 == 0:
		return fmt.Sprintf("%dh", minutes/60)
	default:
		return fmt.Sprintf("%dm", minutes)
	}
}

func (c *Codex) cacheQuota(quota *QuotaInfo) {
	if quota == nil {
		return
	}
	c.mu.Lock()
	c.quota = quota
	c.quotaAt = time.Now()
	c.quotaNegUntil = time.Time{}
	c.quotaNegErr = nil
	c.mu.Unlock()
}
