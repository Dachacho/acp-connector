package httpapi

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	settingDailyTokens  = "limit_daily_tokens"
	settingDailyCostUSD = "limit_daily_cost_usd"
)

// usageLimits is the user-configured daily budget. Zero means "no limit".
type usageLimits struct {
	DailyTokens  int64   `json:"dailyTokens"`
	DailyCostUSD float64 `json:"dailyCostUsd"`
}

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

	// Context-only updates are live telemetry, not billable usage rows.
	if !u.Final && u.InputTokens <= 0 && u.OutputTokens <= 0 && u.TotalTokens <= 0 && u.CostUSD <= 0 {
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

// handleUsage serves GET /api/usage: per-provider window aggregates plus the
// configured daily budget and any subscription quota snapshot.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	summary, err := s.store.UsageSummary()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	limits, err := s.readUsageLimits()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// The UI always renders provider cards, even with no usage yet.
	providers := make(map[string]usageProviderSummary, 3)
	for _, name := range []string{store.ProviderACP, store.ProviderOpenCode, store.ProviderCodex} {
		entry := summary[name]
		providers[name] = usageProviderSummary{
			Today:   entry.Today,
			Week:    entry.Week,
			AllTime: entry.AllTime,
		}
	}

	if acp := s.providers[store.ProviderACP]; acp != nil {
		if tiered, ok := acp.(interface{ Tier() *provider.TierInfo }); ok {
			if tier := tiered.Tier(); tier != nil {
				entry := providers[store.ProviderACP]
				entry.Tier = tier
				providers[store.ProviderACP] = entry
			}
		}
	}

	// Quota is a best-effort enrichment: a provider that cannot answer (signed
	// out, upstream down, or no session observed yet) must not fail the whole
	// usage response.
	for name := range providers {
		p := s.providers[name]
		quotaProvider, ok := p.(provider.QuotaProvider)
		if !ok || quotaProvider == nil {
			continue
		}
		quota, err := quotaProvider.Quota(r.Context())
		if err != nil || quota == nil {
			continue
		}
		entry := providers[name]
		entry.Quota = quota
		providers[name] = entry
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"providers": providers,
		"limits":    limits,
	})
}

// usageLimitsRequest distinguishes an omitted limit from an explicit null or
// zero. null is already rejected by decodeJSON.
type usageLimitsRequest struct {
	DailyTokens  *int64   `json:"dailyTokens"`
	DailyCostUSD *float64 `json:"dailyCostUsd"`
}

// handleUsageLimits serves PUT /api/usage/limits. Omitted limits keep their
// stored value; at least one must be present.
func (s *Server) handleUsageLimits(w http.ResponseWriter, r *http.Request) {
	var req usageLimitsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.DailyTokens == nil && req.DailyCostUSD == nil {
		writeError(w, http.StatusBadRequest, "dailyTokens or dailyCostUsd is required")
		return
	}

	limits, err := s.readUsageLimits()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if req.DailyTokens != nil {
		if *req.DailyTokens < 0 {
			writeError(w, http.StatusBadRequest, "dailyTokens must not be negative")
			return
		}
		limits.DailyTokens = *req.DailyTokens
	}
	if req.DailyCostUSD != nil {
		cost := *req.DailyCostUSD
		if math.IsNaN(cost) || math.IsInf(cost, 0) {
			writeError(w, http.StatusBadRequest, "dailyCostUsd must be a finite number")
			return
		}
		if cost < 0 {
			writeError(w, http.StatusBadRequest, "dailyCostUsd must not be negative")
			return
		}
		// JSON can encode -0.0; normalize it so the persisted string is "0".
		if cost == 0 {
			cost = 0
		}
		limits.DailyCostUSD = cost
	}

	if err := s.store.SetSetting(settingDailyTokens, strconv.FormatInt(limits.DailyTokens, 10)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.store.SetSetting(settingDailyCostUSD, strconv.FormatFloat(limits.DailyCostUSD, 'f', -1, 64)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"limits": limits})
}

// readUsageLimits reads the persisted budget. Missing or malformed values fall
// back to zero, meaning no limit.
func (s *Server) readUsageLimits() (usageLimits, error) {
	var limits usageLimits
	rawTokens, err := s.store.GetSetting(settingDailyTokens)
	if err != nil {
		return limits, err
	}
	if value, parseErr := strconv.ParseInt(strings.TrimSpace(rawTokens), 10, 64); parseErr == nil && value >= 0 {
		limits.DailyTokens = value
	}

	rawCost, err := s.store.GetSetting(settingDailyCostUSD)
	if err != nil {
		return limits, err
	}
	if value, parseErr := strconv.ParseFloat(strings.TrimSpace(rawCost), 64); parseErr == nil && value >= 0 {
		limits.DailyCostUSD = value
	}
	return limits, nil
}
