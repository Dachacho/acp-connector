package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Tier returns the subscription tier reported by the agent, if observed or
// learned from an out-of-band quota probe.
func (o *ACPProvider) Tier() *TierInfo {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.tier == nil {
		return nil
	}
	cp := *o.tier
	return &cp
}

// rememberTier fills the tier snapshot from a live probe when the wire has not
// reported one, so Tier() and Quota() agree on the plan.
func (o *ACPProvider) rememberTier(tier *TierInfo) {
	if tier == nil || strings.TrimSpace(tier.Name) == "" {
		return
	}
	o.mu.Lock()
	if o.tier == nil || strings.TrimSpace(o.tier.Name) == "" {
		cp := *tier
		o.tier = &cp
	}
	o.mu.Unlock()
}

// Quota implements QuotaProvider without spawning an ACP child. Antigravity
// reports the subscription tier on session/new and live percentages come from
// `agy usage --json`; Claude reports plan/meters from notifications and falls
// back to its OAuth usage endpoint. Both read the same signed-in account out of
// band. When the probe cannot answer (signed out, too old, offline) whatever
// the wire already reported is still returned.
func (o *ACPProvider) Quota(ctx context.Context) (*QuotaInfo, error) {
	if err := ctx.Err(); err != nil && o.cachedLiveQuota() == nil {
		return nil, err
	}
	o.mu.Lock()
	var tier *TierInfo
	if o.tier != nil {
		cp := *o.tier
		tier = &cp
	}
	windows := append([]QuotaWindow(nil), o.quotaWindows...)
	quotaWindowsAt := o.quotaWindowsAt
	o.mu.Unlock()

	freshWire := len(windows) > 0 && !quotaWindowsAt.IsZero() && time.Since(quotaWindowsAt) < acpUsageCacheTTL
	var live *QuotaInfo
	if !freshWire {
		live = o.liveQuota(ctx)
		if live != nil {
			if len(live.Windows) > 0 {
				windows = append([]QuotaWindow(nil), live.Windows...)
			}
			if strings.TrimSpace(live.Plan) != "" {
				if tier == nil {
					tier = &TierInfo{Name: live.Plan, UpgradeURI: live.UsageURL}
					o.rememberTier(tier)
				} else if tier.UpgradeURI == "" && live.UsageURL != "" {
					cp := *tier
					cp.UpgradeURI = live.UsageURL
					tier = &cp
				}
			}
		}
	}

	if tier == nil && len(windows) == 0 {
		return nil, nil
	}
	info := &QuotaInfo{
		Provider:  o.cfg.Name,
		Source:    "tier",
		FetchedAt: time.Now().UnixMilli(),
	}
	if tier != nil {
		info.Plan = tier.Name
		info.UsageURL = tier.UpgradeURI
	}
	if live != nil {
		if live.UsageURL != "" {
			info.UsageURL = live.UsageURL
		}
		if live.FetchedAt > 0 {
			info.FetchedAt = live.FetchedAt
		}
		if len(live.Budgets) > 0 {
			info.Budgets = append([]QuotaBudget(nil), live.Budgets...)
		}
	}
	if len(windows) > 0 {
		info.Source = "live"
		info.Windows = windows
	}
	return info, nil
}

// PassiveQuota implements PassiveQuotaProvider. It returns whatever tier,
// wire-reported windows, or cached out-of-band snapshot is already in memory
// without spawning an idle CLI or making a network call.
func (o *ACPProvider) PassiveQuota() *QuotaInfo {
	o.mu.Lock()
	var tier *TierInfo
	if o.tier != nil {
		cp := *o.tier
		tier = &cp
	}
	windows := append([]QuotaWindow(nil), o.quotaWindows...)
	quotaWindowsAt := o.quotaWindowsAt
	o.mu.Unlock()

	live := o.cachedLiveQuota()
	if live != nil {
		// Prefer the cached live probe windows unless wire windows are newer.
		if len(live.Windows) > 0 && (len(windows) == 0 || quotaWindowsAt.UnixMilli() <= live.FetchedAt) {
			windows = append([]QuotaWindow(nil), live.Windows...)
		}
		if strings.TrimSpace(live.Plan) != "" {
			if tier == nil {
				tier = &TierInfo{Name: live.Plan, UpgradeURI: live.UsageURL}
			} else if tier.UpgradeURI == "" && live.UsageURL != "" {
				cp := *tier
				cp.UpgradeURI = live.UsageURL
				tier = &cp
			}
		}
	}

	if tier == nil && len(windows) == 0 {
		return nil
	}
	info := &QuotaInfo{
		Provider:  o.cfg.Name,
		Source:    "tier",
		FetchedAt: quotaWindowsAt.UnixMilli(),
	}
	if tier != nil {
		info.Plan = tier.Name
		info.UsageURL = tier.UpgradeURI
	}
	if live != nil {
		if live.UsageURL != "" {
			info.UsageURL = live.UsageURL
		}
		if live.FetchedAt > info.FetchedAt {
			info.FetchedAt = live.FetchedAt
		}
		if len(live.Budgets) > 0 {
			info.Budgets = append([]QuotaBudget(nil), live.Budgets...)
		}
	}
	if len(windows) > 0 {
		info.Source = "live"
		info.Windows = windows
	}
	return info
}

// cachedLiveQuota returns the last out-of-band quota snapshot, fresh or stale.
func (o *ACPProvider) cachedLiveQuota() *QuotaInfo {
	o.usageMu.Lock()
	defer o.usageMu.Unlock()
	return cloneQuotaInfo(o.usageQuota)
}

// liveQuota returns the out-of-band quota snapshot, cached for
// acpUsageCacheTTL. A cold probe runs detached from the caller's deadline so an
// idle-reaped CLI (or a slow `agy usage`) still finishes and warms the cache.
// Failures are cached too: a signed-out account must not spawn a probe on every
// /api/usage poll, and the last good snapshot is kept as a fallback.
func (o *ACPProvider) liveQuota(ctx context.Context) *QuotaInfo {
	if o.cfg.QuotaProbe == nil && o.cfg.UsageProbe == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return o.cachedLiveQuota()
	}

	o.usageMu.Lock()
	if o.usageProbed && time.Since(o.usageCheckedAt) < acpUsageCacheTTL {
		cached := cloneQuotaInfo(o.usageQuota)
		o.usageMu.Unlock()
		return cached
	}
	stale := cloneQuotaInfo(o.usageQuota)
	o.usageMu.Unlock()

	o.usageFlight.run(ctx, o.closedCh, acpUsageProbeTimeout+time.Second, func(probeCtx context.Context) {
		var probed *QuotaInfo
		if o.cfg.QuotaProbe != nil {
			info, _ := o.cfg.QuotaProbe(probeCtx)
			probed = cloneQuotaInfo(info)
		} else {
			windows, _ := o.cfg.UsageProbe(probeCtx)
			if len(windows) > 0 {
				probed = &QuotaInfo{Windows: windows}
			}
		}
		// A timed-out or shut-down probe says nothing about the account; retry
		// later and leave the cached snapshot intact.
		if probeCtx.Err() != nil {
			return
		}
		o.usageMu.Lock()
		if probed != nil {
			o.usageQuota = cloneQuotaInfo(probed)
		}
		o.usageCheckedAt = time.Now()
		o.usageProbed = true
		o.usageMu.Unlock()
	})

	o.usageMu.Lock()
	defer o.usageMu.Unlock()
	if o.usageProbed && time.Since(o.usageCheckedAt) < acpUsageCacheTTL {
		return cloneQuotaInfo(o.usageQuota)
	}
	// The caller gave up while the detached probe is still running (or the
	// cache expired and the probe failed): fall back to the last good snapshot.
	if o.usageQuota != nil {
		return cloneQuotaInfo(o.usageQuota)
	}
	return stale
}

// defaultACPUsageProbe shells out to the vendor CLI instead of guessing a
// private Google endpoint. Credential variables that would switch the CLI into
// API-key/Vertex mode are stripped so the probe reads the same account as the
// ACP child.
func defaultACPUsageProbe(cfg ACPConfig) func(context.Context) ([]QuotaWindow, error) {
	return func(ctx context.Context) ([]QuotaWindow, error) {
		binary := strings.TrimSpace(cfg.Binary)
		if binary == "" {
			binary = DetectACPBinary()
		}
		if binary == "" {
			return nil, errors.New("acp: no antigravity binary for usage probe")
		}

		probeCtx, cancel := context.WithTimeout(ctx, acpUsageProbeTimeout)
		defer cancel()

		cmd := exec.CommandContext(probeCtx, binary, "usage", "--json")
		cmd.Dir = cfg.WorkDir
		cmd.Env = acpUsageEnvironment(sanitizedEnv(os.Environ()))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		// Never let a helper that inherited stdout keep Output blocked.
		cmd.WaitDelay = 2 * time.Second
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("acp: usage probe: %w", err)
		}
		return parseACPUsageOutput(out, time.Now())
	}
}

// acpUsageEnvBlocklist are the variables that change which account or backend
// the CLI talks to. An inherited API key must not shadow the OAuth sign-in.
var acpUsageEnvBlocklist = map[string]struct{}{
	"AGY_ACP_CCPA_PROJECT":           {},
	"AGY_ACP_ENABLE_OAUTH":           {},
	"AGY_ACP_FORCE_FILE_STORAGE":     {},
	"AGY_CLI_DISABLE_AUTO_UPDATE":    {},
	"CLOUDSDK_CORE_PROJECT":          {},
	"GCLOUD_PROJECT":                 {},
	"GEMINI_API_KEY":                 {},
	"GEMINI_HOME":                    {},
	"GOOGLE_API_KEY":                 {},
	"GOOGLE_APPLICATION_CREDENTIALS": {},
	"GOOGLE_CLOUD_LOCATION":          {},
	"GOOGLE_CLOUD_PROJECT":           {},
	"GOOGLE_CLOUD_QUOTA_PROJECT":     {},
	"GOOGLE_GENAI_USE_VERTEXAI":      {},
}

func acpUsageEnvironment(environ []string) []string {
	out := make([]string, 0, len(environ)+1)
	for _, entry := range environ {
		key := entry
		if i := strings.IndexByte(entry, '='); i >= 0 {
			key = entry[:i]
		}
		if _, blocked := acpUsageEnvBlocklist[strings.ToUpper(key)]; blocked {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "AGY_CLI_DISABLE_AUTO_UPDATE=true")
}

// acpUsageOutput mirrors `agy usage --json`. Only the fields needed for the
// meters are decoded; the CLI also returns human-readable descriptions.
type acpUsageOutput struct {
	Status  string `json:"status"`
	Command struct {
		Data struct {
			Groups []acpUsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type acpUsageGroup struct {
	Name    string           `json:"name"`
	Buckets []acpUsageBucket `json:"buckets"`
}

type acpUsageBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

// parseACPUsageOutput converts the CLI's quota groups into UI meters. Groups
// stay in CLI order; within a group the 5-hour window precedes the weekly one.
func parseACPUsageOutput(raw []byte, now time.Time) ([]QuotaWindow, error) {
	var payload acpUsageOutput
	if err := json.Unmarshal(bytes.TrimSpace(raw), &payload); err != nil {
		return nil, fmt.Errorf("acp: decode usage probe: %w", err)
	}
	if payload.Status != "SUCCESS" {
		return nil, fmt.Errorf("acp: usage probe status %q", payload.Status)
	}

	var windows []QuotaWindow
	for _, group := range payload.Command.Data.Groups {
		prefix := strings.TrimSpace(group.Name)
		if prefix == "" {
			prefix = "Antigravity"
		}

		type ranked struct {
			rank   int
			window QuotaWindow
		}
		rankedWindows := make([]ranked, 0, len(group.Buckets))
		for _, bucket := range group.Buckets {
			if bucket.RemainingFraction == nil || math.IsNaN(*bucket.RemainingFraction) || math.IsInf(*bucket.RemainingFraction, 0) {
				continue
			}
			remaining := math.Max(0, math.Min(1, *bucket.RemainingFraction))
			name, rank := acpUsageWindowName(bucket)
			window := quotaWindowFromPercent(prefix+" · "+name, (1-remaining)*100, remaining <= 0, 0)
			if reset := acpUsageResetMillis(bucket.ResetTime, now); reset > 0 {
				window.ResetsAt = reset
			}
			rankedWindows = append(rankedWindows, ranked{rank: rank, window: window})
		}
		sort.SliceStable(rankedWindows, func(i, j int) bool {
			return rankedWindows[i].rank < rankedWindows[j].rank
		})
		for _, item := range rankedWindows {
			windows = append(windows, item.window)
		}
	}
	if len(windows) == 0 {
		return nil, errors.New("acp: usage probe returned no usable windows")
	}
	return windows, nil
}

func acpUsageWindowName(bucket acpUsageBucket) (string, int) {
	switch bucket.Window {
	case "5h":
		return "5-hour", 0
	case "weekly":
		return "Weekly", 1
	case "monthly":
		return "Monthly", 2
	}
	name := strings.TrimSpace(bucket.Name)
	if name == "" {
		name = strings.TrimSpace(bucket.ID)
	}
	if name == "" {
		name = "Quota"
	}
	return name, 3
}

func acpUsageResetMillis(value string, now time.Time) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	reset, err := time.Parse(time.RFC3339, value)
	if err != nil || !reset.After(now) {
		return 0
	}
	return reset.UnixMilli()
}

// acpQuotaWindow is the optional quota window shape a future ACP version may
// include under _meta.antigravity.quota. Unknown fields are ignored.
type acpQuotaWindow struct {
	Label            string   `json:"label"`
	Name             string   `json:"name"`
	Percent          *float64 `json:"percent"`
	UsedPercent      *float64 `json:"usedPercent"`
	RemainingPercent *float64 `json:"remainingPercent"`
	Limited          bool     `json:"limited"`
	ResetsAt         int64    `json:"resetsAt"`
}

// parseACPQuotaWindows extracts quota windows from _meta.antigravity.quota.
// It accepts named rolling/weekly/monthly objects or a generic windows array.
func parseACPQuotaWindows(raw json.RawMessage) []QuotaWindow {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var payload struct {
		Rolling *acpQuotaWindow  `json:"rolling"`
		Weekly  *acpQuotaWindow  `json:"weekly"`
		Monthly *acpQuotaWindow  `json:"monthly"`
		Windows []acpQuotaWindow `json:"windows"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}

	var windows []QuotaWindow
	add := func(label string, window *acpQuotaWindow) {
		if window == nil {
			return
		}
		if converted, ok := window.toQuotaWindow(label); ok {
			windows = append(windows, converted)
		}
	}
	add("Rolling", payload.Rolling)
	add("Weekly", payload.Weekly)
	add("Monthly", payload.Monthly)
	for i, window := range payload.Windows {
		if converted, ok := window.toQuotaWindow("Window " + strconv.Itoa(i+1)); ok {
			windows = append(windows, converted)
		}
	}
	return windows
}

// toQuotaWindow converts one flexible ACP quota entry, deriving the missing
// percentage from used/remaining when necessary.
func (w acpQuotaWindow) toQuotaWindow(fallbackLabel string) (QuotaWindow, bool) {
	label := strings.TrimSpace(firstNonEmpty(w.Label, w.Name, fallbackLabel))
	var used float64
	switch {
	case w.UsedPercent != nil:
		used = *w.UsedPercent
	case w.Percent != nil:
		used = *w.Percent
	case w.RemainingPercent != nil:
		used = 100 - *w.RemainingPercent
	default:
		return QuotaWindow{}, false
	}
	return quotaWindowFromPercent(label, used, w.Limited, w.ResetsAt), true
}

// handleQuotaStatus caches the subscription meters claude-agent-acp pushes as
// `quota/status_update` (docs/PROTOCOL.md §4.6). Meters without a percentage
// (sent before the first turn) are skipped.
func (o *ACPProvider) handleQuotaStatus(raw json.RawMessage) {
	var params struct {
		Pools []struct {
			State  string `json:"state"`
			Meters []struct {
				Label       string   `json:"label"`
				UsedPercent *float64 `json:"usedPercent"`
				ResetsAt    string   `json:"resetsAt"`
				Status      string   `json:"status"`
			} `json:"meters"`
		} `json:"pools"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return
	}
	var windows []QuotaWindow
	for _, pool := range params.Pools {
		if pool.State == "unavailable" {
			continue
		}
		for _, m := range pool.Meters {
			if m.UsedPercent == nil || strings.TrimSpace(m.Label) == "" {
				continue
			}
			var resets int64
			if t, err := time.Parse(time.RFC3339, m.ResetsAt); err == nil {
				resets = t.UnixMilli()
			}
			limited := m.Status != "" && m.Status != "ok" && m.Status != "allowed"
			windows = append(windows, quotaWindowFromPercent(m.Label, *m.UsedPercent, limited, resets))
		}
	}
	if len(windows) == 0 {
		return
	}
	o.mu.Lock()
	o.quotaWindows = windows
	o.quotaWindowsAt = time.Now()
	o.mu.Unlock()
}

// handleAuthStatus keeps only the plan label ("Claude Pro") from
// `_auth/status_update`; account identity fields are deliberately ignored.
func (o *ACPProvider) handleAuthStatus(raw json.RawMessage) {
	var params struct {
		AuthStatus struct {
			Kind  string `json:"kind"`
			Label string `json:"label"`
		} `json:"authStatus"`
	}
	if err := json.Unmarshal(raw, &params); err != nil || params.AuthStatus.Kind != "account" {
		return
	}
	if label := strings.TrimSpace(params.AuthStatus.Label); label != "" {
		o.mu.Lock()
		o.tier = &TierInfo{Name: label}
		o.mu.Unlock()
	}
}
