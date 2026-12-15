package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// openCodeModelsTTL bounds how long a discovered model catalog is reused.
const openCodeModelsTTL = 30 * time.Second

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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o.modelsMu.Lock()
	if o.modelsCache != nil && o.modelsCacheCWD == cwd && o.now().Sub(o.modelsCachedAt) < openCodeModelsTTL {
		cached := cloneModelInfos(o.modelsCache)
		o.modelsMu.Unlock()
		return cached, nil
	}
	call := o.modelsFlights[cwd]
	if call == nil {
		call = &modelCall{done: make(chan struct{})}
		if o.modelsFlights == nil {
			o.modelsFlights = make(map[string]*modelCall)
		}
		o.modelsFlights[cwd] = call
		go func() {
			fetchCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			models, err := o.fetchModels(fetchCtx, cwd)
			o.modelsMu.Lock()
			if err == nil {
				o.modelsCache = cloneModelInfos(models)
				o.modelsCacheCWD = cwd
				o.modelsCachedAt = o.now()
			}
			call.models = models
			call.err = err
			delete(o.modelsFlights, cwd)
			close(call.done)
			o.modelsMu.Unlock()
		}()
	}
	o.modelsMu.Unlock()

	select {
	case <-call.done:
		return cloneModelInfos(call.models), call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (o *OpenCodeProvider) fetchModels(ctx context.Context, cwd string) ([]ModelInfo, error) {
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
