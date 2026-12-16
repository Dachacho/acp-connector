package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

type usagePayload struct {
	Providers map[string]struct {
		Tier    *provider.TierInfo  `json:"tier"`
		Quota   *provider.QuotaInfo `json:"quota"`
		Today   store.UsageBucket   `json:"today"`
		Week    store.UsageBucket   `json:"week"`
		AllTime store.UsageBucket   `json:"allTime"`
	} `json:"providers"`
}

func TestTrackUsagePersistsAndMerges(t *testing.T) {
	env := newTestEnv(t, "")
	const threadID = "thr_usage_test"

	// A context-only update is live telemetry and must not create a usage row.
	env.server.trackUsage(threadID, store.ProviderOpenCode, "deepseek-v4", &provider.UsageInfo{
		Provider:    store.ProviderOpenCode,
		Model:       "deepseek-v4",
		ContextUsed: 321,
		ContextSize: 1000,
	})

	first := env.server.threadUsageFor(threadID)
	if first == nil {
		t.Fatal("threadUsageFor returned nil after a context update")
	}
	if first.ContextUsed != 321 || first.ContextSize != 1000 {
		t.Fatalf("context usage = %+v, want 321/1000", first)
	}
	if first.Provider != store.ProviderOpenCode || first.Model != "deepseek-v4" {
		t.Errorf("provider/model = %q/%q", first.Provider, first.Model)
	}

	summary, err := env.store.UsageSummary()
	if err != nil {
		t.Fatalf("usage summary: %v", err)
	}
	if len(summary) != 0 {
		t.Fatalf("context-only update persisted usage: %+v", summary)
	}

	// A final event without context numbers must persist the turn while keeping
	// the context window reading from the earlier update.
	env.server.trackUsage(threadID, store.ProviderOpenCode, "deepseek-v4", &provider.UsageInfo{
		InputTokens:  10,
		OutputTokens: 5,
		TotalTokens:  15,
		CostUSD:      0.02,
		Final:        true,
	})

	merged := env.server.threadUsageFor(threadID)
	if merged == nil {
		t.Fatal("threadUsageFor returned nil after a final update")
	}
	if merged.ContextUsed != 321 || merged.ContextSize != 1000 {
		t.Errorf("context usage = %+v, want preserved 321/1000", merged)
	}
	if merged.InputTokens != 10 || merged.OutputTokens != 5 || merged.TotalTokens != 15 || merged.CostUSD != 0.02 {
		t.Errorf("token usage = %+v, want 10/5/15/$0.02", merged)
	}
	if merged.Provider != store.ProviderOpenCode || merged.Model != "deepseek-v4" {
		t.Errorf("provider/model = %q/%q, want preserved", merged.Provider, merged.Model)
	}

	// threadUsageFor must hand out copies, not the map's pointer.
	merged.ContextUsed = 999
	if again := env.server.threadUsageFor(threadID); again.ContextUsed != 321 {
		t.Errorf("threadUsageFor shared mutable state: contextUsed = %d", again.ContextUsed)
	}

	summary, err = env.store.UsageSummary()
	if err != nil {
		t.Fatalf("usage summary: %v", err)
	}
	opencode, ok := summary[store.ProviderOpenCode]
	if !ok {
		t.Fatalf("usage summary = %+v, missing opencode", summary)
	}
	if opencode.Today.Turns != 1 || opencode.Today.TotalTokens != 15 || opencode.Today.CostUSD != 0.02 {
		t.Errorf("today bucket = %+v, want one 15-token/$0.02 turn", opencode.Today)
	}
}

// Codex streams running per-turn totals on non-final updates before its final
// tally. Only the final one is a billable row, or one turn is counted many
// times over.
func TestTrackUsageRecordsOnlyFinalRunningTotals(t *testing.T) {
	env := newTestEnv(t, "")
	const threadID = "thr_usage_running"
	for _, total := range []int64{13000, 27000, 41000, 56000} {
		env.server.trackUsage(threadID, store.ProviderCodex, "default", &provider.UsageInfo{
			Provider: store.ProviderCodex, InputTokens: total, TotalTokens: total,
		})
	}
	env.server.trackUsage(threadID, store.ProviderCodex, "default", &provider.UsageInfo{
		Provider: store.ProviderCodex, InputTokens: 56000, TotalTokens: 56000, Final: true,
	})
	summary, err := env.store.UsageSummary()
	if err != nil {
		t.Fatal(err)
	}
	if got := summary[store.ProviderCodex].Today; got.Turns != 1 || got.TotalTokens != 56000 {
		t.Fatalf("codex today = %+v, want one 56000-token turn", got)
	}
}

func TestUsageAggregatesProviders(t *testing.T) {
	env := newTestEnv(t, "")
	env.acp.setTier(&provider.TierInfo{
		Name:       "Google AI Pro",
		ID:         "pro",
		UpgradeURI: "https://example.test/upgrade",
	})

	for _, event := range []store.UsageEvent{
		{
			Provider:     store.ProviderACP,
			Model:        "gemini",
			InputTokens:  100,
			OutputTokens: 50,
			TotalTokens:  150,
			CostUSD:      0.5,
		},
		{
			Provider:     store.ProviderOpenCode,
			Model:        "deepseek",
			InputTokens:  10,
			OutputTokens: 5,
			TotalTokens:  15,
			CostUSD:      0.02,
		},
	} {
		if err := env.store.RecordUsage(event); err != nil {
			t.Fatalf("record usage: %v", err)
		}
	}
	usage := decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))

	acp, ok := usage.Providers[store.ProviderACP]
	if !ok {
		t.Fatalf("usage providers = %+v, missing acp", usage.Providers)
	}
	if acp.Today.Turns != 1 || acp.Today.TotalTokens != 150 || acp.Today.CostUSD != 0.5 {
		t.Errorf("acp today = %+v", acp.Today)
	}
	if acp.Week.TotalTokens != 150 || acp.AllTime.TotalTokens != 150 {
		t.Errorf("acp week/allTime = %+v / %+v", acp.Week, acp.AllTime)
	}
	if acp.Tier == nil || acp.Tier.Name != "Google AI Pro" || acp.Tier.ID != "pro" {
		t.Errorf("acp tier = %+v", acp.Tier)
	}

	opencode, ok := usage.Providers[store.ProviderOpenCode]
	if !ok {
		t.Fatalf("usage providers = %+v, missing opencode", usage.Providers)
	}
	if opencode.Today.Turns != 1 || opencode.Today.TotalTokens != 15 || opencode.Today.CostUSD != 0.02 {
		t.Errorf("opencode today = %+v", opencode.Today)
	}
	if opencode.Tier != nil {
		t.Errorf("opencode tier = %+v, want nil", opencode.Tier)
	}
}

func TestUsageSurfacesProviderQuota(t *testing.T) {
	env := newTestEnv(t, "")
	if err := env.store.RecordUsage(store.UsageEvent{
		Provider:     store.ProviderOpenCode,
		Model:        "deepseek",
		InputTokens:  10,
		OutputTokens: 5,
		TotalTokens:  15,
	}); err != nil {
		t.Fatalf("record usage: %v", err)
	}

	acpQuota := &provider.QuotaInfo{
		Provider: store.ProviderACP,
		Plan:     "Google AI Pro",
		Source:   "tier",
		UsageURL: "https://antigravity.test/upgrade",
	}
	env.acp.setQuota(acpQuota, nil)

	openCodeQuota := &provider.QuotaInfo{
		Provider: "opencode",
		Plan:     "OpenCode Go",
		Source:   "live",
		UsageURL: "https://console.test/usage",
		Windows: []provider.QuotaWindow{
			{Label: "Rolling", UsedPercent: 25, RemainingPercent: 75, ResetsAt: 1797085000000},
			{Label: "Weekly", UsedPercent: 12, RemainingPercent: 88},
		},
		Budgets: []provider.QuotaBudget{
			{ID: "bud_1", LimitUSD: 50, SpentUSD: 12.5},
		},
	}
	env.opencode.setQuota(openCodeQuota, nil)

	usage := decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))

	acp, ok := usage.Providers[store.ProviderACP]
	if !ok || acp.Quota == nil {
		t.Fatalf("acp entry = %+v, want quota", acp)
	}
	if acp.Quota.Plan != "Google AI Pro" || acp.Quota.Source != "tier" ||
		acp.Quota.UsageURL != "https://antigravity.test/upgrade" {
		t.Errorf("acp quota = %+v", acp.Quota)
	}

	opencode, ok := usage.Providers[store.ProviderOpenCode]
	if !ok || opencode.Quota == nil {
		t.Fatalf("opencode entry = %+v, want quota", opencode)
	}
	if opencode.Quota.Plan != "OpenCode Go" || opencode.Quota.Source != "live" {
		t.Errorf("opencode quota = %+v", opencode.Quota)
	}
	if len(opencode.Quota.Windows) != 2 || opencode.Quota.Windows[0].Label != "Rolling" ||
		opencode.Quota.Windows[0].RemainingPercent != 75 {
		t.Errorf("opencode windows = %+v", opencode.Quota.Windows)
	}
	if len(opencode.Quota.Budgets) != 1 || opencode.Quota.Budgets[0].LimitUSD != 50 {
		t.Errorf("opencode budgets = %+v", opencode.Quota.Budgets)
	}
	if opencode.Today.Turns != 1 || opencode.Today.TotalTokens != 15 {
		t.Errorf("opencode local stats = %+v, want the recorded 15-token turn", opencode.Today)
	}

	// Clearing the live quota falls back to the last-known persisted snapshot;
	// local stats stay attached either way.
	env.opencode.setQuota(nil, nil)
	usage = decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))
	opencode = usage.Providers[store.ProviderOpenCode]
	if opencode.Quota == nil || opencode.Quota.Plan != "OpenCode Go" ||
		len(opencode.Quota.Windows) != 2 || opencode.Quota.Windows[0].RemainingPercent != 75 {
		t.Errorf("opencode quota = %+v after clearing live, want persisted last-known quota", opencode.Quota)
	}
	if opencode.Today.TotalTokens != 15 {
		t.Errorf("opencode local stats = %+v after clearing quota, want preserved", opencode.Today)
	}
}

func TestUsageShowsClaudePlanAndLimitsBeforeAnyTurn(t *testing.T) {
	claude := newFakeProvider(store.ProviderClaude, nil)
	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.Providers[store.ProviderClaude] = claude
	})
	claude.setTier(&provider.TierInfo{Name: "Claude Pro"})
	claude.setQuota(&provider.QuotaInfo{
		Provider: store.ProviderClaude,
		Plan:     "Claude Pro",
		Source:   "live",
		Windows: []provider.QuotaWindow{
			{Label: "5-hour limit", UsedPercent: 18.9, RemainingPercent: 81.1, ResetsAt: 1797343800000},
			{Label: "Weekly limit", UsedPercent: 2.5, RemainingPercent: 97.5, ResetsAt: 1797627600000},
		},
	}, nil)

	usage := decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))
	claudeEntry, ok := usage.Providers[store.ProviderClaude]
	if !ok {
		t.Fatalf("usage providers = %+v, missing claude", usage.Providers)
	}
	if claudeEntry.Tier == nil || claudeEntry.Tier.Name != "Claude Pro" {
		t.Errorf("claude tier = %+v, want Claude Pro", claudeEntry.Tier)
	}
	if claudeEntry.Quota == nil || claudeEntry.Quota.Plan != "Claude Pro" || claudeEntry.Quota.Source != "live" {
		t.Fatalf("claude quota = %+v", claudeEntry.Quota)
	}
	if len(claudeEntry.Quota.Windows) != 2 || claudeEntry.Quota.Windows[0].Label != "5-hour limit" ||
		claudeEntry.Quota.Windows[1].Label != "Weekly limit" {
		t.Errorf("claude windows = %+v", claudeEntry.Quota.Windows)
	}
	if claudeEntry.Today.Turns != 0 || claudeEntry.AllTime.TotalTokens != 0 {
		t.Errorf("claude local stats = %+v/%+v, want zero", claudeEntry.Today, claudeEntry.AllTime)
	}
}

func TestUsageQuotaErrorsDegradeCleanly(t *testing.T) {
	env := newTestEnv(t, "")
	env.acp.setTier(&provider.TierInfo{Name: "Google AI Pro", ID: "pro"})
	env.acp.setQuota(&provider.QuotaInfo{
		Provider: store.ProviderACP,
		Plan:     "Google AI Pro",
		Source:   "tier",
	}, nil)
	env.opencode.setQuota(nil, errors.New("quota upstream exploded"))

	resp := env.do(t, http.MethodGet, "/api/usage", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("usage status = %d, want 200 despite quota error", resp.StatusCode)
	}
	usage := decodeResponse[usagePayload](t, resp)

	if acp := usage.Providers[store.ProviderACP]; acp.Quota == nil || acp.Quota.Plan != "Google AI Pro" {
		t.Errorf("acp quota = %+v, want attached despite opencode failure", acp.Quota)
	}
	if opencode := usage.Providers[store.ProviderOpenCode]; opencode.Quota != nil {
		t.Errorf("opencode quota = %+v, want nil after quota error with no saved snapshot", opencode.Quota)
	}
	if opencode := usage.Providers[store.ProviderOpenCode]; opencode.Today.Turns != 0 {
		t.Errorf("opencode local stats = %+v, want the zero-value bucket", opencode.Today)
	}
}

func TestUsagePersistsLiveQuotaAndFallsBackOnError(t *testing.T) {
	env := newTestEnv(t, "")
	live := &provider.QuotaInfo{
		Provider: store.ProviderACP,
		Plan:     "Google AI Pro",
		Source:   "live",
		UsageURL: "https://antigravity.test/usage",
		Windows: []provider.QuotaWindow{
			{Label: "Gemini · 5-hour", UsedPercent: 25, RemainingPercent: 75, ResetsAt: 1797085000000},
			{Label: "Gemini · Weekly", UsedPercent: 12, RemainingPercent: 88},
		},
		FetchedAt: 1234,
	}
	env.acp.setQuota(live, nil)

	usage := decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))
	if got := usage.Providers[store.ProviderACP].Quota; got == nil || got.Source != "live" ||
		len(got.Windows) != 2 || got.Windows[0].RemainingPercent != 75 {
		t.Fatalf("live acp quota = %+v, want live snapshot", got)
	}

	persisted, err := env.store.LoadProviderQuotas()
	if err != nil {
		t.Fatalf("LoadProviderQuotas: %v", err)
	}
	raw := persisted[store.ProviderACP]
	if raw == "" {
		t.Fatal("live acp quota was not persisted")
	}
	var saved provider.QuotaInfo
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatalf("decode persisted quota: %v", err)
	}
	if saved.Plan != "Google AI Pro" || saved.Source != "live" ||
		len(saved.Windows) != 2 || saved.Windows[0].RemainingPercent != 75 {
		t.Fatalf("persisted acp quota = %+v", saved)
	}

	// A timed-out or errored live probe must still serve the last-known quota.
	env.acp.setQuota(nil, errors.New("quota probe timed out"))
	usage = decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))
	got := usage.Providers[store.ProviderACP].Quota
	if got == nil || got.Plan != "Google AI Pro" || len(got.Windows) != 2 ||
		got.Windows[1].RemainingPercent != 88 {
		t.Fatalf("acp quota after live error = %+v, want persisted fallback", got)
	}

	// A nil live result (signed out / cold probe without a snapshot) also
	// falls back rather than blanking the drawer.
	env.acp.setQuota(nil, nil)
	usage = decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))
	if got := usage.Providers[store.ProviderACP].Quota; got == nil || got.Plan != "Google AI Pro" {
		t.Fatalf("acp quota after live nil = %+v, want persisted fallback", got)
	}
}

func TestUsageUsesPersistedQuotaBeforeAnyLiveAnswer(t *testing.T) {
	env := newTestEnv(t, "")
	saved := &provider.QuotaInfo{
		Provider: store.ProviderOpenCode,
		Plan:     "OpenCode Go",
		Source:   "live",
		Windows:  []provider.QuotaWindow{{Label: "Rolling", UsedPercent: 40, RemainingPercent: 60}},
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.SaveProviderQuota(store.ProviderOpenCode, string(raw)); err != nil {
		t.Fatalf("SaveProviderQuota: %v", err)
	}
	env.opencode.setQuota(nil, errors.New("cold probe still warming"))

	usage := decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))
	got := usage.Providers[store.ProviderOpenCode].Quota
	if got == nil || got.Plan != "OpenCode Go" || len(got.Windows) != 1 || got.Windows[0].UsedPercent != 40 {
		t.Fatalf("opencode quota = %+v, want persisted snapshot", got)
	}
}

type passiveFakeProvider struct {
	*fakeProvider
	passive   *provider.QuotaInfo
	liveCalls atomic.Int32
}

func (p *passiveFakeProvider) PassiveQuota() *provider.QuotaInfo {
	return p.passive
}

func (p *passiveFakeProvider) Quota(ctx context.Context) (*provider.QuotaInfo, error) {
	p.liveCalls.Add(1)
	return p.fakeProvider.Quota(ctx)
}

func TestUsagePassiveDoesNotProbeIdleProvider(t *testing.T) {
	p := &passiveFakeProvider{fakeProvider: newFakeProvider(store.ProviderCodex, nil)}
	p.setQuota(&provider.QuotaInfo{
		Provider: store.ProviderCodex,
		Plan:     "Pro",
		Source:   "live",
		Windows:  []provider.QuotaWindow{{Label: "5-hour", UsedPercent: 70, RemainingPercent: 30}},
	}, nil)

	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.Providers[store.ProviderCodex] = p
	})

	// Seed SQLite with a persisted snapshot so Codex is idle with no in-memory cache.
	saved := &provider.QuotaInfo{
		Provider: store.ProviderCodex,
		Plan:     "Pro",
		Source:   "live",
		Windows:  []provider.QuotaWindow{{Label: "5-hour", UsedPercent: 20, RemainingPercent: 80}},
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.SaveProviderQuota(store.ProviderCodex, string(raw)); err != nil {
		t.Fatal(err)
	}

	// Passive GET /api/usage must serve the persisted snapshot without probing.
	usage := decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))
	if got := usage.Providers[store.ProviderCodex].Quota; got == nil || len(got.Windows) != 1 || got.Windows[0].UsedPercent != 20 {
		t.Fatalf("passive usage codex quota = %+v, want persisted 20%%", got)
	}
	if calls := p.liveCalls.Load(); calls != 0 {
		t.Fatalf("passive /api/usage called live Quota %d times, want 0", calls)
	}

	// In-memory passive quota (e.g. streamed by a turn) wins over stale SQLite
	// and persists itself without calling live Quota.
	p.passive = &provider.QuotaInfo{
		Provider: store.ProviderCodex,
		Plan:     "Pro",
		Source:   "live",
		Windows:  []provider.QuotaWindow{{Label: "5-hour", UsedPercent: 45, RemainingPercent: 55}},
	}
	usage = decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage", nil, ""))
	if got := usage.Providers[store.ProviderCodex].Quota; got == nil || len(got.Windows) != 1 || got.Windows[0].UsedPercent != 45 {
		t.Fatalf("passive in-memory codex quota = %+v, want 45%%", got)
	}
	if calls := p.liveCalls.Load(); calls != 0 {
		t.Fatalf("passive /api/usage with in-memory quota called live Quota %d times, want 0", calls)
	}

	// Explicit ?refresh=1 runs the live probe and updates the persisted snapshot.
	usage = decodeResponse[usagePayload](t, env.do(t, http.MethodGet, "/api/usage?refresh=1", nil, ""))
	if got := usage.Providers[store.ProviderCodex].Quota; got == nil || len(got.Windows) != 1 || got.Windows[0].UsedPercent != 70 {
		t.Fatalf("refresh codex quota = %+v, want live 70%%", got)
	}
	if calls := p.liveCalls.Load(); calls != 1 {
		t.Fatalf("refresh /api/usage?refresh=1 called live Quota %d times, want 1", calls)
	}
}
