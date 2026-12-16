package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// usageProviderSummary is one provider's window aggregates plus optional tier
// and subscription quota snapshot.
type usageProviderSummary struct {
	Tier    *provider.TierInfo  `json:"tier,omitempty"`
	Quota   *provider.QuotaInfo `json:"quota,omitempty"`
	Today   store.UsageBucket   `json:"today"`
	Week    store.UsageBucket   `json:"week"`
	AllTime store.UsageBucket   `json:"allTime"`
}

// usageRecord is one thread's latest live usage reading plus the time it was
// last updated, so the janitor can drop stale entries.
type usageRecord struct {
	info    *provider.UsageInfo
	updated time.Time
}

// threadUsageFor returns a copy of the latest usage reading for a thread.
func (s *Server) threadUsageFor(threadID string) *provider.UsageInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.threadUsage[threadID]
	if record == nil || record.info == nil {
		return nil
	}
	copied := *record.info
	return &copied
}

// trackUsage merges the newest telemetry into the thread's live usage and
// persists completed turns. Providers emit partial events (ACP sends
// context-only updates, OpenCode sends tokens with no context size), so
// non-zero values already known are preserved.
func (s *Server) trackUsage(threadID, providerName, model string, u *provider.UsageInfo) {
	if u == nil {
		return
	}

	s.mu.Lock()
	record := s.threadUsage[threadID]
	if record == nil {
		record = &usageRecord{info: &provider.UsageInfo{}}
		s.threadUsage[threadID] = record
	}
	merged := record.info
	record.updated = time.Now()
	if u.ContextUsed != 0 {
		merged.ContextUsed = u.ContextUsed
	}
	if u.ContextSize != 0 {
		merged.ContextSize = u.ContextSize
	}
	if u.InputTokens != 0 {
		merged.InputTokens = u.InputTokens
	}
	if u.OutputTokens != 0 {
		merged.OutputTokens = u.OutputTokens
	}
	if u.CachedReadTokens != 0 {
		merged.CachedReadTokens = u.CachedReadTokens
	}
	if u.CachedWriteTokens != 0 {
		merged.CachedWriteTokens = u.CachedWriteTokens
	}
	if u.ThoughtTokens != 0 {
		merged.ThoughtTokens = u.ThoughtTokens
	}
	if u.TotalTokens != 0 {
		merged.TotalTokens = u.TotalTokens
	}
	if u.CostUSD != 0 {
		merged.CostUSD = u.CostUSD
	}
	if u.Provider != "" {
		merged.Provider = u.Provider
	}
	if u.Model != "" {
		merged.Model = u.Model
	}
	s.mu.Unlock()

	// Only a turn's Final update is a billable row (rows count as turns).
	// Non-final updates are live telemetry: Codex streams running per-turn
	// totals, so recording them summed every partial total into the usage.
	if !u.Final {
		return
	}

	event := store.UsageEvent{
		ThreadID:          threadID,
		Provider:          firstNonEmpty(u.Provider, providerName),
		Model:             firstNonEmpty(u.Model, model),
		InputTokens:       u.InputTokens,
		OutputTokens:      u.OutputTokens,
		CachedReadTokens:  u.CachedReadTokens,
		CachedWriteTokens: u.CachedWriteTokens,
		ThoughtTokens:     u.ThoughtTokens,
		TotalTokens:       u.TotalTokens,
		ContextUsed:       u.ContextUsed,
		ContextSize:       u.ContextSize,
		CostUSD:           u.CostUSD,
	}
	if err := s.store.RecordUsage(event); err != nil {
		s.logger.Printf("record usage: %v", err)
	}
}

// handleUsage serves GET /api/usage: per-provider window aggregates plus any
// subscription quota snapshot.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	summary, err := s.store.UsageSummary()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// The UI always renders provider cards, even with no usage yet.
	providers := make(map[string]usageProviderSummary, 4)
	for _, name := range []string{store.ProviderACP, store.ProviderClaude, store.ProviderOpenCode, store.ProviderCodex} {
		entry, used := summary[name]
		if name == store.ProviderClaude && !used && s.providers[name] == nil {
			// Optional provider: no card until it is installed or has history.
			continue
		}
		providers[name] = usageProviderSummary{
			Today:   entry.Today,
			Week:    entry.Week,
			AllTime: entry.AllTime,
		}
	}

	// Quota is a best-effort enrichment: a provider that cannot answer (signed
	// out, upstream down, or no session observed yet) must not fail the whole
	// usage response.
	//
	// Passive requests (GET /api/usage without ?refresh=1, used on initial load
	// and post-turn refreshes) never wake idle-reaped harnesses once a snapshot
	// is already known in memory or SQLite. Explicit refreshes (?refresh=1, used
	// when opening a stale Usage drawer or clicking Refresh) run live probes in
	// parallel and persist the fresh answers.
	refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"

	persisted, loadErr := s.store.LoadProviderQuotas()
	if loadErr != nil {
		s.logger.Printf("usage: load persisted quotas: %v", loadErr)
		persisted = map[string]string{}
	}
	decodePersisted := func(name string) *provider.QuotaInfo {
		raw := persisted[name]
		if raw == "" {
			return nil
		}
		var q provider.QuotaInfo
		if err := json.Unmarshal([]byte(raw), &q); err != nil {
			s.logger.Printf("usage: decode persisted %s quota: %v", name, err)
			return nil
		}
		return &q
	}
	persistQuota := func(name string, q *provider.QuotaInfo) {
		raw, err := json.Marshal(q)
		if err != nil {
			s.logger.Printf("usage: encode %s quota: %v", name, err)
			return
		}
		encoded := string(raw)
		if encoded == persisted[name] {
			return
		}
		if err := s.store.SaveProviderQuota(name, encoded); err != nil {
			s.logger.Printf("usage: persist %s quota: %v", name, err)
		}
	}

	type quotaTarget struct {
		name string
		p    provider.QuotaProvider
	}
	liveTargets := make([]quotaTarget, 0, len(providers))
	for name := range providers {
		quotaProvider, ok := s.providers[name].(provider.QuotaProvider)
		if !ok || quotaProvider == nil {
			continue
		}
		if !refresh {
			if passive, ok := quotaProvider.(provider.PassiveQuotaProvider); ok {
				if q := passive.PassiveQuota(); q != nil {
					persistQuota(name, q)
					entry := providers[name]
					entry.Quota = q
					providers[name] = entry
					continue
				}
				if fb := decodePersisted(name); fb != nil {
					entry := providers[name]
					entry.Quota = fb
					providers[name] = entry
					continue
				}
			}
		}
		liveTargets = append(liveTargets, quotaTarget{name: name, p: quotaProvider})
	}

	quotas := make([]*provider.QuotaInfo, len(liveTargets))
	var wg sync.WaitGroup
	for i, target := range liveTargets {
		wg.Add(1)
		go func(i int, name string, quotaProvider provider.QuotaProvider) {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					s.logger.Printf("usage: quota %s: panic: %v", name, rec)
				}
			}()
			ctx, cancel := context.WithTimeout(r.Context(), defaultModelsTimeout)
			defer cancel()
			quota, err := quotaProvider.Quota(ctx)
			if err != nil || quota == nil {
				return
			}
			quotas[i] = quota
			persistQuota(name, quota)
		}(i, target.name, target.p)
	}
	wg.Wait()

	for i, target := range liveTargets {
		q := quotas[i]
		if q == nil {
			q = decodePersisted(target.name)
		}
		if q == nil {
			continue
		}
		entry := providers[target.name]
		entry.Quota = q
		providers[target.name] = entry
	}

	// Apply tiers after quotas so an out-of-band probe that learns the plan
	// (Claude's stored login) is reflected on the first request too.
	for name := range providers {
		tiered, ok := s.providers[name].(interface{ Tier() *provider.TierInfo })
		if !ok || tiered == nil {
			continue
		}
		if tier := tiered.Tier(); tier != nil {
			entry := providers[name]
			entry.Tier = tier
			providers[name] = entry
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"providers": providers,
	})
}
