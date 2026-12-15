package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClaudePlanLabel(t *testing.T) {
	tests := []struct {
		name string
		plan string
		tier string
		want string
	}{
		{"pro", "pro", "default_claude_ai", "Claude Pro"},
		{"max", "max", "", "Claude Max"},
		{"max 20x is ultra", "max", "max_20x", "Claude Ultra"},
		{"team", "team", "", "Claude Team"},
		{"already prefixed", "claude pro", "", "Claude Pro"},
		{"title cases words", "max 5x", "", "Claude Max 5x"},
		{"empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := claudePlanLabel(tt.plan, tt.tier); got != tt.want {
				t.Fatalf("claudePlanLabel(%q, %q) = %q, want %q", tt.plan, tt.tier, got, tt.want)
			}
		})
	}
}

func TestDecodeClaudeCredentials(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantToken string
		wantPlan  string
		wantTier  string
		wantErr   bool
	}{
		{
			name:      "valid",
			raw:       `{"claudeAiOauth":{"accessToken":"tok-1","refreshToken":"ignored","subscriptionType":"pro","rateLimitTier":"default_claude_ai","scopes":["a"]}}`,
			wantToken: "tok-1",
			wantPlan:  "pro",
			wantTier:  "default_claude_ai",
		},
		{
			name:    "missing token",
			raw:     `{"claudeAiOauth":{"subscriptionType":"pro"}}`,
			wantErr: true,
		},
		{
			name:    "blank token",
			raw:     `{"claudeAiOauth":{"accessToken":"   ","subscriptionType":"pro"}}`,
			wantErr: true,
		},
		{
			name:    "malformed",
			raw:     `not-json`,
			wantErr: true,
		},
		{
			name:    "empty",
			raw:     ``,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			creds, err := decodeClaudeCredentials([]byte(tt.raw))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("decodeClaudeCredentials(%q) = %+v, want error", tt.raw, creds)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeClaudeCredentials: %v", err)
			}
			if creds.AccessToken != tt.wantToken || creds.SubscriptionType != tt.wantPlan || creds.RateLimitTier != tt.wantTier {
				t.Fatalf("credentials = %+v", creds)
			}
		})
	}
}

func TestLoadClaudeCredentialsFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".credentials.json")
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":{"accessToken":"tok-file","subscriptionType":"max"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := loadClaudeCredentialsFile(path)
	if err != nil {
		t.Fatalf("loadClaudeCredentialsFile: %v", err)
	}
	if creds.AccessToken != "tok-file" || creds.SubscriptionType != "max" {
		t.Fatalf("credentials = %+v", creds)
	}

	if _, err := loadClaudeCredentialsFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing credentials file must error")
	}
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadClaudeCredentialsFile(path); err == nil {
		t.Fatal("credentials without token must error")
	}
}

func TestClaudeCredentialsFilePathHonorsConfigDir(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "/custom/claude")
	got, err := claudeCredentialsFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join("/custom/claude", ".credentials.json") {
		t.Fatalf("path = %q", got)
	}

	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("HOME", home)
	got, err = claudeCredentialsFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(home, ".claude", ".credentials.json") {
		t.Fatalf("path = %q", got)
	}
}

func TestParseClaudeUsage(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	reset5h := time.Date(2026, 12, 15, 14, 10, 0, 104408000, time.UTC).UnixMilli()
	resetWeek := time.Date(2026, 12, 18, 21, 0, 0, 0, time.UTC).UnixMilli()

	tests := []struct {
		name    string
		raw     string
		want    []QuotaWindow
		wantErr bool
	}{
		{
			name: "five hour and weekly",
			raw: `{
				"five_hour":{"utilization":37.0,"utilization_precise":36.5,"resets_at":"2026-12-15T14:10:00.104408+00:00"},
				"seven_day":{"utilization":5.0,"resets_at":"2026-12-18T21:00:00Z"},
				"seven_day_opus":null
			}`,
			want: []QuotaWindow{
				{Label: "5-hour limit", UsedPercent: 36.5, RemainingPercent: 63.5, ResetsAt: reset5h},
				{Label: "Weekly limit", UsedPercent: 5, RemainingPercent: 95, ResetsAt: resetWeek},
			},
		},
		{
			name: "model weekly windows",
			raw: `{
				"seven_day_opus":{"utilization":2},
				"seven_day_sonnet":{"utilization":11.5}
			}`,
			want: []QuotaWindow{
				{Label: "Opus weekly limit", UsedPercent: 2, RemainingPercent: 98},
				{Label: "Sonnet weekly limit", UsedPercent: 11.5, RemainingPercent: 88.5},
			},
		},
		{
			name: "full and past resets limited",
			raw: `{
				"five_hour":{"utilization":100,"resets_at":"2026-12-15T11:00:00Z"},
				"seven_day":{"utilization":120,"locked_reason":"weekly cap"}
			}`,
			want: []QuotaWindow{
				{Label: "5-hour limit", UsedPercent: 100, RemainingPercent: 0, Limited: true},
				{Label: "Weekly limit", UsedPercent: 100, RemainingPercent: 0, Limited: true},
			},
		},
		{
			name: "limits array fallback",
			raw: `{
				"five_hour":null,
				"seven_day":null,
				"limits":[
					{"kind":"session","percent":37,"percent_precise":36.5,"resets_at":"2026-12-15T14:10:00Z"},
					{"kind":"weekly_all","percent":5,"resets_at":"2026-12-18T21:00:00Z"},
					{"kind":"other","percent":99}
				]
			}`,
			want: []QuotaWindow{
				{Label: "5-hour limit", UsedPercent: 36.5, RemainingPercent: 63.5, ResetsAt: time.Date(2026, 12, 15, 14, 10, 0, 0, time.UTC).UnixMilli()},
				{Label: "Weekly limit", UsedPercent: 5, RemainingPercent: 95, ResetsAt: resetWeek},
			},
		},
		{
			name:    "no windows",
			raw:     `{"five_hour":null,"seven_day":null}`,
			wantErr: true,
		},
		{
			name:    "missing values",
			raw:     `{"five_hour":{}}`,
			wantErr: true,
		},
		{
			name:    "malformed",
			raw:     `{`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseClaudeUsage([]byte(tt.raw), now)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseClaudeUsage = %+v, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseClaudeUsage: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("windows = %+v, want %+v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("windows[%d] = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestClaudeQuotaProbeUsesOAuthUsage(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	type captured struct {
		method, path, auth, beta, version, accept string
	}
	got := make(chan captured, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- captured{
			method:  r.Method,
			path:    r.URL.RequestURI(),
			auth:    r.Header.Get("Authorization"),
			beta:    r.Header.Get("anthropic-beta"),
			version: r.Header.Get("anthropic-version"),
			accept:  r.Header.Get("Accept"),
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"five_hour":{"utilization":37.0,"utilization_precise":36.5,"resets_at":"2026-12-15T14:10:00Z"},
			"seven_day":{"utilization":5.0,"resets_at":"2026-12-18T21:00:00Z"}
		}`))
	}))
	defer srv.Close()

	probe := newClaudeQuotaProbe(claudeQuotaConfig{
		Endpoint:   srv.URL + "/api/oauth/usage?skip_spend=1",
		HTTPClient: srv.Client(),
		LoadCredentials: func(context.Context) (*claudeOAuthCredentials, error) {
			return &claudeOAuthCredentials{
				AccessToken:      "secret-test-token",
				SubscriptionType: "pro",
				RateLimitTier:    "default_claude_ai",
			}, nil
		},
		Now: func() time.Time { return now },
	})

	info, err := probe(context.Background())
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if info == nil {
		t.Fatal("probe returned nil")
	}
	req := <-got
	if req.method != http.MethodGet {
		t.Errorf("method = %q, want GET", req.method)
	}
	if req.path != "/api/oauth/usage?skip_spend=1" {
		t.Errorf("request URI = %q", req.path)
	}
	if req.auth != "Bearer secret-test-token" {
		t.Errorf("authorization header = %q", req.auth)
	}
	if req.beta != "oauth-2025-04-20" || req.version != "2023-06-01" || req.accept != "application/json" {
		t.Errorf("headers beta/version/accept = %q/%q/%q", req.beta, req.version, req.accept)
	}
	if info.Provider != "claude" || info.Plan != "Claude Pro" || info.Source != "live" || info.UsageURL != claudeUsageURL {
		t.Errorf("info = %+v", info)
	}
	if info.FetchedAt != now.UnixMilli() || len(info.Windows) != 2 {
		t.Fatalf("info windows/fetchedAt = %+v / %d", info.Windows, info.FetchedAt)
	}
	if w := info.Windows[0]; w.Label != "5-hour limit" || w.UsedPercent != 36.5 || w.RemainingPercent != 63.5 ||
		w.ResetsAt != time.Date(2026, 12, 15, 14, 10, 0, 0, time.UTC).UnixMilli() {
		t.Errorf("windows[0] = %+v", w)
	}
	raw, _ := json.Marshal(info)
	if strings.Contains(string(raw), "secret-test-token") {
		t.Fatal("quota snapshot leaked the access token")
	}
}

func TestClaudeQuotaProbeDegradesGracefully(t *testing.T) {
	creds := &claudeOAuthCredentials{AccessToken: "tok", SubscriptionType: "pro"}
	tests := []struct {
		name    string
		creds   *claudeOAuthCredentials
		credErr error
		status  int
		body    string
		wantNil bool
	}{
		{"credentials error", nil, errors.New("signed out"), 200, `{}`, true},
		{"no credentials", nil, nil, 200, `{}`, true},
		{"empty token", &claudeOAuthCredentials{}, nil, 200, `{}`, true},
		{"unauthorized", creds, nil, http.StatusUnauthorized, `{"error":"invalid_token"}`, true},
		{"upstream failure", creds, nil, http.StatusBadGateway, `bad gateway`, true},
		{"malformed body", creds, nil, http.StatusOK, `not-json`, true},
		{"no windows", creds, nil, http.StatusOK, `{"five_hour":null,"seven_day":null}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			probe := newClaudeQuotaProbe(claudeQuotaConfig{
				Endpoint:   srv.URL,
				HTTPClient: srv.Client(),
				LoadCredentials: func(context.Context) (*claudeOAuthCredentials, error) {
					return tt.creds, tt.credErr
				},
				Now: func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) },
			})
			info, err := probe(context.Background())
			if err != nil {
				t.Fatalf("probe error = %v, want graceful nil", err)
			}
			if tt.wantNil && info != nil {
				t.Fatalf("probe = %+v, want nil", info)
			}
			noCreds := tt.creds == nil || strings.TrimSpace(tt.creds.AccessToken) == ""
			if noCreds && calls.Load() != 0 {
				t.Errorf("server calls = %d, want 0 without credentials", calls.Load())
			}
			if !noCreds && calls.Load() != 1 {
				t.Errorf("server calls = %d, want 1", calls.Load())
			}
		})
	}
}

type failingRoundTripper struct{}

func (failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline")
}

func TestClaudeQuotaProbeOfflineReturnsNil(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	probe := newClaudeQuotaProbe(claudeQuotaConfig{
		Endpoint:   "https://api.anthropic.invalid/api/oauth/usage?skip_spend=1",
		HTTPClient: &http.Client{Transport: failingRoundTripper{}},
		LoadCredentials: func(context.Context) (*claudeOAuthCredentials, error) {
			return &claudeOAuthCredentials{AccessToken: "tok", SubscriptionType: "pro"}, nil
		},
		Now: func() time.Time { return now },
	})
	info, err := probe(context.Background())
	if err != nil || info != nil {
		t.Fatalf("offline probe = %+v, %v; want nil, nil", info, err)
	}
}

func TestClaudeQuotaProbeHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	probe := newClaudeQuotaProbe(claudeQuotaConfig{
		LoadCredentials: func(context.Context) (*claudeOAuthCredentials, error) {
			t.Fatal("credentials loaded after cancellation")
			return nil, nil
		},
	})
	info, err := probe(ctx)
	if !errors.Is(err, context.Canceled) || info != nil {
		t.Fatalf("probe = %+v, %v; want context.Canceled", info, err)
	}
}

func TestACPQuotaProbeReturnsPlanAndWindows(t *testing.T) {
	calls := 0
	prov := NewACP(ACPConfig{
		Name: "claude",
		QuotaProbe: func(context.Context) (*QuotaInfo, error) {
			calls++
			return &QuotaInfo{
				Provider:  "claude",
				Plan:      "Claude Pro",
				Source:    "live",
				UsageURL:  "https://claude.ai/settings/usage",
				Windows:   []QuotaWindow{{Label: "5-hour limit", UsedPercent: 18.9, RemainingPercent: 81.1}},
				Budgets:   nil,
				FetchedAt: 1234,
			}, nil
		},
	})
	defer prov.Close()

	quota, err := prov.Quota(context.Background())
	if err != nil || quota == nil {
		t.Fatalf("Quota = %+v, %v", quota, err)
	}
	if quota.Provider != "claude" || quota.Plan != "Claude Pro" || quota.Source != "live" ||
		quota.UsageURL != "https://claude.ai/settings/usage" || quota.FetchedAt != 1234 {
		t.Errorf("quota = %+v", quota)
	}
	if len(quota.Windows) != 1 || quota.Windows[0].Label != "5-hour limit" {
		t.Errorf("windows = %+v", quota.Windows)
	}
	if tier := prov.Tier(); tier == nil || tier.Name != "Claude Pro" {
		t.Errorf("Tier = %+v, want probe plan", tier)
	}
	// A second poll inside the TTL must reuse the cached probe.
	if _, err := prov.Quota(context.Background()); err != nil {
		t.Fatalf("second Quota: %v", err)
	}
	if calls != 1 {
		t.Errorf("QuotaProbe calls = %d, want 1", calls)
	}
}

func TestACPQuotaProbeTierOnly(t *testing.T) {
	prov := NewACP(ACPConfig{
		Name: "claude",
		QuotaProbe: func(context.Context) (*QuotaInfo, error) {
			return &QuotaInfo{Plan: "Claude Max", Source: "tier", UsageURL: "https://claude.ai/settings/usage"}, nil
		},
	})
	defer prov.Close()
	quota, err := prov.Quota(context.Background())
	if err != nil || quota == nil {
		t.Fatalf("Quota = %+v, %v", quota, err)
	}
	if quota.Plan != "Claude Max" || quota.Source != "tier" || len(quota.Windows) != 0 ||
		quota.UsageURL != "https://claude.ai/settings/usage" {
		t.Fatalf("quota = %+v", quota)
	}
}

func TestACPQuotaProbeFailureIsNegativeCached(t *testing.T) {
	calls := 0
	prov := NewACP(ACPConfig{
		Name: "claude",
		QuotaProbe: func(context.Context) (*QuotaInfo, error) {
			calls++
			return nil, errors.New("offline")
		},
	})
	defer prov.Close()
	for i := 0; i < 2; i++ {
		quota, err := prov.Quota(context.Background())
		if err != nil || quota != nil {
			t.Fatalf("Quota #%d = %+v, %v; want nil, nil", i, quota, err)
		}
	}
	if calls != 1 {
		t.Errorf("QuotaProbe calls = %d, want 1 (failures cached)", calls)
	}
}

func TestACPQuotaProbeTakesPrecedenceOverUsageProbe(t *testing.T) {
	usageCalls := 0
	quotaCalls := 0
	prov := NewACP(ACPConfig{
		Name: "claude",
		UsageProbe: func(context.Context) ([]QuotaWindow, error) {
			usageCalls++
			return []QuotaWindow{{Label: "usage"}}, nil
		},
		QuotaProbe: func(context.Context) (*QuotaInfo, error) {
			quotaCalls++
			return &QuotaInfo{Plan: "Claude Pro", Windows: []QuotaWindow{{Label: "probe"}}}, nil
		},
	})
	defer prov.Close()
	quota, err := prov.Quota(context.Background())
	if err != nil || quota == nil || len(quota.Windows) != 1 || quota.Windows[0].Label != "probe" {
		t.Fatalf("Quota = %+v, %v", quota, err)
	}
	if quotaCalls != 1 || usageCalls != 0 {
		t.Errorf("quota/usage calls = %d/%d, want 1/0", quotaCalls, usageCalls)
	}
}

func TestACPQuotaFreshWireWindowsSkipProbe(t *testing.T) {
	probeCalls := 0
	prov := NewACP(ACPConfig{
		Name: "claude",
		QuotaProbe: func(context.Context) (*QuotaInfo, error) {
			probeCalls++
			return &QuotaInfo{Plan: "Claude Pro", Windows: []QuotaWindow{{Label: "probe"}}}, nil
		},
	})
	defer prov.Close()

	raw := json.RawMessage(`{
		"pools":[{
			"state":"available",
			"meters":[{"label":"5-hour limit","usedPercent":42,"resetsAt":"2026-12-15T14:10:00Z","status":"ok"}]
		}]
	}`)
	prov.handleQuotaStatus(raw)

	quota, err := prov.Quota(context.Background())
	if err != nil || quota == nil {
		t.Fatalf("Quota = %+v, %v", quota, err)
	}
	if len(quota.Windows) != 1 || quota.Windows[0].Label != "5-hour limit" || quota.Windows[0].UsedPercent != 42 {
		t.Fatalf("windows = %+v, want fresh wire windows", quota.Windows)
	}
	if probeCalls != 0 {
		t.Errorf("QuotaProbe calls = %d, want 0 for fresh wire windows", probeCalls)
	}
}

func TestACPQuotaStaleWireWindowsRefreshFromProbe(t *testing.T) {
	probeCalls := 0
	prov := NewACP(ACPConfig{
		Name: "claude",
		QuotaProbe: func(context.Context) (*QuotaInfo, error) {
			probeCalls++
			info := &QuotaInfo{
				Plan:   "Claude Pro",
				Source: "live",
				Windows: []QuotaWindow{
					{Label: "5-hour limit", UsedPercent: 7, RemainingPercent: 93},
				},
				FetchedAt: 9999,
			}
			return info, nil
		},
	})
	defer prov.Close()

	prov.mu.Lock()
	prov.quotaWindows = []QuotaWindow{{Label: "5-hour limit", UsedPercent: 88, RemainingPercent: 12}}
	prov.quotaWindowsAt = time.Now().Add(-acpUsageCacheTTL - time.Second)
	prov.mu.Unlock()

	quota, err := prov.Quota(context.Background())
	if err != nil || quota == nil {
		t.Fatalf("Quota = %+v, %v", quota, err)
	}
	if probeCalls != 1 {
		t.Errorf("QuotaProbe calls = %d, want 1", probeCalls)
	}
	if len(quota.Windows) != 1 || quota.Windows[0].UsedPercent != 7 {
		t.Fatalf("windows = %+v, want fresh live windows", quota.Windows)
	}
	if quota.FetchedAt != 9999 {
		t.Errorf("FetchedAt = %d, want 9999", quota.FetchedAt)
	}
}

func TestACPQuotaStaleWireWindowsFallbackWhenProbeEmpty(t *testing.T) {
	probeCalls := 0
	prov := NewACP(ACPConfig{
		Name: "claude",
		QuotaProbe: func(context.Context) (*QuotaInfo, error) {
			probeCalls++
			return nil, nil
		},
	})
	defer prov.Close()

	prov.mu.Lock()
	prov.quotaWindows = []QuotaWindow{{Label: "5-hour limit", UsedPercent: 55, RemainingPercent: 45}}
	prov.quotaWindowsAt = time.Now().Add(-acpUsageCacheTTL - time.Second)
	prov.mu.Unlock()

	quota, err := prov.Quota(context.Background())
	if err != nil || quota == nil {
		t.Fatalf("Quota = %+v, %v", quota, err)
	}
	if probeCalls != 1 {
		t.Errorf("QuotaProbe calls = %d, want 1", probeCalls)
	}
	if len(quota.Windows) != 1 || quota.Windows[0].UsedPercent != 55 {
		t.Fatalf("windows = %+v, want previous wire windows as fallback", quota.Windows)
	}
}
