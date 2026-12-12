package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// errProviderClosed is returned when work is attempted on a closed provider.
var errProviderClosed = errors.New("provider: closed")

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
	baseURL  string
	password string
	client   *http.Client
	turnIdle time.Duration

	mu        sync.Mutex
	subs      map[string]map[uint64]chan openCodeEvent
	nextSubID uint64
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
}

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

// openCodeForm mirrors Form.Info from the OpenCode v2 Form API.
type openCodeForm struct {
	ID        string              `json:"id"`
	SessionID string              `json:"sessionID"`
	Title     string              `json:"title"`
	Fields    []openCodeFormField `json:"fields"`
}

// openCodeFormField mirrors Form.Field.
type openCodeFormField struct {
	Key         string               `json:"key"`
	Title       string               `json:"title"`
	Description string               `json:"description"`
	Type        string               `json:"type"`
	Hidden      bool                 `json:"hidden"`
	Required    bool                 `json:"required"`
	Custom      bool                 `json:"custom"`
	Options     []openCodeFormOption `json:"options"`
}

// openCodeFormOption mirrors Form.Option.
type openCodeFormOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

// openCodePendingForm is the in-memory form metadata AnswerQuestion needs. It
// stores the exact session id so an answer works on the first turn, before the
// orchestrator has persisted OpenCodeSessionID.
type openCodePendingForm struct {
	SessionID string
	Fields    []openCodePendingField
}

// openCodePendingField maps one visible form field to the question item shown
// in the UI and remembers how to turn a display label back into its wire value.
type openCodePendingField struct {
	Key       string
	Type      string
	Prompt    string
	Options   []string
	ByDisplay map[string]string
}

// eventReconnected is delivered to active turns when the shared SSE stream
// reconnects. Events emitted while it was down are lost, so the turn
// reconciles against the persisted message list instead of waiting forever.
const eventReconnected = "__reconnected"

// partKey identifies one assistant text part. OpenCode may stream several
// parts per message and their deltas interleave, so text is accumulated per
// part and joined in first-seen order.
type partKey struct {
	message string
	ordinal int
}

// openCodeStreamState accumulates the display state of one OpenCode session
// stream. Send (a driven turn) and WatchSession (a mirrored child session) both
// use it, so the wire is translated identically in both paths.
type openCodeStreamState struct {
	parts          map[partKey]string
	order          []partKey
	summaries      []string
	startSummaries map[string]string
	toolNames      map[string]string
}

func newOpenCodeStreamState() *openCodeStreamState {
	return &openCodeStreamState{
		parts:          make(map[partKey]string),
		startSummaries: make(map[string]string),
		toolNames:      make(map[string]string),
	}
}

func (st *openCodeStreamState) setPart(key partKey, text string) {
	if _, ok := st.parts[key]; !ok {
		st.order = append(st.order, key)
	}
	st.parts[key] = text
}

func (st *openCodeStreamState) joinParts() string {
	var b strings.Builder
	for _, key := range st.order {
		b.WriteString(st.parts[key])
	}
	return b.String()
}

// NewOpenCode returns an adapter for the OpenCode server at cfg.BaseURL.
func NewOpenCode(cfg OpenCodeConfig) *OpenCodeProvider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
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
		baseURL:       base,
		password:      cfg.Password,
		client:        client,
		turnIdle:      turnIdle,
		subs:          make(map[string]map[uint64]chan openCodeEvent),
		closedCh:      make(chan struct{}),
		connectWait:   make(chan struct{}),
		pendingForms:  make(map[string]openCodePendingForm),
		quotaTTL:      quotaTTL,
		quotaErrorTTL: quotaErrorTTL,
		quotaTimeout:  quotaTimeout,
		now:           now,
	}
}

// Name implements Provider.
func (o *OpenCodeProvider) Name() string { return "opencode" }

// Start launches the shared SSE subscriber. It is idempotent and is also
// called lazily by Send.
func (o *OpenCodeProvider) Start(ctx context.Context) error {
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
		return fmt.Errorf("opencode: %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// Models returns every chat model the running OpenCode server offers.
//
// The v2 server exposes the authoritative list on GET /api/model (an array of
// `{id, modelID, providerID, type, name, ...}` inside a `data` envelope), not on
// /api/provider, which only lists provider settings. /api/provider is still
// consulted for display names and for legacy servers that embed a `models`
// map. Results put `opencode-go` first, keep human labels, and disambiguate
// same-named models from different providers. When the server is unreachable
// or exposes nothing, it returns ErrNoModels so the caller can fall back and
// flag the list as provisional.
func (o *OpenCodeProvider) Models(ctx context.Context, cwd string) ([]ModelInfo, error) {
	type candidate struct {
		providerID    string // upstream provider, e.g. opencode-go
		providerLabel string // friendly provider name, e.g. OpenCode Go
		id            string // full ref, e.g. opencode-go/deepseek-v4.1-flash
		label         string
		isDefault     bool
	}

	candidates := make([]candidate, 0, 64)
	seen := make(map[string]bool)
	providerNames := make(map[string]string)

	add := func(providerID, modelID, name, providerLabel string) {
		providerID = strings.TrimSpace(providerID)
		modelID = strings.TrimSpace(modelID)
		if modelID == "" {
			return
		}
		id := modelID
		if providerID != "" {
			id = providerID + "/" + modelID
		}
		if seen[id] {
			return
		}
		seen[id] = true

		label := strings.TrimSpace(name)
		if label == "" {
			label = modelID
		}
		if providerLabel == "" {
			providerLabel = openCodeProviderLabel(providerID)
		}
		candidates = append(candidates, candidate{
			providerID:    providerID,
			providerLabel: providerLabel,
			id:            id,
			label:         label,
		})
	}

	// 1. Provider settings supply human display names (and, on some server
	// versions, an embedded models map).
	var rawProviders json.RawMessage
	if err := o.request(ctx, http.MethodGet, "/api/provider", nil, &rawProviders); err == nil {
		for _, p := range parseOpenCodeProviders(rawProviders) {
			if p.ID == "" {
				continue
			}
			providerNames[p.ID] = firstNonEmpty(p.Name, p.ID)
			for _, m := range parseOpenCodeModels(p.Models) {
				add(p.ID, m.id, m.name, p.Name)
			}
		}
	}

	// 2. The authoritative chat-model list. The server can answer `data: []`
	// for a directory it has not indexed (see docs/PROTOCOL.md), so retry
	// without the location filter to get the global catalog.
	modelEntries := func(query string) []openCodeModelInfo {
		var raw json.RawMessage
		if err := o.request(ctx, http.MethodGet, "/api/model"+query, nil, &raw); err != nil {
			return nil
		}
		return parseOpenCodeModelList(raw)
	}
	locationQuery := ""
	if cwd != "" {
		locationQuery = "?" + url.Values{"location[directory]": []string{cwd}}.Encode()
	}
	entries := modelEntries(locationQuery)
	if len(entries) == 0 && locationQuery != "" {
		entries = modelEntries("")
	}
	for _, m := range entries {
		if m.kind != "" && m.kind != "chat" {
			continue // embeddings, decision models, ... are not chat models
		}
		if m.enabled != nil && !*m.enabled {
			continue
		}
		add(m.providerID, m.id, m.name, providerNames[m.providerID])
	}

	// 3. Make sure the active default is selectable even if the lists above
	// omitted it (for example when /api/model answers with an empty array).
	defaultPath := "/api/model/default"
	if cwd != "" {
		defaultPath += "?" + url.Values{"location[directory]": []string{cwd}}.Encode()
	}
	defaultID := ""
	var rawDefault json.RawMessage
	if err := o.request(ctx, http.MethodGet, defaultPath, nil, &rawDefault); err == nil {
		providerID, modelID := parseDefaultModel(rawDefault)
		add(providerID, modelID, "", providerNames[providerID])
		switch {
		case providerID != "" && modelID != "":
			defaultID = providerID + "/" + modelID
		case modelID != "":
			defaultID = modelID
		}
	}
	if defaultID != "" {
		for i := range candidates {
			if candidates[i].id == defaultID {
				candidates[i].isDefault = true
			}
		}
	}

	if len(candidates) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, ErrNoModels
	}

	// Same display name under two providers (e.g. opencode-go vs opencode):
	// prefix the provider so the picker shows two distinct rows.
	labelUses := make(map[string]int, len(candidates))
	for _, c := range candidates {
		labelUses[strings.ToLower(c.label)]++
	}

	models := make([]ModelInfo, 0, len(candidates))
	for _, c := range candidates {
		label := c.label
		if labelUses[strings.ToLower(c.label)] > 1 {
			label = c.providerLabel + " · " + label
		}
		models = append(models, ModelInfo{Provider: "opencode", ID: c.id, Label: label})
	}

	byID := make(map[string]candidate, len(candidates))
	for _, c := range candidates {
		byID[c.id] = c
	}
	sort.SliceStable(models, func(i, j int) bool {
		ci, cj := byID[models[i].ID], byID[models[j].ID]
		ri, rj := openCodeProviderRank(ci.providerID), openCodeProviderRank(cj.providerID)
		if ri != rj {
			return ri < rj
		}
		if ci.providerID != cj.providerID {
			return ci.providerID < cj.providerID
		}
		if ci.isDefault != cj.isDefault {
			return ci.isDefault // the active default leads its provider group
		}
		li, lj := strings.ToLower(models[i].Label), strings.ToLower(models[j].Label)
		if li != lj {
			return li < lj
		}
		return models[i].ID < models[j].ID
	})
	return models, nil
}

// openCodeProviderRank orders upstream providers in the picker: the primary
// OpenCode Go subscription first, then the free OpenCode API key, then rest.
func openCodeProviderRank(providerID string) int {
	switch strings.ToLower(strings.TrimSpace(providerID)) {
	case "opencode-go":
		return 0
	case "opencode":
		return 1
	case "":
		return 3
	default:
		return 2
	}
}

// openCodeProviderLabel renders a friendly upstream provider name.
func openCodeProviderLabel(providerID string) string {
	switch strings.ToLower(strings.TrimSpace(providerID)) {
	case "opencode-go":
		return "OpenCode Go"
	case "opencode":
		return "OpenCode API"
	}
	if strings.TrimSpace(providerID) == "" {
		return "OpenCode"
	}
	return providerID
}

// openCodeQuotaWindow mirrors one percentage window under data.go.
type openCodeQuotaWindow struct {
	Percent  float64 `json:"percent"`
	Limited  bool    `json:"limited"`
	ResetsAt int64   `json:"resetsAt"`
}

// openCodeUsageLimits mirrors GET /api/experimental/usage/limits.
type openCodeUsageLimits struct {
	Workspace struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		UsageURL string `json:"usageURL"`
	} `json:"workspace"`
	Go *struct {
		Rolling *openCodeQuotaWindow `json:"rolling"`
		Weekly  *openCodeQuotaWindow `json:"weekly"`
		Monthly *openCodeQuotaWindow `json:"monthly"`
	} `json:"go"`
	Budgets []struct {
		ID       string  `json:"id"`
		Limit    float64 `json:"limit"`
		Spent    float64 `json:"spent"`
		ResetsAt int64   `json:"resetsAt"`
	} `json:"budgets"`
}

// Quota implements QuotaProvider. It reads the OpenCode Go subscription limits
// from the local server, caching a successful snapshot for QuotaTTL and a
// negative result for QuotaErrorTTL. A signed-out server (data: null) or an
// unavailable endpoint degrades to nil without failing the usage API.
func (o *OpenCodeProvider) Quota(ctx context.Context) (*QuotaInfo, error) {
	now := o.now()

	o.quotaMu.Lock()
	if o.quotaCache != nil && now.Sub(o.quotaCachedAt) < o.quotaTTL {
		cached := cloneQuotaInfo(o.quotaCache)
		o.quotaMu.Unlock()
		return cached, nil
	}
	if !o.quotaNegUntil.IsZero() && now.Before(o.quotaNegUntil) {
		// During an upstream outage keep serving the last good snapshot.
		cached := cloneQuotaInfo(o.quotaCache)
		o.quotaMu.Unlock()
		return cached, nil
	}
	o.quotaMu.Unlock()

	info, err := o.fetchQuota(ctx, now)
	if err != nil {
		if ctx.Err() != nil {
			// A caller-cancelled request must not poison the cache.
			return nil, nil
		}
		o.quotaMu.Lock()
		o.quotaNegUntil = o.now().Add(o.quotaErrorTTL)
		cached := cloneQuotaInfo(o.quotaCache)
		o.quotaMu.Unlock()
		return cached, nil
	}
	if info == nil {
		// Signed out or no data: cache the absence so repeated polls are cheap.
		o.quotaMu.Lock()
		o.quotaNegUntil = o.now().Add(o.quotaErrorTTL)
		o.quotaMu.Unlock()
		return nil, nil
	}

	o.quotaMu.Lock()
	o.quotaCache = info
	o.quotaCachedAt = now
	o.quotaNegUntil = time.Time{}
	copied := cloneQuotaInfo(info)
	o.quotaMu.Unlock()
	return copied, nil
}

// fetchQuota performs one bounded request and maps the wire payload.
func (o *OpenCodeProvider) fetchQuota(ctx context.Context, now time.Time) (*QuotaInfo, error) {
	reqCtx, cancel := context.WithTimeout(ctx, o.quotaTimeout)
	defer cancel()

	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := o.request(reqCtx, http.MethodGet, "/api/experimental/usage/limits", nil, &envelope); err != nil {
		return nil, err
	}
	raw := bytes.TrimSpace(envelope.Data)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var limits openCodeUsageLimits
	if err := json.Unmarshal(raw, &limits); err != nil {
		return nil, err
	}

	info := &QuotaInfo{
		Provider:  "opencode",
		Source:    "live",
		UsageURL:  strings.TrimSpace(limits.Workspace.UsageURL),
		Plan:      strings.TrimSpace(limits.Workspace.Name),
		FetchedAt: now.UnixMilli(),
	}
	if limits.Go != nil {
		info.Plan = "OpenCode Go"
		add := func(label string, window *openCodeQuotaWindow) {
			if window == nil {
				return
			}
			info.Windows = append(info.Windows,
				quotaWindowFromPercent(label, window.Percent, window.Limited, window.ResetsAt))
		}
		add("Rolling", limits.Go.Rolling)
		add("Weekly", limits.Go.Weekly)
		add("Monthly", limits.Go.Monthly)
	}
	for _, budget := range limits.Budgets {
		info.Budgets = append(info.Budgets, QuotaBudget{
			ID:       strings.TrimSpace(budget.ID),
			LimitUSD: budget.Limit,
			SpentUSD: budget.Spent,
			ResetsAt: budget.ResetsAt,
		})
	}
	if info.Plan == "" && len(info.Windows) == 0 && len(info.Budgets) == 0 && info.UsageURL == "" {
		return nil, nil
	}
	return info, nil
}

// Send creates/selects a session, streams the turn's SSE events, and returns
// when the turn reaches a terminal execution event.
func (o *OpenCodeProvider) Send(ctx context.Context, p SendParams, emit func(StreamEvent)) (string, string, []string, error) {
	o.mu.Lock()
	closed := o.closed
	o.mu.Unlock()
	if closed {
		return p.SessionID, "", nil, errProviderClosed
	}
	if err := o.Start(ctx); err != nil {
		return "", "", nil, err
	}

	sessionID := p.SessionID
	if sessionID == "" {
		var created struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		body := map[string]any{
			"title":    "acp-connector",
			"location": map[string]string{"directory": p.CWD},
		}
		if err := o.request(ctx, http.MethodPost, "/api/session", body, &created); err != nil {
			return "", "", nil, err
		}
		sessionID = created.Data.ID
		if sessionID == "" {
			return "", "", nil, errors.New("opencode: session create returned no id")
		}
	}

	if p.Model != "" {
		providerID, modelID, err := splitModelRef(p.Model)
		if err != nil {
			return sessionID, "", nil, err
		}
		body := map[string]any{
			"model": map[string]string{"providerID": providerID, "id": modelID},
		}
		if err := o.request(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/model", body, nil); err != nil {
			return sessionID, "", nil, err
		}
	}

	// Remember the newest idle record before prompting. If the stream drops and
	// a terminal event is lost, a *different* idle record proves this turn
	// finished, while the previous turn's idle record would be a false positive.
	baselineIdle := o.latestIdleMessageID(ctx, sessionID)

	// Subscribe before prompting so no delta can be missed, and wait (bounded)
	// for the shared SSE stream to be live so early events are not lost to a
	// connection that has not been established yet.
	events, unsubscribe := o.subscribe(sessionID)
	defer unsubscribe()
	// activeForms are the Form API prompts this turn is still waiting on. They
	// are forgotten (and dismissed in the UI) when the turn ends for any reason.
	activeForms := make(map[string]struct{})
	defer o.cleanupActiveForms(p.ThreadID, activeForms, emit)
	o.waitForConnect(ctx, openCodeConnectWait)

	prompt := map[string]any{"text": p.Prompt}
	if len(p.Attachments) > 0 {
		// OpenCode v2 PromptInput.FileAttachment: each file is a data URI plus a
		// display name. `files` must be omitted entirely when empty
		// (additionalProperties: false rejects an unknown key).
		files := make([]map[string]string, 0, len(p.Attachments))
		for _, att := range p.Attachments {
			uri, err := attachmentDataURL(att)
			if err != nil {
				return sessionID, "", nil, err
			}
			files = append(files, map[string]string{"uri": uri, "name": att.Name})
		}
		prompt["files"] = files
	}
	promptedAt := time.Now().UnixMilli()
	if err := o.request(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/prompt", prompt, nil); err != nil {
		if ctx.Err() != nil {
			// The prompt may have been queued before the context was
			// cancelled; stop the run instead of leaking it.
			o.cancelBounded(sessionID)
		}
		return sessionID, "", nil, err
	}

	st := newOpenCodeStreamState()

	turnStarted := time.Now()
	idle := time.NewTimer(o.turnIdle)
	defer idle.Stop()

	finishReconciled := func(outcome string) (string, string, []string, error) {
		// The orchestrator publishes the one terminal error for a failed
		// Send; emitting a second error here would violate the one-terminal
		// invariant.
		return sessionID, st.joinParts(), st.summaries, openCodeOutcomeError(outcome)
	}

	for {
		select {
		case <-ctx.Done():
			o.cancelBounded(sessionID)
			// Wait for the run's terminal event before releasing the session:
			// the next turn subscribes to the same session and would otherwise
			// inherit this run's tail (terminal frame included).
			o.drainUntilTerminal(events, openCodeCancelDrain)
			return sessionID, st.joinParts(), st.summaries, ctx.Err()
		case <-o.closedCh:
			return sessionID, st.joinParts(), st.summaries, errProviderClosed
		case <-idle.C:
			// The terminal execution event was lost (or the server died
			// silently). Reconcile against the persisted turn before giving up:
			// a completed turn must not be reported as an idle failure, and a
			// still-running one must be stopped instead of wedging the thread.
			outcome, toolActive, ok := o.reconcileOutcome(ctx, sessionID, baselineIdle, promptedAt)
			if ok {
				return finishReconciled(outcome)
			}
			if len(activeForms) > 0 {
				// The turn is legitimately waiting on the user. Keep waiting
				// instead of falsely aborting it and dismissing the prompt.
				resetTimer(idle, o.turnIdle)
				continue
			}
			if (toolActive || o.sessionRunning(ctx, sessionID)) && time.Since(turnStarted) < openCodeTurnSilentCap {
				// Silent but demonstrably alive: a long tool or a model still
				// reasoning. Keep waiting; only a turn past the cap is a wedge.
				resetTimer(idle, o.turnIdle)
				continue
			}
			o.cancelBounded(sessionID)
			return sessionID, st.joinParts(), st.summaries,
				fmt.Errorf("opencode: turn idle for %s with no events", o.turnIdle)
		case ev := <-events:
			if ev.Type == eventReconnected {
				outcome, toolActive, ok := o.reconcileOutcome(ctx, sessionID, baselineIdle, promptedAt)
				if ok {
					return finishReconciled(outcome)
				}
				// Events emitted while the stream was down are lost. A pending
				// form is exactly such an event, so recover it from the API.
				o.recoverPendingForms(ctx, sessionID, p.ThreadID, activeForms, emit)
				// Child session announcements are lost the same way; re-read
				// them from the session list.
				o.announceChildren(ctx, sessionID, p.ThreadID, emit)
				if toolActive {
					// Do not charge the disconnected window to the idle timer.
					resetTimer(idle, o.turnIdle)
				}
				continue
			}
			resetTimer(idle, o.turnIdle)
			done, err := o.translate(ev, st, sessionID, p.ThreadID, p.Model, activeForms, emit)
			if done {
				return sessionID, st.joinParts(), st.summaries, err
			}
		}
	}
}

// translate folds one OpenCode SSE event into st and emits the normalized
// provider events. done reports a terminal execution event; err is set for a
// failed or interrupted one. sessionID is the session this stream belongs to,
// threadID the acp-connector thread it feeds.
func (o *OpenCodeProvider) translate(ev openCodeEvent, st *openCodeStreamState, sessionID, threadID, model string, activeForms map[string]struct{}, emit func(StreamEvent)) (done bool, err error) {
	var data openCodeEventData
	if len(ev.Data) > 0 {
		if decodeErr := json.Unmarshal(ev.Data, &data); decodeErr != nil && !isOpenCodeTerminal(ev.Type) && !strings.HasPrefix(ev.Type, "form.") {
			// Optional-field decode errors may not drop a terminal or form
			// event; only skip non-terminal noise.
			return false, nil
		}
	}
	switch ev.Type {
	case "session.created":
		// A subagent runs as its own child session. Announce it to the turn
		// that spawned it so the orchestrator can mirror it as a thread.
		if data.ParentID == sessionID && data.SessionID != "" {
			emit(StreamEvent{
				Type:           EventChildSession,
				ThreadID:       threadID,
				ChildSessionID: data.SessionID,
				ToolName:       data.Title,
			})
		}
	case "form.created":
		form := data.Form
		if form == nil || form.ID == "" {
			return false, nil
		}
		if form.SessionID == "" {
			form.SessionID = sessionID
		}
		o.registerPendingForm(threadID, form, activeForms, emit)
	case "form.replied", "form.cancelled":
		id := data.ID
		if id == "" {
			return false, nil
		}
		o.forgetPendingForm(id)
		delete(activeForms, id)
		emit(StreamEvent{Type: EventQuestionResolved, ThreadID: threadID, ToolID: id})
	case "session.text.delta":
		key := partKey{data.AssistantMessageID, data.Ordinal}
		st.setPart(key, st.parts[key]+data.Delta)
		emit(StreamEvent{Type: EventTextDelta, ThreadID: threadID, Text: data.Delta})
	case "session.text.ended":
		key := partKey{data.AssistantMessageID, data.Ordinal}
		prev, ok := st.parts[key]
		if !ok {
			st.setPart(key, data.Text)
			if data.Text != "" {
				emit(StreamEvent{Type: EventTextDelta, ThreadID: threadID, Text: data.Text})
			}
		} else if strings.HasPrefix(data.Text, prev) {
			if rest := data.Text[len(prev):]; rest != "" {
				st.setPart(key, data.Text)
				emit(StreamEvent{Type: EventTextDelta, ThreadID: threadID, Text: rest})
			}
		} else if data.Text != "" {
			st.setPart(key, data.Text)
		}
	case "session.reasoning.delta":
		emit(StreamEvent{Type: EventThought, ThreadID: threadID, Text: data.Delta})
	case "session.tool.called":
		toolName := openCodeToolName(data.Name, data.Input)
		summary := summarizeToolInput(data.Input)
		st.toolNames[data.ID] = toolName
		st.startSummaries[data.ID] = summary
		emit(StreamEvent{
			Type:     EventToolStart,
			ThreadID: threadID,
			ToolID:   data.ID,
			ToolName: toolName,
			Summary:  summary,
		})
	case "session.tool.success", "session.tool.failed":
		toolName := st.toolNames[data.ID]
		if toolName == "" {
			toolName = openCodeToolName(data.Name, data.Input)
		}
		status := "completed"
		if ev.Type == "session.tool.failed" {
			status = "failed"
		}
		output := firstContentText(data.Content)
		emit(StreamEvent{
			Type:     EventToolEnd,
			ThreadID: threadID,
			ToolID:   data.ID,
			ToolName: toolName,
			Status:   status,
			Summary:  truncate(oneLine(output), 200),
		})
		line := st.startSummaries[data.ID]
		if line == "" {
			line = oneLine(output)
		}
		if line == "" {
			line = "no output"
		}
		st.summaries = append(st.summaries, truncate(toolName+": "+line, 200))
	case "session.step.ended":
		if data.Tokens != nil || data.Cost > 0 {
			var inTok, outTok, reasonTok, cacheRead, cacheWrite int64
			if data.Tokens != nil {
				inTok = data.Tokens.Input
				outTok = data.Tokens.Output
				reasonTok = data.Tokens.Reasoning
				cacheRead = data.Tokens.Cache.Read
				cacheWrite = data.Tokens.Cache.Write
			}
			total := inTok + outTok + reasonTok
			emit(StreamEvent{
				Type:     EventUsage,
				ThreadID: threadID,
				Usage: &UsageInfo{
					Provider:          "opencode",
					Model:             model,
					InputTokens:       inTok,
					OutputTokens:      outTok,
					CachedReadTokens:  cacheRead,
					CachedWriteTokens: cacheWrite,
					ThoughtTokens:     reasonTok,
					TotalTokens:       total,
					ContextUsed:       inTok + cacheRead,
					CostUSD:           data.Cost,
					Final:             true,
				},
			})
		}
	case "session.execution.succeeded":
		return true, nil
	case "session.execution.interrupted":
		// A cancelled run must not be saved as a complete turn.
		return true, fmt.Errorf("opencode: %w", context.Canceled)
	case "session.execution.failed":
		msg := firstNonEmpty(openCodeErrorText(data.Error), data.Reason)
		if msg == "" {
			msg = "execution failed"
		}
		return true, fmt.Errorf("opencode: execution failed: %s", msg)
	}
	return false, nil
}

// announceChildren reports every existing child session of sessionID. A
// reconnect can drop the session.created events of children spawned while the
// stream was down, so the parent re-discovers them from the session list. The
// orchestrator ignores announcements it already mirrored.
func (o *OpenCodeProvider) announceChildren(ctx context.Context, sessionID, threadID string, emit func(StreamEvent)) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var payload struct {
		Data []struct {
			ID       string `json:"id"`
			ParentID string `json:"parentID"`
			Title    string `json:"title"`
		} `json:"data"`
	}
	if err := o.request(reqCtx, http.MethodGet, "/api/session", nil, &payload); err != nil {
		return
	}
	for _, session := range payload.Data {
		if session.ID == "" || session.ParentID != sessionID {
			continue
		}
		emit(StreamEvent{
			Type:           EventChildSession,
			ThreadID:       threadID,
			ChildSessionID: session.ID,
			ToolName:       session.Title,
		})
	}
}

// WatchSession mirrors an existing OpenCode session without prompting it. The
// orchestrator uses it to present a subagent's child session as a normal
// delegated thread: live deltas and tools stream into the child hub while the
// parent turn keeps running. It returns when the session reaches a terminal
// execution event.
func (o *OpenCodeProvider) WatchSession(ctx context.Context, sessionID, threadID, model string, emit func(StreamEvent)) (string, []string, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", nil, errors.New("opencode: watch requires a session id")
	}
	if err := o.Start(ctx); err != nil {
		return "", nil, err
	}
	events, unsubscribe := o.subscribe(sessionID)
	defer unsubscribe()
	o.waitForConnect(ctx, openCodeConnectWait)

	st := newOpenCodeStreamState()
	activeForms := make(map[string]struct{})
	defer o.cleanupActiveForms(threadID, activeForms, emit)

	// A child session runs exactly one prompt, so an idle record that already
	// exists means it finished before this watch subscribed.
	baselineIdle := o.latestIdleMessageID(ctx, sessionID)
	if baselineIdle != "" {
		return "", nil, nil
	}

	idle := time.NewTimer(o.turnIdle)
	defer idle.Stop()
	startedAt := time.Now().UnixMilli()
	for {
		select {
		case <-ctx.Done():
			return st.joinParts(), st.summaries, ctx.Err()
		case <-o.closedCh:
			return st.joinParts(), st.summaries, errProviderClosed
		case <-idle.C:
			// The terminal event can be lost with the SSE connection. Reconcile
			// against the persisted session before declaring the watch wedged.
			outcome, toolActive, ok := o.reconcileOutcome(ctx, sessionID, baselineIdle, startedAt)
			if ok {
				return st.joinParts(), st.summaries, openCodeOutcomeError(outcome)
			}
			if len(activeForms) > 0 || toolActive || o.sessionRunning(ctx, sessionID) {
				idle.Reset(o.turnIdle)
				continue
			}
			return st.joinParts(), st.summaries,
				fmt.Errorf("opencode: child session idle for %s with no events", o.turnIdle)
		case ev := <-events:
			if ev.Type == eventReconnected {
				o.announceChildren(ctx, sessionID, threadID, emit)
				continue
			}
			idle.Reset(o.turnIdle)
			done, err := o.translate(ev, st, sessionID, threadID, model, activeForms, emit)
			if done {
				return st.joinParts(), st.summaries, err
			}
		}
	}
}

// AnswerQuestion implements QuestionResponder. It forwards the UI's answer for
// an OpenCode Form API prompt back to the server. The session id comes from the
// stored form when the caller does not have one yet (first turn), and display
// labels are mapped back to their wire option values.
func (o *OpenCodeProvider) AnswerQuestion(ctx context.Context, sessionID, questionID string, reply QuestionReply) error {
	o.mu.Lock()
	form, known := o.pendingForms[questionID]
	o.mu.Unlock()

	if sessionID == "" && known {
		sessionID = form.SessionID
	}
	if sessionID == "" {
		return fmt.Errorf("opencode: answer question %s: no session id", questionID)
	}
	path := "/api/session/" + url.PathEscape(sessionID) + "/form/" + url.PathEscape(questionID)

	if reply.Cancelled {
		err := o.request(ctx, http.MethodDelete, path, nil, nil)
		o.forgetPendingForm(questionID)
		return err
	}
	if !known {
		return fmt.Errorf("opencode: answer question %s: form is not pending", questionID)
	}

	body := map[string]any{"answer": openCodeAnswerFromReply(form.Fields, reply)}
	if err := o.request(ctx, http.MethodPost, path+"/reply", body, nil); err != nil {
		return err
	}
	o.forgetPendingForm(questionID)
	return nil
}

// cleanupActiveForms forgets every form a finished turn still had pending and
// tells the UI to dismiss them, so no popup outlives its turn.
func (o *OpenCodeProvider) cleanupActiveForms(threadID string, active map[string]struct{}, emit func(StreamEvent)) {
	if len(active) == 0 {
		return
	}
	o.mu.Lock()
	for id := range active {
		delete(o.pendingForms, id)
	}
	o.mu.Unlock()
	for id := range active {
		emit(StreamEvent{Type: EventQuestionResolved, ThreadID: threadID, ToolID: id})
	}
}

// forgetPendingForm drops a form's metadata after it was answered or cancelled.
func (o *OpenCodeProvider) forgetPendingForm(id string) {
	o.mu.Lock()
	delete(o.pendingForms, id)
	o.mu.Unlock()
}

// registerPendingForm snapshots one form for a later AnswerQuestion call and
// announces it to the UI. The live SSE path and reconnect recovery share it so
// both register identical state. Reports whether the form was announced.
func (o *OpenCodeProvider) registerPendingForm(threadID string, form *openCodeForm, active map[string]struct{}, emit func(StreamEvent)) bool {
	if form == nil || form.ID == "" {
		return false
	}
	items := openCodeQuestionItems(form)
	if len(items) == 0 {
		// Every field is hidden/external: nothing to ask.
		return false
	}
	pending := newOpenCodePendingForm(form)
	o.mu.Lock()
	o.pendingForms[form.ID] = pending
	o.mu.Unlock()
	active[form.ID] = struct{}{}
	emit(StreamEvent{
		Type:     EventQuestion,
		ThreadID: threadID,
		Question: &PendingQuestion{
			ID:        form.ID,
			ThreadID:  threadID,
			Questions: items,
			CreatedAt: time.Now().UnixMilli(),
		},
	})
	return true
}

// recoverPendingForms re-registers forms that were created while the SSE stream
// was down and therefore never reached the turn.
func (o *OpenCodeProvider) recoverPendingForms(ctx context.Context, sessionID, threadID string, active map[string]struct{}, emit func(StreamEvent)) {
	if sessionID == "" {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var payload struct {
		Data []openCodeForm `json:"data"`
	}
	if err := o.request(reqCtx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/form", nil, &payload); err != nil {
		return
	}
	for i := range payload.Data {
		form := &payload.Data[i]
		if form.ID == "" {
			continue
		}
		if _, ok := active[form.ID]; ok {
			continue
		}
		if form.SessionID == "" {
			form.SessionID = sessionID
		}
		o.registerPendingForm(threadID, form, active, emit)
	}
}

// openCodeQuestionItems converts a form's visible fields into UI questions.
func openCodeQuestionItems(form *openCodeForm) []QuestionItem {
	items := make([]QuestionItem, 0, len(form.Fields))
	for _, field := range form.Fields {
		if field.Hidden || field.Type == "external" {
			continue
		}
		items = append(items, QuestionItem{
			Question:      openCodeFieldPrompt(form.Title, field),
			Options:       openCodeFieldOptions(field),
			IsMultiSelect: field.Type == "multiselect",
		})
	}
	return items
}

// openCodeFieldPrompt renders the text shown for one field.
func openCodeFieldPrompt(formTitle string, field openCodeFormField) string {
	title := strings.TrimSpace(field.Title)
	desc := strings.TrimSpace(field.Description)
	switch {
	case title != "" && desc != "" && title != desc:
		return title + " — " + desc
	case title != "":
		return title
	case desc != "":
		return desc
	case strings.TrimSpace(formTitle) != "":
		return strings.TrimSpace(formTitle)
	default:
		return field.Key
	}
}

// openCodeFieldOptions renders selectable options, synthesizing Yes/No for a
// boolean field without explicit options.
func openCodeFieldOptions(field openCodeFormField) []string {
	options := make([]string, 0, len(field.Options))
	for _, opt := range field.Options {
		label := strings.TrimSpace(opt.Label)
		if label == "" {
			label = strings.TrimSpace(opt.Value)
		}
		if label == "" {
			continue
		}
		if desc := strings.TrimSpace(opt.Description); desc != "" {
			label += " — " + desc
		}
		options = append(options, label)
	}
	if len(options) == 0 && field.Type == "boolean" {
		return []string{"Yes", "No"}
	}
	return options
}

// newOpenCodePendingForm snapshots the visible fields and their label->value
// mappings for a later AnswerQuestion call.
func newOpenCodePendingForm(form *openCodeForm) openCodePendingForm {
	pending := openCodePendingForm{SessionID: form.SessionID}
	for _, field := range form.Fields {
		if field.Hidden || field.Type == "external" {
			continue
		}
		pf := openCodePendingField{
			Key:       field.Key,
			Type:      field.Type,
			Prompt:    openCodeFieldPrompt(form.Title, field),
			Options:   openCodeFieldOptions(field),
			ByDisplay: make(map[string]string, len(field.Options)*3+2),
		}
		for _, opt := range field.Options {
			value := strings.TrimSpace(opt.Value)
			if value == "" {
				continue
			}
			pf.ByDisplay[value] = value
			label := strings.TrimSpace(opt.Label)
			if label == "" {
				continue
			}
			pf.ByDisplay[label] = value
			if desc := strings.TrimSpace(opt.Description); desc != "" {
				pf.ByDisplay[label+" — "+desc] = value
			}
		}
		if field.Type == "boolean" && len(field.Options) == 0 {
			pf.ByDisplay["Yes"] = "true"
			pf.ByDisplay["No"] = "false"
		}
		pending.Fields = append(pending.Fields, pf)
	}
	return pending
}

// openCodeAnswerFromReply maps the UI's display-level answers to the Form API's
// field-key/value answer object.
func openCodeAnswerFromReply(fields []openCodePendingField, reply QuestionReply) map[string]any {
	answer := make(map[string]any, len(reply.Answers))
	for i, ans := range reply.Answers {
		field, ok := matchOpenCodeField(fields, ans.Question, i, len(reply.Answers))
		if !ok {
			continue
		}
		value, ok := openCodeFieldValue(field, ans)
		if !ok {
			continue
		}
		answer[field.Key] = value
	}
	return answer
}

// matchOpenCodeField pairs an answer with its field. The UI echoes the prompt
// text; the key and a positional fallback keep older clients working.
func matchOpenCodeField(fields []openCodePendingField, question string, index, count int) (openCodePendingField, bool) {
	q := strings.TrimSpace(question)
	for _, field := range fields {
		if q != "" && (q == field.Prompt || q == field.Key) {
			return field, true
		}
	}
	if count == 1 && len(fields) == 1 {
		return fields[0], true
	}
	if count == len(fields) {
		return fields[index], true
	}
	return openCodePendingField{}, false
}

// openCodeFieldValue converts one UI answer to the JSON type the Form API
// expects for the field's type.
func openCodeFieldValue(field openCodePendingField, ans QuestionAnswer) (any, bool) {
	switch field.Type {
	case "multiselect":
		values := make([]string, 0, len(ans.Selected)+1)
		for _, selected := range ans.Selected {
			if value, ok := resolveOpenCodeOption(field, selected); ok && strings.TrimSpace(value) != "" {
				values = append(values, value)
			}
		}
		if other := strings.TrimSpace(ans.Other); other != "" {
			values = append(values, other)
		}
		if len(values) == 0 {
			return nil, false
		}
		return values, true
	case "boolean":
		if len(ans.Selected) == 0 {
			return nil, false
		}
		value, _ := resolveOpenCodeOption(field, ans.Selected[0])
		return parseOpenCodeBool(value)
	case "integer":
		raw := openCodeScalarAnswer(field, ans)
		if raw == "" {
			return nil, false
		}
		number, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, false
		}
		return number, true
	case "number":
		raw := openCodeScalarAnswer(field, ans)
		if raw == "" {
			return nil, false
		}
		number, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, false
		}
		return number, true
	default: // string
		raw := openCodeScalarAnswer(field, ans)
		if raw == "" {
			return nil, false
		}
		return raw, true
	}
}

// openCodeScalarAnswer returns the selected option value or the free-form text.
func openCodeScalarAnswer(field openCodePendingField, ans QuestionAnswer) string {
	for _, selected := range ans.Selected {
		if value, ok := resolveOpenCodeOption(field, selected); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return strings.TrimSpace(ans.Other)
}

// resolveOpenCodeOption maps a display label back to its wire option value.
func resolveOpenCodeOption(field openCodePendingField, selected string) (string, bool) {
	s := strings.TrimSpace(selected)
	if s == "" {
		return "", false
	}
	if value, ok := field.ByDisplay[s]; ok {
		return value, true
	}
	return s, true
}

func parseOpenCodeBool(raw string) (any, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "yes", "1", "on", "allow":
		return true, true
	case "false", "no", "0", "off", "deny":
		return false, true
	default:
		return nil, false
	}
}

// Cancel aborts the active run in the server process that owns it.
func (o *OpenCodeProvider) Cancel(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	return o.request(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, nil)
}

// openCodeConnectWait bounds how long a turn waits for the shared SSE stream
// before prompting anyway.
const openCodeConnectWait = 5 * time.Second

// maxSSEEventBytes caps one multi-line SSE payload so a broken server cannot
// grow the frame builder without bound.
const maxSSEEventBytes = 8 * 1024 * 1024

// cancelBounded stops a run without letting a wedged server hold the turn
// forever: Cancel is always called with a deadline, never context.Background().
func (o *OpenCodeProvider) cancelBounded(sessionID string) {
	if sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = o.Cancel(ctx, sessionID)
}

// drainUntilTerminal consumes this session's events until the run reports a
// terminal execution event. A cancelled Send must not return before then: the
// next turn subscribes to the same session and would otherwise mistake this
// run's terminal frame for its own. Bounded so a silent server cannot wedge the
// turn.
func (o *OpenCodeProvider) drainUntilTerminal(events <-chan openCodeEvent, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-events:
			if isOpenCodeTerminal(ev.Type) {
				return
			}
		case <-timer.C:
			return
		case <-o.closedCh:
			return
		}
	}
}

// isOpenCodeTerminal reports whether an event type ends a turn.
func isOpenCodeTerminal(typ string) bool {
	switch typ {
	case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
		return true
	default:
		return false
	}
}

// openCodeOutcomeError maps a reconciled session outcome to Send's error.
func openCodeOutcomeError(outcome string) error {
	switch outcome {
	case "succeeded":
		return nil
	case "interrupted", "cancelled":
		return fmt.Errorf("opencode: %w", context.Canceled)
	default:
		return fmt.Errorf("opencode: execution %s", outcome)
	}
}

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

func splitModelRef(ref string) (providerID, modelID string, err error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", errors.New("opencode: empty model reference")
	}
	if i := strings.Index(ref, "/"); i > 0 && i < len(ref)-1 {
		return ref[:i], ref[i+1:], nil
	}
	return "opencode-go", ref, nil
}

type openCodeProviderRaw struct {
	ID     string          `json:"id"`
	Name   string          `json:"name"`
	Models json.RawMessage `json:"models"`
}

func parseOpenCodeProviders(raw json.RawMessage) []openCodeProviderRaw {
	if len(raw) == 0 {
		return nil
	}
	body := unwrapData(raw)

	var list []openCodeProviderRaw
	if err := json.Unmarshal(body, &list); err == nil {
		return list
	}
	var wrapped struct {
		Providers []openCodeProviderRaw `json:"providers"`
	}
	if err := json.Unmarshal(body, &wrapped); err == nil {
		return wrapped.Providers
	}
	return nil
}

type openCodeModelEntry struct {
	id   string
	name string
}

func parseOpenCodeModels(raw json.RawMessage) []openCodeModelEntry {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var list []struct {
		ID      string `json:"id"`
		ModelID string `json:"modelID"`
		Name    string `json:"name"`
	}
	if err := json.Unmarshal(raw, &list); err == nil {
		out := make([]openCodeModelEntry, 0, len(list))
		for _, m := range list {
			id := firstNonEmpty(m.ID, m.ModelID)
			if id == "" {
				continue
			}
			out = append(out, openCodeModelEntry{id: id, name: m.Name})
		}
		return out
	}

	var object map[string]struct {
		ID      string `json:"id"`
		ModelID string `json:"modelID"`
		Name    string `json:"name"`
	}
	if err := json.Unmarshal(raw, &object); err == nil {
		keys := make([]string, 0, len(object))
		for k := range object {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]openCodeModelEntry, 0, len(keys))
		for _, k := range keys {
			m := object[k]
			id := firstNonEmpty(m.ID, m.ModelID, k)
			out = append(out, openCodeModelEntry{id: id, name: m.Name})
		}
		return out
	}
	return nil
}

func parseDefaultModel(raw json.RawMessage) (providerID, modelID string) {
	if len(raw) == 0 {
		return "", ""
	}
	body := unwrapData(raw)
	var ref struct {
		ProviderID string `json:"providerID"`
		ID         string `json:"id"`
		ModelID    string `json:"modelID"`
		Model      *struct {
			ProviderID string `json:"providerID"`
			ID         string `json:"id"`
			ModelID    string `json:"modelID"`
		} `json:"model"`
	}
	if err := json.Unmarshal(body, &ref); err != nil {
		return "", ""
	}
	providerID = ref.ProviderID
	modelID = firstNonEmpty(ref.ID, ref.ModelID)
	if ref.Model != nil {
		if providerID == "" {
			providerID = ref.Model.ProviderID
		}
		if modelID == "" {
			modelID = firstNonEmpty(ref.Model.ID, ref.Model.ModelID)
		}
	}
	return providerID, modelID
}

// openCodeModelRaw mirrors one entry of GET /api/model.
type openCodeModelRaw struct {
	ID         string `json:"id"`
	ModelID    string `json:"modelID"`
	ProviderID string `json:"providerID"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Enabled    *bool  `json:"enabled"`
}

type openCodeModelInfo struct {
	id         string
	name       string
	providerID string
	kind       string
	enabled    *bool
}

// parseOpenCodeModelList decodes the `data` array returned by GET /api/model.
// It tolerates both a bare array and a `{"models": [...]}` wrapper.
func parseOpenCodeModelList(raw json.RawMessage) []openCodeModelInfo {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	body := unwrapData(raw)

	convert := func(items []openCodeModelRaw) []openCodeModelInfo {
		out := make([]openCodeModelInfo, 0, len(items))
		for _, m := range items {
			id := firstNonEmpty(m.ModelID, m.ID)
			if id == "" {
				continue
			}
			out = append(out, openCodeModelInfo{
				id:         id,
				name:       m.Name,
				providerID: m.ProviderID,
				kind:       m.Type,
				enabled:    m.Enabled,
			})
		}
		return out
	}

	var list []openCodeModelRaw
	if err := json.Unmarshal(body, &list); err == nil {
		return convert(list)
	}
	var wrapped struct {
		Models []openCodeModelRaw `json:"models"`
	}
	if err := json.Unmarshal(body, &wrapped); err == nil {
		return convert(wrapped.Models)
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

func summarizeToolInput(raw json.RawMessage) string {
	summary := summarizeToolArgs(raw)
	if summary == "" {
		summary = truncate(oneLine(string(raw)), 160)
	}
	return summary
}

func summarizeToolArgs(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, key := range []string{"description", "command", "cmd", "path", "filePath", "pattern", "query"} {
		if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
			return truncate(oneLine(s), 160)
		}
	}
	return ""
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
	case hasStringKey(args, "command", "cmd"):
		return "bash"
	case hasStringKey(args, "filePath", "file_path", "path"):
		return "file"
	case hasStringKey(args, "pattern"):
		return "grep"
	case hasStringKey(args, "query"):
		return "search"
	case hasStringKey(args, "url", "URL"):
		return "fetch"
	default:
		return "tool"
	}
}

func hasStringKey(args map[string]any, keys ...string) bool {
	for _, key := range keys {
		if value, ok := args[key].(string); ok && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func oneLine(s string) string {
	s = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	if n <= 3 {
		return string(runes[:n])
	}
	return string(runes[:n-3]) + "..."
}

// resetTimer restarts d, draining a pending fire so the next tick is measured
// from now rather than from the previous event.
func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}
