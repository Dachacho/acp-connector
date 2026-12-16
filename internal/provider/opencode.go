package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// errProviderClosed is returned when work is attempted on a closed provider.
var errProviderClosed = errors.New("provider: closed")

// errOpenCodeStreamDown means the shared /api/event stream could not connect,
// so a prompt would run with no visible output.
var errOpenCodeStreamDown = errors.New("opencode: event stream is not connected; check that opencode serve is running and reachable")

// ErrNoModels reports that the OpenCode server exposed no chat models. It is
// returned while the server is still booting or signed out, so callers can
// serve their own fallback list and keep the UI retrying instead of treating
// a two-model placeholder as the real catalog.
var ErrNoModels = errors.New("opencode: no models available")

// defaultTurnIdleTimeout bounds how long a turn may go without a single stream
// event. A lost terminal event can therefore never wedge a thread forever.
const defaultTurnIdleTimeout = 4 * time.Minute

// openCodeTurnSilentCap bounds how far a still-working but silent turn may
// extend the idle window. OpenCode emits nothing between session.tool.called
// and the tool's terminal event, and reasoning-only stretches can be silent
// too, so a long build or a slow model would otherwise be mistaken for a
// wedged turn and aborted after four silent minutes.
const openCodeTurnSilentCap = 30 * time.Minute

// openCodeCancelDrain bounds how long a cancelled run may take to report its
// terminal event before the turn is released anyway. It is short: the
// interrupt was already sent, and a wedged server must not hold the thread.
const openCodeCancelDrain = 3 * time.Second

// OpenCodeConfig configures the OpenCode v2 HTTP/SSE adapter.
type OpenCodeConfig struct {
	BaseURL    string
	Password   string
	HTTPClient *http.Client
	// TurnIdleTimeout aborts a turn that receives no events for this long.
	// Defaults to 4m; tests inject short values.
	TurnIdleTimeout time.Duration
	// ConnectWait bounds how long a turn waits for the shared event stream
	// before failing. Defaults to openCodeConnectWait; tests inject short values.
	ConnectWait time.Duration
	// QuotaTTL bounds how long a successful quota snapshot is reused. Negative
	// or error results use QuotaErrorTTL. Both default to 60s/30s.
	QuotaTTL      time.Duration
	QuotaErrorTTL time.Duration
	// QuotaTimeout bounds one quota request. Defaults to 4s.
	QuotaTimeout time.Duration
	// Now is the clock used by the quota cache; tests inject a fixed clock so
	// cache expiry is deterministic without sleeping.
	Now func() time.Time
}

// OpenCodeProvider talks to a running `opencode serve` instance over the v2
// HTTP API (see docs/PROTOCOL.md). A single shared SSE subscriber on
// GET /api/event fans events out to active turns by data.sessionID.
type OpenCodeProvider struct {
	baseURL        string
	password       string
	client         *http.Client
	turnIdle       time.Duration
	connectTimeout time.Duration
	// cancelDrain bounds the wait for an aborted run's terminal event.
	cancelDrain time.Duration

	mu        sync.Mutex
	broker    *sessionBroker[openCodeEvent]
	runCancel context.CancelFunc
	closed    bool
	closedCh  chan struct{}

	// connected reports whether the shared SSE stream is live; connectWait is
	// closed when it becomes live so a turn can prompt only after subscribing
	// to a connected stream. everConnected distinguishes a reconnect (which
	// may have missed a terminal event) from the first connection.
	connected     bool
	everConnected bool
	connectWait   chan struct{}

	startOnce sync.Once
	startErr  error
	wg        sync.WaitGroup

	// pendingForms maps a Form API form id to the session and field metadata a
	// later AnswerQuestion needs. It outlives a single Send because a turn may
	// still be waiting on the user when the orchestrator receives the answer.
	pendingForms map[string]openCodePendingForm

	// Quota snapshot caching. quotaNegUntil holds a negative-cache deadline
	// after a failed or empty fetch so repeated usage polls stay cheap.
	quotaTTL      time.Duration
	quotaErrorTTL time.Duration
	quotaTimeout  time.Duration
	now           func() time.Time
	quotaMu       sync.Mutex
	quotaCache    *QuotaInfo
	quotaCachedAt time.Time
	quotaNegUntil time.Time
	quotaFlight   quotaFlight

	// modelsMu guards the short-lived model catalog cache and the in-flight
	// probes shared so /api/models bursts hit the server once. The catalog is
	// location-scoped, so the single cache entry remembers its directory and
	// probes are keyed by directory (entries live only while in flight).
	modelsMu       sync.Mutex
	modelsCache    []ModelInfo
	modelsCacheCWD string
	modelsCachedAt time.Time
	modelsFlights  map[string]*modelCall
}

// newOpenCodeTransport is the pooled transport for the local OpenCode server.
// The default transport keeps only 2 idle connections per host; with the SSE
// stream pinning one, concurrent prompt/message/model calls from parallel
// turns would keep dialing and tearing down loopback connections.
func newOpenCodeTransport() *http.Transport {
	var t *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		t = base.Clone()
	} else {
		t = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	t.MaxIdleConns = 32
	t.MaxIdleConnsPerHost = 16
	t.IdleConnTimeout = 90 * time.Second
	return t
}

// drainLimit bounds how much of an unread response body is discarded so the
// keep-alive connection can be reused; anything longer is cheaper to redial.
const drainLimit = 64 * 1024

// maxOpenCodeResponseBytes caps a non-streaming JSON reply from the OpenCode
// server. A rogue local listener on the configured port must not be able to
// make the daemon buffer an unbounded body. SSE streams are not affected.
const maxOpenCodeResponseBytes = 16 << 20

var errOpenCodeResponseTooLarge = errors.New("response body exceeds limit")

// drainBody consumes what is left of a small response body so net/http can
// return its connection to the idle pool.
func drainBody(body io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, drainLimit))
}

// NewOpenCode returns an adapter for the OpenCode server at cfg.BaseURL.
func NewOpenCode(cfg OpenCodeConfig) *OpenCodeProvider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Transport: newOpenCodeTransport()}
	}
	turnIdle := cfg.TurnIdleTimeout
	if turnIdle <= 0 {
		turnIdle = defaultTurnIdleTimeout
	}
	quotaTTL := cfg.QuotaTTL
	if quotaTTL <= 0 {
		quotaTTL = 60 * time.Second
	}
	quotaErrorTTL := cfg.QuotaErrorTTL
	if quotaErrorTTL <= 0 {
		quotaErrorTTL = 30 * time.Second
	}
	quotaTimeout := cfg.QuotaTimeout
	if quotaTimeout <= 0 {
		quotaTimeout = 4 * time.Second
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &OpenCodeProvider{
		baseURL:        base,
		password:       cfg.Password,
		client:         client,
		turnIdle:       turnIdle,
		connectTimeout: cfg.ConnectWait,
		cancelDrain:    openCodeCancelDrain,
		broker:         newSessionBroker[openCodeEvent](),
		closedCh:       make(chan struct{}),
		connectWait:    make(chan struct{}),
		pendingForms:   make(map[string]openCodePendingForm),
		quotaTTL:       quotaTTL,
		quotaErrorTTL:  quotaErrorTTL,
		quotaTimeout:   quotaTimeout,
		now:            now,
	}
}

// Name implements Provider.
func (o *OpenCodeProvider) Name() string { return "opencode" }

// Capabilities implements CapableProvider.
func (o *OpenCodeProvider) Capabilities() Capabilities {
	return Capabilities{
		SupportsMCP:        false,
		PersistentSessions: true,
		SupportsImages:     true,
	}
}

// openCodeHTTPError is a non-2xx response from the OpenCode HTTP API. The
// typed status lets callers distinguish a vanished session (404) from other
// failures without parsing the error string.
type openCodeHTTPError struct {
	Method     string
	Path       string
	Status     string
	Body       string
	StatusCode int
}

func (e *openCodeHTTPError) Error() string {
	return fmt.Sprintf("opencode: %s %s: %s: %s", e.Method, e.Path, e.Status, e.Body)
}

// isOpenCodeNotFound reports whether err is an HTTP 404 from the OpenCode API.
func isOpenCodeNotFound(err error) bool {
	var httpErr *openCodeHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound
}

// start launches the shared SSE subscriber. It is idempotent and is also
// called lazily by Send.
func (o *OpenCodeProvider) start(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	o.startOnce.Do(func() {
		o.mu.Lock()
		if o.closed {
			o.mu.Unlock()
			o.startErr = errProviderClosed
			return
		}
		streamCtx, cancel := context.WithCancel(context.Background())
		o.runCancel = cancel
		o.wg.Add(1)
		o.mu.Unlock()

		go o.streamLoop(streamCtx)
	})
	return o.startErr
}

// Close stops the SSE subscriber and waits for it to exit.
func (o *OpenCodeProvider) Close() error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true
	cancel := o.runCancel
	o.runCancel = nil
	o.mu.Unlock()

	close(o.closedCh)
	if cancel != nil {
		cancel()
	}
	o.wg.Wait()
	return nil
}

func (o *OpenCodeProvider) applyAuth(req *http.Request) {
	if o.password != "" {
		req.SetBasicAuth("opencode", o.password)
	}
}

func (o *OpenCodeProvider) request(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.baseURL+path, reader)
	if err != nil {
		return err
	}
	o.applyAuth(req)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := o.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		drainBody(resp.Body)
		return &openCodeHTTPError{
			Method:     method,
			Path:       path,
			Status:     resp.Status,
			Body:       strings.TrimSpace(string(msg)),
			StatusCode: resp.StatusCode,
		}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxOpenCodeResponseBytes))
		return nil
	}
	// Buffer the capped body so an oversized reply is rejected as a whole
	// instead of failing mid-decode with a truncated-JSON error.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxOpenCodeResponseBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxOpenCodeResponseBytes {
		return fmt.Errorf("opencode: %s %s: %w (limit %d bytes)", method, path, errOpenCodeResponseTooLarge, maxOpenCodeResponseBytes)
	}
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// unwrapData peels the optional `{"data": ...}` envelope every v2 endpoint
// adds, returning the inner payload when present.
func unwrapData(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil && len(envelope.Data) > 0 {
		return envelope.Data
	}
	return raw
}

var openCodeToolArgKeys = []string{"description", "command", "cmd", "path", "filePath", "pattern", "query"}

func summarizeToolInput(raw json.RawMessage) string {
	var args map[string]any
	summary := ""
	if len(raw) > 0 && json.Unmarshal(raw, &args) == nil {
		summary = summarizeToolArgs(args, openCodeToolArgKeys...)
	}
	if summary == "" {
		summary = truncateLine(string(raw), 160)
	}
	return summary
}

// summarizeToolArgs picks the first non-empty string value among keys.
func summarizeToolArgs(args map[string]any, keys ...string) string {
	if value := argString(args, keys...); value != "" {
		return truncateLine(value, 160)
	}
	return ""
}

// toolCompletionLineRunes is the widest summary any toolCompletionLine
// caller keeps (they all truncate the "name: line" result to 200 runes).
const toolCompletionLineRunes = 200

// toolCompletionLine picks the first non-empty one-line summary for a tool
// completion, falling back to a stable placeholder. A long line is returned
// as an exact prefix of its oneLine form, long enough that the callers'
// truncate(…, 200) is unchanged, so a multi-megabyte tool output is never
// collapsed in full.
func toolCompletionLine(values ...string) string {
	for _, value := range values {
		if line := oneLinePrefix(value, toolCompletionLineRunes); line != "" {
			return line
		}
	}
	return "no output"
}

// firstContentText returns the first text part from a tool result payload.
// Decoding is lenient because `content` is optional and may be absent or
// shaped differently across server versions.
func firstContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	for _, part := range parts {
		if part.Text != "" {
			return part.Text
		}
	}
	return ""
}

// openCodeErrorText renders an error field that may be a string or an object
// (for example `{"name":"APIError","message":"boom"}`).
func openCodeErrorText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	var obj struct {
		Message string `json:"message"`
		Name    string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return strings.TrimSpace(firstNonEmpty(obj.Message, obj.Name))
	}
	var value any
	if err := json.Unmarshal(raw, &value); err == nil {
		return strings.TrimSpace(fmt.Sprint(value))
	}
	return ""
}

// openCodeToolName names a live tool call. The v2 event carries no tool name;
// when the server does not add one, infer a stable label from the input keys
// instead of showing every call as "tool".
func openCodeToolName(name string, input json.RawMessage) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	var args map[string]any
	if len(input) == 0 || json.Unmarshal(input, &args) != nil {
		return "tool"
	}
	switch {
	case argString(args, "command", "cmd") != "":
		return "bash"
	case argString(args, "filePath", "file_path", "path") != "":
		return "file"
	case argString(args, "pattern") != "":
		return "grep"
	case argString(args, "query") != "":
		return "search"
	case argString(args, "url", "URL") != "":
		return "fetch"
	default:
		return "tool"
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// oneLine collapses every whitespace run to one space and trims the ends,
// exactly like strings.Join(strings.Fields(s), " "). Text that is already a
// single clean line (most summaries) is returned without allocating.
func oneLine(s string) string {
	if isOneLine(s) {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

// isOneLine reports whether oneLine(s) == s.
func isOneLine(s string) bool {
	prevSpace := true // a leading space is not clean
	for _, r := range s {
		if unicode.IsSpace(r) {
			if prevSpace || r != ' ' {
				return false
			}
			prevSpace = true
			continue
		}
		prevSpace = false
	}
	return !prevSpace || s == ""
}

// oneLinePrefix returns oneLine(s) when it has at most max runes, and
// otherwise an exact prefix of oneLine(s) with max+1 runes. truncate(x, n) for
// any n <= max (and any prefix prepended to x) is therefore unchanged, while
// only the head of a huge s is scanned.
func oneLinePrefix(s string, max int) string {
	out := 0
	pendingSpace := false
	clean := true // s is already its own oneLine form so far
	prevSpace := true
	for i, r := range s {
		if unicode.IsSpace(r) {
			if prevSpace || r != ' ' {
				clean = false
			}
			prevSpace = true
			pendingSpace = out > 0
			continue
		}
		prevSpace = false
		if pendingSpace {
			out++
			pendingSpace = false
		}
		out++
		if out > max {
			_, size := utf8.DecodeRuneInString(s[i:])
			if clean {
				return s[:i+size]
			}
			return strings.Join(strings.Fields(s[:i+size]), " ")
		}
	}
	if clean && (!prevSpace || s == "") {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

// truncateLine is truncate(oneLine(s), n) without collapsing all of s.
func truncateLine(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= 4*n {
		// Short input: one Fields pass beats the bounded rune scan.
		return truncate(oneLine(s), n)
	}
	return truncate(oneLinePrefix(s, n), n)
}

// truncate cuts s to n runes, ending in "..." when it was longer. Strings
// that fit are returned as is without counting into a []rune copy.
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n || utf8.RuneCountInString(s) <= n {
		return s
	}
	keep := n
	if n > 3 {
		keep = n - 3
	}
	if !utf8.ValidString(s) {
		// []rune maps every invalid byte to U+FFFD; keep that exact output.
		runes := []rune(s)
		if n <= 3 {
			return string(runes[:n])
		}
		return string(runes[:keep]) + "..."
	}
	cut := 0
	for i := range s {
		if keep == 0 {
			cut = i
			break
		}
		keep--
	}
	if n <= 3 {
		return s[:cut]
	}
	return s[:cut] + "..."
}
