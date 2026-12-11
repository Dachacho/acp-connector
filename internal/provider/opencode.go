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

// OpenCodeConfig configures the OpenCode v2 HTTP/SSE adapter.
type OpenCodeConfig struct {
	BaseURL    string
	Password   string
	HTTPClient *http.Client
}

// OpenCodeProvider talks to a running `opencode serve` instance over the v2
// HTTP API (see docs/PROTOCOL.md). A single shared SSE subscriber on
// GET /api/event fans events out to active turns by data.sessionID.
type OpenCodeProvider struct {
	baseURL  string
	password string
	client   *http.Client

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
	Reason string `json:"reason"`
	Error  string `json:"error"`
}

// NewOpenCode returns an adapter for the OpenCode server at cfg.BaseURL.
func NewOpenCode(cfg OpenCodeConfig) *OpenCodeProvider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	return &OpenCodeProvider{
		baseURL:  base,
		password: cfg.Password,
		client:   client,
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
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, ch := range o.subs[data.SessionID] {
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

// Models returns the configured OpenCode models, falling back to the two
// default DeepSeek refs when the server is unreachable or returns nothing.
func (o *OpenCodeProvider) Models(ctx context.Context, cwd string) ([]ModelInfo, error) {
	var models []ModelInfo
	seen := make(map[string]bool)
	add := func(providerID, modelID, label string) {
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
		if label == "" {
			label = id
		}
		seen[id] = true
		models = append(models, ModelInfo{Provider: "opencode", ID: id, Label: label})
	}

	var rawProviders json.RawMessage
	if err := o.request(ctx, http.MethodGet, "/api/provider", nil, &rawProviders); err == nil {
		for _, p := range parseOpenCodeProviders(rawProviders) {
			for _, m := range parseOpenCodeModels(p.Models) {
				label := m.name
				if label == "" {
					label = firstNonEmpty(p.Name, p.ID)
				}
				add(p.ID, m.id, label)
			}
		}
	}

	path := "/api/model/default"
	if cwd != "" {
		path += "?" + url.Values{"location[directory]": []string{cwd}}.Encode()
	}
	var rawDefault json.RawMessage
	if err := o.request(ctx, http.MethodGet, path, nil, &rawDefault); err == nil {
		providerID, modelID := parseDefaultModel(rawDefault)
		add(providerID, modelID, "")
	}

	if len(models) == 0 {
		return defaultOpenCodeModels(), nil
	}
	return models, nil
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

	for {
		select {
		case <-ctx.Done():
			_ = o.Cancel(context.Background(), sessionID)
			return sessionID, joinParts(), summaries, ctx.Err()
		case <-o.closedCh:
			return sessionID, joinParts(), summaries, errProviderClosed
		case ev := <-events:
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
			case "session.execution.succeeded",
				"session.execution.interrupted":
				return sessionID, joinParts(), summaries, nil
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
	body := raw
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil && len(envelope.Data) > 0 {
		body = envelope.Data
	}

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
	body := raw
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil && len(envelope.Data) > 0 {
		body = envelope.Data
	}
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
