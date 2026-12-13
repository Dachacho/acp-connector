package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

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
