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
	"strings"
	"sync"
	"time"
)

// errProviderClosed is returned when work is attempted on a closed provider.
var errProviderClosed = errors.New("provider: closed")

// defaultTurnIdleTimeout bounds how long a turn may go without a single stream
// event. A lost terminal event can therefore never wedge a thread forever.
const defaultTurnIdleTimeout = 4 * time.Minute

// OpenCodeConfig configures the OpenCode v2 HTTP/SSE adapter.
type OpenCodeConfig struct {
	BaseURL    string
	Password   string
	HTTPClient *http.Client
	// TurnIdleTimeout aborts a turn that receives no events for this long.
	// Defaults to 4m; tests inject short values.
	TurnIdleTimeout time.Duration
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

	startOnce sync.Once
	startErr  error
	wg        sync.WaitGroup
}

type openCodeEvent struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type openCodeEventData struct {
	SessionID          string          `json:"sessionID"`
	AssistantMessageID string          `json:"assistantMessageID"`
	Ordinal            int             `json:"ordinal"`
	Delta              string          `json:"delta"`
	Text               string          `json:"text"`
	Name               string          `json:"name"`
	ID                 string          `json:"id"`
	Input              json.RawMessage `json:"input"`
	Content            []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Reason string  `json:"reason"`
	Error  string  `json:"error"`
	Cost   float64 `json:"cost"`
	Tokens *struct {
		Input     int64 `json:"input"`
		Output    int64 `json:"output"`
		Reasoning int64 `json:"reasoning"`
		Cache     struct {
			Read  int64 `json:"read"`
			Write int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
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
	return &OpenCodeProvider{
		baseURL:  base,
		password: cfg.Password,
		client:   client,
		turnIdle: turnIdle,
		subs:     make(map[string]map[uint64]chan openCodeEvent),
		closedCh: make(chan struct{}),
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
		received, err := o.readStream(ctx)
		if ctx.Err() != nil {
			return
		}
		if received {
			backoff = 100 * time.Millisecond
		} else if err != nil && backoff < 2*time.Second {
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

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 32*1024), 4*1024*1024)
	received := false
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var ev openCodeEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			continue
		}
		received = true
		o.dispatch(ev)
	}
	if err := scanner.Err(); err != nil {
		return received, err
	}
	return received, nil
}

func (o *OpenCodeProvider) dispatch(ev openCodeEvent) {
	var data struct {
		SessionID string `json:"sessionID"`
	}
	if len(ev.Data) > 0 {
		_ = json.Unmarshal(ev.Data, &data)
	}
	if data.SessionID == "" {
		return // server.connected / usage events without a session
	}

	// Snapshot the subscribers under the lock and deliver outside it. Turns for
	// different sessions therefore never wait on the provider mutex.
	o.mu.Lock()
	subs := o.subs[data.SessionID]
	targets := make([]chan openCodeEvent, 0, len(subs))
	for _, ch := range subs {
		targets = append(targets, ch)
	}
	o.mu.Unlock()

	for _, ch := range targets {
		select {
		case ch <- ev:
		default: // slow consumer: drop rather than block the whole stream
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
// (or returns nothing) the two default DeepSeek refs are used.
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
		return defaultOpenCodeModels(), nil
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

	// Subscribe before prompting so no delta can be missed.
	events, unsubscribe := o.subscribe(sessionID)
	defer unsubscribe()

	prompt := map[string]string{"text": p.Prompt}
	if err := o.request(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/prompt", prompt, nil); err != nil {
		if ctx.Err() != nil {
			// The prompt may have been queued before the context was
			// cancelled; stop the run instead of leaking it.
			_ = o.Cancel(context.Background(), sessionID)
		}
		return sessionID, "", nil, err
	}

	type partKey struct {
		message string
		ordinal int
	}
	parts := make(map[partKey]string)
	order := make([]partKey, 0, 4)
	setPart := func(key partKey, text string) {
		if _, ok := parts[key]; !ok {
			order = append(order, key)
		}
		parts[key] = text
	}
	joinParts := func() string {
		var b strings.Builder
		for _, key := range order {
			b.WriteString(parts[key])
		}
		return b.String()
	}

	var summaries []string
	startSummaries := make(map[string]string)

	idle := time.NewTimer(o.turnIdle)
	defer idle.Stop()

	for {
		select {
		case <-ctx.Done():
			_ = o.Cancel(context.Background(), sessionID)
			return sessionID, joinParts(), summaries, ctx.Err()
		case <-o.closedCh:
			return sessionID, joinParts(), summaries, errProviderClosed
		case <-idle.C:
			// The terminal execution event was lost (or the server died
			// silently). Stop the run instead of wedging the thread forever.
			_ = o.Cancel(context.Background(), sessionID)
			return sessionID, joinParts(), summaries,
				fmt.Errorf("opencode: turn idle for %s with no events", o.turnIdle)
		case ev := <-events:
			resetTimer(idle, o.turnIdle)
			var data openCodeEventData
			if len(ev.Data) > 0 {
				if err := json.Unmarshal(ev.Data, &data); err != nil {
					continue
				}
			}
			switch ev.Type {
			case "session.text.delta":
				key := partKey{data.AssistantMessageID, data.Ordinal}
				if _, ok := parts[key]; !ok {
					order = append(order, key)
				}
				parts[key] += data.Delta
				emit(StreamEvent{Type: EventTextDelta, ThreadID: p.ThreadID, Text: data.Delta})
			case "session.text.ended":
				key := partKey{data.AssistantMessageID, data.Ordinal}
				prev, ok := parts[key]
				if !ok {
					setPart(key, data.Text)
					if data.Text != "" {
						emit(StreamEvent{Type: EventTextDelta, ThreadID: p.ThreadID, Text: data.Text})
					}
				} else if strings.HasPrefix(data.Text, prev) {
					if rest := data.Text[len(prev):]; rest != "" {
						setPart(key, data.Text)
						emit(StreamEvent{Type: EventTextDelta, ThreadID: p.ThreadID, Text: rest})
					}
				} else if data.Text != "" {
					setPart(key, data.Text)
				}
			case "session.reasoning.delta":
				emit(StreamEvent{Type: EventThought, ThreadID: p.ThreadID, Text: data.Delta})
			case "session.tool.called":
				toolName := strings.TrimSpace(data.Name)
				if toolName == "" {
					toolName = "tool"
				}
				summary := summarizeToolInput(data.Input)
				startSummaries[data.ID] = summary
				emit(StreamEvent{
					Type:     EventToolStart,
					ThreadID: p.ThreadID,
					ToolID:   data.ID,
					ToolName: toolName,
					Summary:  summary,
				})
			case "session.tool.success", "session.tool.failed":
				toolName := strings.TrimSpace(data.Name)
				if toolName == "" {
					toolName = "tool"
				}
				status := "completed"
				if ev.Type == "session.tool.failed" {
					status = "failed"
				}
				output := firstContentText(data.Content)
				emit(StreamEvent{
					Type:     EventToolEnd,
					ThreadID: p.ThreadID,
					ToolID:   data.ID,
					ToolName: toolName,
					Status:   status,
					Summary:  truncate(oneLine(output), 200),
				})
				line := startSummaries[data.ID]
				if line == "" {
					line = oneLine(output)
				}
				if line == "" {
					line = "no output"
				}
				summaries = append(summaries, truncate(toolName+": "+line, 200))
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
						ThreadID: p.ThreadID,
						Usage: &UsageInfo{
							Provider:          "opencode",
							Model:             p.Model,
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
				return sessionID, joinParts(), summaries, nil
			case "session.execution.interrupted":
				// A cancelled run must not be saved as a complete turn.
				return sessionID, joinParts(), summaries, fmt.Errorf("opencode: %w", context.Canceled)
			case "session.execution.failed":
				msg := firstNonEmpty(data.Error, data.Reason)
				if msg == "" {
					msg = "execution failed"
				}
				emit(StreamEvent{Type: EventError, ThreadID: p.ThreadID, Error: msg})
				return sessionID, joinParts(), summaries, fmt.Errorf("opencode: execution failed: %s", msg)
			}
		}
	}
}

// Cancel aborts the active run in the server process that owns it.
func (o *OpenCodeProvider) Cancel(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	return o.request(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, nil)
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

func defaultOpenCodeModels() []ModelInfo {
	return []ModelInfo{
		{Provider: "opencode", ID: "opencode-go/deepseek-v4.1-flash", Label: "DeepSeek V4.1 Flash"},
		{Provider: "opencode", ID: "opencode-go/deepseek-v4-pro", Label: "DeepSeek V4 Pro"},
	}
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

func firstContentText(parts []struct {
	Type string `json:"type"`
	Text string `json:"text"`
}) string {
	for _, part := range parts {
		if part.Text != "" {
			return part.Text
		}
	}
	return ""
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
