package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestACPQuotaDetachedProbeWarmsStaleFallback(t *testing.T) {
	var calls atomic.Int32
	var startedOnce sync.Once
	var releaseOnce sync.Once
	started := make(chan struct{})
	release := make(chan struct{})
	probeCtxErr := make(chan error, 1)
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	prov := NewACP(ACPConfig{
		Name: "claude",
		QuotaProbe: func(ctx context.Context) (*QuotaInfo, error) {
			n := calls.Add(1)
			if n == 1 {
				return &QuotaInfo{
					Provider: "claude", Plan: "Claude Pro", Source: "live", FetchedAt: 1,
					Windows: []QuotaWindow{{Label: "5-hour limit", UsedPercent: 10, RemainingPercent: 90}},
				}, nil
			}
			if n == 2 {
				startedOnce.Do(func() { close(started) })
				select {
				case <-release:
					probeCtxErr <- ctx.Err()
				case <-ctx.Done():
					probeCtxErr <- ctx.Err()
				}
			}
			return &QuotaInfo{
				Provider: "claude", Plan: "Claude Pro", Source: "live", FetchedAt: 2,
				Windows: []QuotaWindow{{Label: "5-hour limit", UsedPercent: 55, RemainingPercent: 45}},
			}, nil
		},
	})
	defer prov.Close()

	first, err := prov.Quota(context.Background())
	if err != nil || first == nil || len(first.Windows) != 1 || first.Windows[0].UsedPercent != 10 {
		t.Fatalf("initial Quota = %+v, %v; want 10%% window", first, err)
	}

	prov.usageMu.Lock()
	prov.usageCheckedAt = time.Now().Add(-acpUsageCacheTTL - time.Second)
	prov.usageMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	type quotaResult struct {
		quota *QuotaInfo
		err   error
	}
	res := make(chan quotaResult, 1)
	go func() {
		quota, err := prov.Quota(ctx)
		res <- quotaResult{quota: quota, err: err}
	}()
	<-started
	cancel()

	select {
	case r := <-res:
		if r.err != nil || r.quota == nil || len(r.quota.Windows) != 1 || r.quota.Windows[0].UsedPercent != 10 {
			t.Fatalf("Quota after caller timeout = %+v, %v; want stale 10%% window", r.quota, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Quota did not fall back to stale cache after caller timeout")
	}

	unblock()
	fresh, err := prov.Quota(context.Background())
	if err != nil || fresh == nil || len(fresh.Windows) != 1 || fresh.Windows[0].UsedPercent != 55 {
		t.Fatalf("Quota after detached probe = %+v, %v; want fresh 55%% window", fresh, err)
	}
	if err := <-probeCtxErr; err != nil {
		t.Fatalf("detached probe context error = %v, want nil", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("QuotaProbe calls = %d, want 2", got)
	}
}

func TestCodexQuotaFallsBackToStaleSnapshotOnFailedRefresh(t *testing.T) {
	c := &Codex{}
	t.Cleanup(func() { _ = c.Close() })

	c.cacheQuota(&QuotaInfo{
		Provider: "codex", Plan: "plus", Source: "live", FetchedAt: 1,
		Windows: []QuotaWindow{{Label: "5h", UsedPercent: 42, RemainingPercent: 58}},
	})
	c.mu.Lock()
	c.quotaAt = time.Now().Add(-codexQuotaTTL - time.Second)
	c.mu.Unlock()

	quota, err := c.Quota(context.Background())
	if err != nil || quota == nil || quota.Plan != "plus" || len(quota.Windows) != 1 || quota.Windows[0].UsedPercent != 42 {
		t.Fatalf("Quota after failed refresh = %+v, %v; want stale 42%% snapshot", quota, err)
	}
}

func TestCodexQuotaDetachedProbeSurvivesCallerTimeout(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	startedMarker := filepath.Join(dir, "started")
	t.Setenv("STARTED", startedMarker)
	script := `#!/bin/sh
read_request() { IFS= read -r request || exit 0; }
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
printf 'started\n' > "$STARTED"
while read_request; do :; done
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	c := &Codex{binary: binary, TurnIdleTimeout: defaultTurnIdleTimeout, IdleTimeout: time.Hour}
	c.cacheQuota(&QuotaInfo{
		Provider: "codex", Plan: "plus", Source: "live", FetchedAt: 1,
		Windows: []QuotaWindow{{Label: "5h", UsedPercent: 33, RemainingPercent: 67}},
	})
	c.mu.Lock()
	c.quotaAt = time.Now().Add(-codexQuotaTTL - time.Second)
	c.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	type quotaResult struct {
		quota *QuotaInfo
		err   error
	}
	res := make(chan quotaResult, 1)
	go func() {
		quota, err := c.Quota(ctx)
		res <- quotaResult{quota: quota, err: err}
	}()

	waitCodexMarker(t, startedMarker)
	c.quotaFlight.mu.Lock()
	flightDone := c.quotaFlight.done
	c.quotaFlight.mu.Unlock()
	cancel()

	select {
	case r := <-res:
		if r.err != nil || r.quota == nil || len(r.quota.Windows) != 1 || r.quota.Windows[0].UsedPercent != 33 {
			t.Fatalf("Quota after caller timeout = %+v, %v; want stale 33%% snapshot", r.quota, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Quota did not fall back to stale cache after caller timeout")
	}

	if flightDone == nil {
		t.Fatal("detached Codex quota flight vanished before shutdown")
	}
	select {
	case <-flightDone:
		t.Fatal("detached Codex quota probe ended with the caller context")
	default:
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-flightDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not cancel the detached Codex quota probe")
	}
}

func TestOpenCodeQuotaDetachedProbeWarmsStaleFallback(t *testing.T) {
	var calls atomic.Int32
	var startedOnce sync.Once
	var releaseOnce sync.Once
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			ocWriteJSON(w, map[string]any{
				"data": map[string]any{
					"workspace": map[string]any{"name": "OpenCode Go", "usageURL": "https://console.test/usage"},
					"go":        map[string]any{"rolling": map[string]any{"percent": 10}},
				},
			})
			return
		}
		startedOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		ocWriteJSON(w, map[string]any{
			"data": map[string]any{
				"workspace": map[string]any{"name": "OpenCode Go", "usageURL": "https://console.test/usage"},
				"go":        map[string]any{"rolling": map[string]any{"percent": 60}},
			},
		})
	}))
	defer srv.Close()

	fixed := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	now := fixed
	prov := NewOpenCode(OpenCodeConfig{
		BaseURL: srv.URL,
		Now:     func() time.Time { return now },
	})
	defer prov.Close()

	first, err := prov.Quota(context.Background())
	if err != nil || first == nil || len(first.Windows) != 1 || first.Windows[0].UsedPercent != 10 {
		t.Fatalf("initial Quota = %+v, %v; want 10%% window", first, err)
	}

	now = fixed.Add(2 * time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	type quotaResult struct {
		quota *QuotaInfo
		err   error
	}
	res := make(chan quotaResult, 1)
	go func() {
		quota, err := prov.Quota(ctx)
		res <- quotaResult{quota: quota, err: err}
	}()
	<-started
	cancel()

	select {
	case r := <-res:
		if r.err != nil || r.quota == nil || len(r.quota.Windows) != 1 || r.quota.Windows[0].UsedPercent != 10 {
			t.Fatalf("Quota after caller timeout = %+v, %v; want stale 10%% window", r.quota, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Quota did not fall back to stale cache after caller timeout")
	}

	unblock()
	fresh, err := prov.Quota(context.Background())
	if err != nil || fresh == nil || len(fresh.Windows) != 1 || fresh.Windows[0].UsedPercent != 60 {
		t.Fatalf("Quota after detached probe = %+v, %v; want fresh 60%% window", fresh, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("quota requests = %d, want 2", got)
	}
	if passive := prov.PassiveQuota(); passive == nil || len(passive.Windows) != 1 || passive.Windows[0].UsedPercent != 60 {
		t.Fatalf("PassiveQuota = %+v, want 60%% window without HTTP request", passive)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("PassiveQuota triggered HTTP request: calls = %d, want 2", got)
	}
}

func TestCodexColdQuotaProbeDiscardsProcess(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	script := `#!/bin/sh
read_request() { IFS= read -r request || exit 0; }
read_request
echo '{"id":1,"result":{}}'
read_request
read_request
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_request
echo '{"id":3,"result":{"rateLimits":{"planType":"pro","primary":{"usedPercent":15,"windowDurationMins":300,"resetsAt":1800000000}}}}'
while read_request; do :; done
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	c := &Codex{binary: binary, TurnIdleTimeout: defaultTurnIdleTimeout, IdleTimeout: time.Hour}
	defer c.Close()

	// No warm process exists before the probe.
	q, err := c.Quota(context.Background())
	if err != nil || q == nil || len(q.Windows) != 1 || q.Windows[0].UsedPercent != 15 {
		t.Fatalf("cold Codex.Quota = %+v, %v; want 15%% quota", q, err)
	}
	c.mu.Lock()
	warm := c.warm
	c.mu.Unlock()
	if warm != nil {
		t.Fatal("cold Codex.Quota left a warm app-server resident in RAM; want discarded")
	}
	if passive := c.PassiveQuota(); passive == nil || len(passive.Windows) != 1 || passive.Windows[0].UsedPercent != 15 {
		t.Fatalf("Codex.PassiveQuota = %+v, want cached 15%% snapshot", passive)
	}
}
