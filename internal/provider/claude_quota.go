package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// claudeUsageEndpoint is Anthropic's OAuth usage endpoint (docs/PROTOCOL.md
	// §4.6). skip_spend keeps the answer to plan windows and avoids the extra
	// usage/spend dashboard payloads.
	claudeUsageEndpoint = "https://api.anthropic.com/api/oauth/usage?skip_spend=1"
	// claudeUsageURL is Claude's own usage settings page, linked from the
	// drawer when live windows are shown.
	claudeUsageURL = "https://claude.ai/settings/usage"
	// claudeUsageProbeTimeout bounds credential lookup plus the HTTP request.
	claudeUsageProbeTimeout = 5 * time.Second
	claudeKeychainTimeout   = 2 * time.Second
	claudeUsageMaxBody      = 1 << 20
	claudeKeychainService   = "Claude Code-credentials"
)

// claudeOAuthCredentials is the tiny subset of Claude Code's stored login the
// usage probe needs. Tokens are never logged or returned in errors.
type claudeOAuthCredentials struct {
	AccessToken      string
	SubscriptionType string
	RateLimitTier    string
}

type claudeCredentialPayload struct {
	ClaudeAiOauth struct {
		AccessToken      string `json:"accessToken"`
		SubscriptionType string `json:"subscriptionType"`
		RateLimitTier    string `json:"rateLimitTier"`
	} `json:"claudeAiOauth"`
}

func decodeClaudeCredentials(raw []byte) (*claudeOAuthCredentials, error) {
	var payload claudeCredentialPayload
	if err := json.Unmarshal(bytes.TrimSpace(raw), &payload); err != nil {
		return nil, errors.New("claude: decode credentials")
	}
	token := strings.TrimSpace(payload.ClaudeAiOauth.AccessToken)
	if token == "" {
		return nil, errors.New("claude: credentials have no OAuth access token")
	}
	return &claudeOAuthCredentials{
		AccessToken:      token,
		SubscriptionType: strings.TrimSpace(payload.ClaudeAiOauth.SubscriptionType),
		RateLimitTier:    strings.TrimSpace(payload.ClaudeAiOauth.RateLimitTier),
	}, nil
}

func claudeCredentialsFilePath() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, ".credentials.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("claude: cannot resolve home directory for credentials")
	}
	return filepath.Join(home, ".claude", ".credentials.json"), nil
}

func loadClaudeCredentialsFile(path string) (*claudeOAuthCredentials, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("claude: read credentials: %w", err)
	}
	return decodeClaudeCredentials(raw)
}

// loadClaudeKeychainCredentials reads Claude Code's generic-password item on
// macOS. `security` is the only no-CGO way to reach the login keychain.
func loadClaudeKeychainCredentials(ctx context.Context) (*claudeOAuthCredentials, error) {
	probeCtx, cancel := context.WithTimeout(ctx, claudeKeychainTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, "security", "find-generic-password", "-s", claudeKeychainService, "-w")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("claude: keychain: %w", err)
	}
	return decodeClaudeCredentials(out)
}

// loadClaudeCredentials reads the stored claude.ai login used by Claude Code.
// On macOS the keychain item is authoritative; other installs (or a missing
// keychain item) use ~/.claude/.credentials.json.
func loadClaudeCredentials(ctx context.Context) (*claudeOAuthCredentials, error) {
	if runtime.GOOS == "darwin" {
		if creds, err := loadClaudeKeychainCredentials(ctx); err == nil && creds != nil {
			return creds, nil
		}
	}
	path, err := claudeCredentialsFilePath()
	if err != nil {
		return nil, err
	}
	return loadClaudeCredentialsFile(path)
}

// ClaudeQuotaProbe returns an out-of-band subscription quota probe for Claude
// Code. It reads the same local OAuth sign-in the adapter uses and queries
// Anthropic's OAuth usage endpoint, so usage limits appear before the first
// Claude turn and after a daemon restart without spawning a Claude process.
// Signed out, offline, or missing credentials yield nil, nil.
func ClaudeQuotaProbe() func(context.Context) (*QuotaInfo, error) {
	return newClaudeQuotaProbe(claudeQuotaConfig{})
}

type claudeQuotaConfig struct {
	Endpoint        string
	HTTPClient      *http.Client
	LoadCredentials func(context.Context) (*claudeOAuthCredentials, error)
	Now             func() time.Time
}

func newClaudeQuotaProbe(cfg claudeQuotaConfig) func(context.Context) (*QuotaInfo, error) {
	if cfg.Endpoint == "" {
		cfg.Endpoint = claudeUsageEndpoint
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: claudeUsageProbeTimeout}
	}
	if cfg.LoadCredentials == nil {
		cfg.LoadCredentials = loadClaudeCredentials
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return func(ctx context.Context) (*QuotaInfo, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		creds, err := cfg.LoadCredentials(ctx)
		if err != nil || creds == nil || strings.TrimSpace(creds.AccessToken) == "" {
			return nil, nil
		}

		reqCtx, cancel := context.WithTimeout(ctx, claudeUsageProbeTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cfg.Endpoint, nil)
		if err != nil {
			return nil, nil
		}
		req.Header.Set("Authorization", "Bearer "+creds.AccessToken)
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("Accept", "application/json")

		resp, err := cfg.HTTPClient.Do(req)
		if err != nil {
			return nil, nil
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			return nil, nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, claudeUsageMaxBody+1))
		if err != nil || len(body) > claudeUsageMaxBody {
			return nil, nil
		}
		now := cfg.Now()
		windows, err := parseClaudeUsage(body, now)
		if err != nil || len(windows) == 0 {
			return nil, nil
		}
		return &QuotaInfo{
			Provider:  "claude",
			Plan:      claudePlanLabel(creds.SubscriptionType, creds.RateLimitTier),
			Source:    "live",
			UsageURL:  claudeUsageURL,
			Windows:   windows,
			FetchedAt: now.UnixMilli(),
		}, nil
	}
}

type claudeUsageWindow struct {
	Utilization        *float64 `json:"utilization"`
	UtilizationPrecise *float64 `json:"utilization_precise"`
	ResetsAt           string   `json:"resets_at"`
	LockedReason       *string  `json:"locked_reason"`
}

type claudeUsagePayload struct {
	FiveHour       *claudeUsageWindow `json:"five_hour"`
	SevenDay       *claudeUsageWindow `json:"seven_day"`
	SevenDayOpus   *claudeUsageWindow `json:"seven_day_opus"`
	SevenDaySonnet *claudeUsageWindow `json:"seven_day_sonnet"`
	Limits         []struct {
		Kind           string   `json:"kind"`
		Percent        *float64 `json:"percent"`
		PercentPrecise *float64 `json:"percent_precise"`
		ResetsAt       string   `json:"resets_at"`
	} `json:"limits"`
}

func claudeWindowPercent(window *claudeUsageWindow) (float64, bool) {
	if window == nil {
		return 0, false
	}
	value := window.Utilization
	if window.UtilizationPrecise != nil {
		value = window.UtilizationPrecise
	}
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return 0, false
	}
	return *value, true
}

func claudeResetMillis(value string, now time.Time) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	reset, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || !reset.After(now) {
		return 0
	}
	return reset.UnixMilli()
}

// parseClaudeUsage converts Anthropic's OAuth usage payload into UI meters.
// The top-level five_hour/seven_day windows are preferred; the `limits` array
// is a fallback for responses that omit them.
func parseClaudeUsage(raw []byte, now time.Time) ([]QuotaWindow, error) {
	var payload claudeUsagePayload
	if err := json.Unmarshal(bytes.TrimSpace(raw), &payload); err != nil {
		return nil, fmt.Errorf("claude: decode usage response: %w", err)
	}

	var windows []QuotaWindow
	for _, item := range []struct {
		label  string
		window *claudeUsageWindow
	}{
		{"5-hour limit", payload.FiveHour},
		{"Weekly limit", payload.SevenDay},
		{"Opus weekly limit", payload.SevenDayOpus},
		{"Sonnet weekly limit", payload.SevenDaySonnet},
	} {
		percent, ok := claudeWindowPercent(item.window)
		if !ok {
			continue
		}
		limited := percent >= 100 ||
			(item.window.LockedReason != nil && strings.TrimSpace(*item.window.LockedReason) != "")
		windows = append(windows, quotaWindowFromPercent(
			item.label, percent, limited, claudeResetMillis(item.window.ResetsAt, now)))
	}

	if len(windows) == 0 {
		for _, limit := range payload.Limits {
			label := ""
			switch limit.Kind {
			case "session":
				label = "5-hour limit"
			case "weekly_all":
				label = "Weekly limit"
			default:
				continue
			}
			value := limit.Percent
			if limit.PercentPrecise != nil {
				value = limit.PercentPrecise
			}
			if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
				continue
			}
			windows = append(windows, quotaWindowFromPercent(
				label, *value, *value >= 100, claudeResetMillis(limit.ResetsAt, now)))
		}
	}

	if len(windows) == 0 {
		return nil, errors.New("claude: usage response has no usable windows")
	}
	return windows, nil
}

// claudePlanLabel mirrors claude-agent-acp's account plan label: title-case
// each word, prefix "Claude" once, and name a Max account on the 20x tier Ultra.
func claudePlanLabel(plan, tier string) string {
	plan = strings.TrimSpace(plan)
	tier = strings.TrimSpace(tier)
	if plan == "" {
		return ""
	}
	words := strings.Fields(plan)
	for i, word := range words {
		r, size := utf8.DecodeRuneInString(word)
		if r == utf8.RuneError && size == 1 {
			continue
		}
		words[i] = string(unicode.ToUpper(r)) + word[size:]
	}
	titled := strings.Join(words, " ")
	label := titled
	lower := strings.ToLower(plan)
	if lower != "claude" && !strings.HasPrefix(lower, "claude ") {
		label = "Claude " + titled
	}
	if strings.ToLower(label) == "claude max" && tier == "max_20x" {
		return "Claude Ultra"
	}
	return label
}
