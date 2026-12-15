package httpapi

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// Publish immutable snapshots. A failed probe must never replace real IDs
// with the UI's hardcoded placeholders.
type modelCatalog struct {
	mu      sync.Mutex
	models  []provider.ModelInfo
	loading chan struct{}
}

func (c *modelCatalog) update(models []provider.ModelInfo, fallback []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	const limit = 4096
	var next []provider.ModelInfo
	seen := map[string]bool{}
	add := func(m provider.ModelInfo) {
		key := m.Provider + "::" + m.ID
		if len(next) < limit && !seen[key] {
			seen[key] = true
			m.ReasoningEfforts = nil
			next = append(next, m)
		}
	}
	for _, m := range models {
		if slices.Contains(fallback, m.Provider) {
			continue
		}
		add(m)
		for _, e := range m.ReasoningEfforts {
			if e != "" {
				v := m
				v.ID += "#effort=" + e
				add(v)
			}
		}
	}
	for _, m := range c.models {
		if slices.Contains(fallback, m.Provider) {
			add(m)
		}
	}
	c.models = next
}

func (s *Server) liveModels(ctx context.Context, cwd string) []provider.ModelInfo {
	c := &s.catalog
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.models) == 0 {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if done := c.loading; done != nil {
			c.mu.Unlock()
			select {
			case <-done:
			case <-ctx.Done():
			}
			c.mu.Lock()
		} else {
			c.loading = make(chan struct{})
			c.mu.Unlock()
			s.fetchModels(ctx, cwd)
			c.mu.Lock()
			close(c.loading)
			c.loading = nil
		}
	}
	return c.models
}

func providerAlias(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	switch name {
	case "antigravity", "agy":
		return "acp"
	case "oc":
		return "opencode"
	case "cc":
		return "claude"
	}
	return name
}

var effortSuffix = regexp.MustCompile(`(?i)(?:#effort=|[-_. (]+)(lo|low|med|medium|hi|high|xh|xhigh|extra-high|x-high|max|ultra|persistent)\)?$`)

func splitEffort(id string) (string, string) {
	match := effortSuffix.FindStringSubmatch(id)
	if match == nil {
		return id, ""
	}
	e := strings.ToLower(match[1])
	switch e {
	case "lo":
		e = "low"
	case "med":
		e = "medium"
	case "hi":
		e = "high"
	case "xh", "extra-high", "x-high":
		e = "xhigh"
	}
	return strings.TrimSuffix(id, match[0]), e
}

func modelTokens(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func modelOption(m provider.ModelInfo) string {
	return fmt.Sprintf("%s / %s (%s)", m.Provider, m.ID, m.Label)
}

type modelCandidate struct {
	model   provider.ModelInfo
	score   int
	matched bool
}

func rankModels(models []provider.ModelInfo, hint, query string, pins []string) []modelCandidate {
	base, effort := splitEffort(query)
	tokens := modelTokens(base)
	compact := strings.Join(tokens, "")
	// Bound fuzzy work even for malformed tool calls with huge queries.
	if len(tokens) > 64 {
		tokens = nil
	}
	var ranked []modelCandidate
	for _, m := range models {

		id, e := splitEffort(m.ID)
		label, le := splitEffort(m.Label)
		if e == "" {
			e = le
		}
		words := modelTokens(id + " " + label)
		hits := 0
		for _, token := range tokens {
			for _, w := range words {
				if w == token || len(token) >= 3 && strings.HasPrefix(w, token) {
					hits++
					break
				}
			}
		}
		score := hits * 10
		exactName := compact == strings.Join(modelTokens(id), "") || compact == strings.Join(modelTokens(label), "")
		if exactName {
			score += 20
		}
		matched := query == "" || compact != "" && (exactName || len(tokens) > 0 && hits == len(tokens)) && (effort == "" || effort == e)
		if effort == e {
			score += 5
		}

		// Exact IDs outrank any token match. Only preferences may
		// disambiguate identical IDs exposed by multiple providers.
		if strings.EqualFold(query, m.ID) {
			matched = true
			score = 100 + len(tokens)*10
			if query == m.ID {
				score += 100
			}
		}
		if hint == m.Provider {
			score += 30
		}
		if slices.Contains(pins, m.Provider+"::"+id) {
			score += 2
		}
		ranked = append(ranked, modelCandidate{m, score, matched})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if a.matched != b.matched {
			return a.matched
		}
		return a.score > b.score
	})
	return ranked
}

func (s *Server) ResolveModel(ctx context.Context, cwd, providerHint, modelQuery string, pinnedKeys []string) (string, string, error) {
	hint, query := providerAlias(providerHint), strings.TrimSpace(modelQuery)
	if query == "" {
		if hint == "" {
			hint = store.ProviderOpenCode
		}
		return hint, defaultModel(hint), nil
	}
	models := s.liveModels(ctx, cwd)
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	ranked := rankModels(models, hint, query, pinnedKeys)
	reason := "unknown"
	if len(ranked) > 0 && ranked[0].matched {
		best := ranked[0]
		if len(ranked) == 1 || !ranked[1].matched || ranked[1].score != best.score {
			return best.model.Provider, best.model.ID, nil
		}
		reason = "ambiguous"
	}

	var options []string
	for _, r := range ranked[:min(len(ranked), 5)] {
		options = append(options, modelOption(r.model))
	}
	if len(options) == 0 {
		options = append(options, "no live models available, retry list_models")
	}
	return "", "", fmt.Errorf("%s model %q (provider %q). Candidates: %s", reason, query, hint, strings.Join(options, "; "))
}

func (s *Server) ModelSummary(ctx context.Context) string {
	p, err := s.preferences()
	if err != nil {
		return ""
	}
	name, id := p.worker()
	summary := " Default worker: " + name + " / " + id + "."
	if len(p.Pins) == 0 {
		return summary
	}
	cwd, _ := os.Getwd()
	models := s.liveModels(ctx, cwd)
	for _, key := range p.Pins {
		name, base, _ := strings.Cut(key, "::")
		ids := []string{}
		for _, m := range models {
			b, _ := splitEffort(m.ID)
			if m.Provider == name && b == base {
				ids = append(ids, m.ID)
			}
		}
		if len(ids) == 0 {
			ids = []string{base + " (group, verify with list_models)"}
		}
		summary += " Pinned: " + name + " / " + strings.Join(ids, ", ") + "."
	}
	return summary
}

func (s *Server) ListModels(ctx context.Context, filter, query string) (string, error) {
	cwd, _ := os.Getwd()
	models := s.liveModels(ctx, cwd)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var options []string
	filter = providerAlias(filter)
	for _, r := range rankModels(models, filter, strings.TrimSpace(query), nil) {
		if r.matched && (filter == "" || r.model.Provider == filter) {
			options = append(options, modelOption(r.model))
		}
	}
	if len(options) == 0 {
		return "No matching live models.", nil
	}
	return strings.Join(options, "\n"), nil
}
