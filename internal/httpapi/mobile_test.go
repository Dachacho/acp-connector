package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/mobile"
	"github.com/Dachacho/acp-connector/internal/store"
)

func mobileTestManager(configure func(*mobile.Config)) *mobile.Manager {
	cfg := mobile.Config{
		ListenAddr: "0.0.0.0:7337",
		Handler:    http.NotFoundHandler(),
		DetectLANIP: func() string {
			return "192.168.1.20"
		},
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
		Stat:     func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
	}
	if configure != nil {
		configure(&cfg)
	}
	return mobile.NewManager(cfg)
}

func configureFakeTailscale(cfg *mobile.Config) {
	cfg.LookPath = func(string) (string, error) { return "/fake/tailscale", nil }
	cfg.CommandContext = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		if len(args) > 0 && args[0] == "status" {
			return exec.CommandContext(ctx, "/bin/sh", "-c",
				`printf '%s' '{"BackendState":"Running","Self":{"UserID":1,"DNSName":"box.tailnet.ts.net."},"User":{"1":{"LoginName":"user@example.com"}}}'`)
		}
		return exec.CommandContext(ctx, "/bin/sh", "-c",
			`printf 'Available within your tailnet:\n'; exec /bin/sleep 60`)
	}
}

func newMobileTestEnv(t *testing.T, token string, configure func(*mobile.Config)) *testEnv {
	t.Helper()
	return newTestEnvWith(t, token, func(cfg *Config) {
		cfg.ListenAddr = "127.0.0.1:7337"
		cfg.Mobile = mobileTestManager(configure)
	})
}

func mobileDirectRequest(s *Server, method, path, host, remote string, headers map[string]string, body string) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, "http://"+host+path, reader)
	req.RemoteAddr = remote
	req.Host = host
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func exchangeCode(t *testing.T, env *testEnv, code string) *http.Response {
	t.Helper()
	return env.do(t, http.MethodPost, "/api/mobile/pair/exchange", map[string]any{"code": code}, "")
}

func TestMobilePairingCodeLifecycle(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)
	if !enabled.Enabled || enabled.Mode != mobile.ModeLAN || enabled.URL == "" {
		t.Fatalf("unexpected enabled status: %+v", enabled)
	}
	if enabled.Pairing == nil {
		t.Fatal("enabled status missing pairing code")
	}
	pairing := enabled.Pairing
	if pairing.Code == "" || pairing.QRSVG == "" || pairing.ExpiresAt <= time.Now().UnixMilli() {
		t.Fatalf("invalid pairing response: %+v", pairing)
	}
	if !strings.Contains(pairing.QRSVG, "<svg") {
		t.Fatalf("qrSvg is not an SVG: %q", pairing.QRSVG)
	}
	wantPairURL := enabled.URL + "/#pair=" + pairing.Code
	if pairing.PairURL != wantPairURL {
		t.Fatalf("pairUrl = %q, want %q", pairing.PairURL, wantPairURL)
	}

	// First exchange succeeds and returns a 256-bit hex token persisted in prefs.
	resp = exchangeCode(t, env, pairing.Code)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exchange status = %d", resp.StatusCode)
	}
	exchanged := decodeResponse[struct {
		Token string `json:"token"`
	}](t, resp)
	if len(exchanged.Token) != 64 {
		t.Fatalf("token length = %d, want 64 hex chars", len(exchanged.Token))
	}
	saved, ok, err := env.store.GetPref(store.PrefMobileToken)
	if err != nil || !ok || saved != exchanged.Token {
		t.Fatalf("persisted token = %q ok=%v err=%v, want %q", saved, ok, err, exchanged.Token)
	}

	// The code is single-use.
	resp = exchangeCode(t, env, pairing.Code)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("second exchange status = %d, want 401", resp.StatusCode)
	}
	rejected := decodeResponse[struct {
		Error string `json:"error"`
	}](t, resp)
	if rejected.Error != "invalid or expired pairing code" {
		t.Fatalf("second exchange error = %q", rejected.Error)
	}

	// Rotate and expire a code: exchange must reject it.
	resp = env.do(t, http.MethodPost, "/api/mobile/pair", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pair status = %d", resp.StatusCode)
	}
	rotated := decodeResponse[pairingResponse](t, resp)
	if rotated.Code == "" || rotated.Code == pairing.Code {
		t.Fatalf("pair did not rotate code: old=%q new=%q", pairing.Code, rotated.Code)
	}
	env.server.pairingMu.Lock()
	for i := range env.server.pairingCodes {
		env.server.pairingCodes[i].expiresAt = time.Now().Add(-time.Second)
	}
	env.server.pairingMu.Unlock()
	resp = exchangeCode(t, env, rotated.Code)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired exchange status = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestMobileAuthEnforcement(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	// Direct loopback passes without a token once mobile is enabled.
	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)
	if enabled.Pairing == nil {
		t.Fatal("missing pairing code")
	}
	resp = env.do(t, http.MethodGet, "/api/health", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("direct loopback health = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// A request from a remote address must present the mobile token.
	rec := mobileDirectRequest(env.server, http.MethodGet, "/api/health", "192.168.1.20:7337", "100.64.0.10:41234", nil, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("remote health without token = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="acp-connector"` {
		t.Fatalf("WWW-Authenticate = %q", got)
	}

	// Pair exchange is exempt from bearer auth even from a remote address.
	exchangeBody, err := json.Marshal(map[string]string{"code": enabled.Pairing.Code})
	if err != nil {
		t.Fatal(err)
	}
	rec = mobileDirectRequest(env.server, http.MethodPost, "/api/mobile/pair/exchange",
		"192.168.1.20:7337", "100.64.0.10:41234",
		map[string]string{"Content-Type": "application/json"}, string(exchangeBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("remote exchange = %d: %s", rec.Code, rec.Body.String())
	}
	var exchanged struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exchanged); err != nil {
		t.Fatal(err)
	}
	if exchanged.Token == "" {
		t.Fatal("exchange returned empty token")
	}

	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health", "192.168.1.20:7337", "100.64.0.10:41234",
		map[string]string{"Authorization": "Bearer " + exchanged.Token}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("remote health with bearer token = %d, want 200", rec.Code)
	}
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health?token="+exchanged.Token,
		"192.168.1.20:7337", "100.64.0.10:41234", nil, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("remote health with query token = %d, want 401", rec.Code)
	}
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/threads/missing/attachments/a1?token="+exchanged.Token,
		"192.168.1.20:7337", "100.64.0.10:41234", nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("remote attachment with query token = %d, want 404 (auth accepted)", rec.Code)
	}

	// Loopback with forwarding headers is treated as proxied and requires a token.
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health", "127.0.0.1:7337", "127.0.0.1:5555",
		map[string]string{"X-Forwarded-For": "100.64.0.10"}, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("forwarded loopback health = %d, want 401", rec.Code)
	}
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health", "127.0.0.1:7337", "127.0.0.1:5555",
		map[string]string{"Tailscale-User-Login": "user@example.com"}, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tailscale-header loopback health = %d, want 401", rec.Code)
	}
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health", "evil.example", "127.0.0.1:5555", nil, "")
	if rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("rebound host health = %d, want 421", rec.Code)
	}
}

func TestMobileAuthWithExplicitToken(t *testing.T) {
	env := newMobileTestEnv(t, "fixed-token", nil)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "fixed-token")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)

	// Explicit --token keeps loopback non-exempt for normal API routes.
	resp = env.do(t, http.MethodGet, "/api/health", nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("loopback without explicit token = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	// Exchange is exempt and returns the explicit token.
	resp = exchangeCode(t, env, enabled.Pairing.Code)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exchange with explicit token = %d, want 200", resp.StatusCode)
	}
	exchanged := decodeResponse[struct {
		Token string `json:"token"`
	}](t, resp)
	if exchanged.Token != "fixed-token" {
		t.Fatalf("exchanged token = %q, want fixed-token", exchanged.Token)
	}
}

func TestMobileTailscaleSameSiteOrigin(t *testing.T) {
	env := newMobileTestEnv(t, "", configureFakeTailscale)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "tailscale"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable tailscale status = %d", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)
	if !enabled.Enabled || enabled.Mode != mobile.ModeTailscale || enabled.URL != "https://box.tailnet.ts.net" {
		t.Fatalf("unexpected tailscale status: %+v", enabled)
	}

	// tailscale serve rewrites Host to loopback; Origin carries the tailnet DNS name.
	rec := mobileDirectRequest(env.server, http.MethodPost, "/api/mobile/pair",
		"127.0.0.1:7337", "127.0.0.1:5555",
		map[string]string{"Origin": "https://box.tailnet.ts.net"}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("tailscale-origin POST = %d: %s", rec.Code, rec.Body.String())
	}
	rec = mobileDirectRequest(env.server, http.MethodPost, "/api/mobile/pair",
		"127.0.0.1:7337", "127.0.0.1:5555",
		map[string]string{"Origin": "https://BOX.Tailnet.TS.NET"}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("case-insensitive tailscale-origin POST = %d: %s", rec.Code, rec.Body.String())
	}

	// Arbitrary cross-site origins stay rejected.
	rec = mobileDirectRequest(env.server, http.MethodPost, "/api/mobile/pair",
		"127.0.0.1:7337", "127.0.0.1:5555",
		map[string]string{"Origin": "https://evil.example"}, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST = %d, want 403", rec.Code)
	}

	// The tailscale origin exception only applies to loopback remotes.
	rec = mobileDirectRequest(env.server, http.MethodPost, "/api/mobile/pair",
		"127.0.0.1:7337", "100.64.0.10:5555",
		map[string]string{"Origin": "https://box.tailnet.ts.net"}, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback tailscale-origin POST = %d, want 403", rec.Code)
	}

	// Authenticated Tailnet user headers injected by local `tailscale serve`
	// authorize API requests without a manual bearer token (e.g. iOS PWA).
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health",
		"127.0.0.1:7337", "127.0.0.1:5555",
		map[string]string{
			"X-Forwarded-For":      "100.64.0.10",
			"Tailscale-User-Login": "user@example.com",
		}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("tailscale-user loopback health = %d, want 200", rec.Code)
	}

	// Non-loopback requests cannot spoof Tailscale-User-Login.
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health",
		"127.0.0.1:7337", "100.64.0.10:5555",
		map[string]string{"Tailscale-User-Login": "user@example.com"}, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-loopback tailscale-user health = %d, want 401", rec.Code)
	}

	// Forwarded requests without Tailscale-User-Login still require a token.
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health",
		"127.0.0.1:7337", "127.0.0.1:5555",
		map[string]string{"X-Forwarded-For": "100.64.0.10"}, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("forwarded without tailscale-user health = %d, want 401", rec.Code)
	}
}

func TestMobileEnableDisableLifecycle(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	resp := env.do(t, http.MethodGet, "/api/mobile/status", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	disabled := decodeResponse[mobileStatusResponse](t, resp)
	if disabled.Enabled || disabled.Mode != mobile.ModeOff || disabled.Pairing != nil {
		t.Fatalf("unexpected initial status: %+v", disabled)
	}

	resp = env.do(t, http.MethodPost, "/api/mobile/pair", nil, "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("pair while disabled = %d, want 409", resp.StatusCode)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "bogus"}, "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid mode = %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable lan = %d, want 200", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)
	if !enabled.Enabled || enabled.Mode != mobile.ModeLAN || enabled.Pairing == nil {
		t.Fatalf("unexpected enabled status: %+v", enabled)
	}

	resp = env.do(t, http.MethodGet, "/api/mobile/status", nil, "")
	status := decodeResponse[mobileStatusResponse](t, resp)
	if !status.Enabled || status.Pairing == nil || status.Pairing.Code != enabled.Pairing.Code {
		t.Fatalf("status pairing = %+v, want existing %q", status.Pairing, enabled.Pairing.Code)
	}

	resp = env.do(t, http.MethodPost, "/api/mobile/pair", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pair while enabled = %d, want 200", resp.StatusCode)
	}
	rotated := decodeResponse[pairingResponse](t, resp)
	if rotated.Code == enabled.Pairing.Code {
		t.Fatalf("pair did not rotate code %q", rotated.Code)
	}
	resp = env.do(t, http.MethodGet, "/api/mobile/status", nil, "")
	status = decodeResponse[mobileStatusResponse](t, resp)
	if status.Pairing == nil || status.Pairing.Code != rotated.Code {
		t.Fatalf("status after rotation = %+v, want %q", status.Pairing, rotated.Code)
	}

	resp = env.do(t, http.MethodPost, "/api/mobile/disable", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable = %d, want 200", resp.StatusCode)
	}
	stopped := decodeResponse[mobileStatusResponse](t, resp)
	if stopped.Enabled || stopped.Mode != mobile.ModeOff || stopped.Pairing != nil {
		t.Fatalf("unexpected disabled status: %+v", stopped)
	}

	resp = env.do(t, http.MethodPost, "/api/mobile/pair", nil, "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("pair after disable = %d, want 409", resp.StatusCode)
	}
	resp.Body.Close()

	resp = exchangeCode(t, env, rotated.Code)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("exchange after disable = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestMobileEnableFailureStatus(t *testing.T) {
	env := newMobileTestEnv(t, "", func(cfg *mobile.Config) {
		cfg.DetectLANIP = func() string { return "" }
	})
	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("failed enable = %d, want 422", resp.StatusCode)
	}
	failed := decodeResponse[mobileStatusResponse](t, resp)
	if failed.Enabled || !strings.Contains(failed.Error, "no private LAN IP") {
		t.Fatalf("failed enable status = %+v", failed)
	}
}

func TestMobilePairingRotationInvalidatesOldCode(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)
	oldCode := enabled.Pairing.Code

	resp = env.do(t, http.MethodPost, "/api/mobile/pair", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pair status = %d", resp.StatusCode)
	}
	rotated := decodeResponse[pairingResponse](t, resp)
	if rotated.Code == "" || rotated.Code == oldCode {
		t.Fatalf("pair did not rotate code: old=%q new=%q", oldCode, rotated.Code)
	}

	// Old code is rejected immediately after rotation.
	resp = exchangeCode(t, env, oldCode)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old code exchange status = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	resp = exchangeCode(t, env, rotated.Code)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rotated code exchange status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// The new code is single-use.
	resp = exchangeCode(t, env, rotated.Code)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reused code exchange status = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestMobileDisableClearsPairingCodes(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)
	oldCode := enabled.Pairing.Code

	resp = env.do(t, http.MethodPost, "/api/mobile/disable", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	env.server.pairingMu.Lock()
	remaining := len(env.server.pairingCodes)
	env.server.pairingMu.Unlock()
	if remaining != 0 {
		t.Fatalf("pairing codes after disable = %d, want 0", remaining)
	}

	// Re-enabling must not revive the pre-disable code.
	resp = env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-enable status = %d", resp.StatusCode)
	}
	reenabled := decodeResponse[mobileStatusResponse](t, resp)
	if reenabled.Pairing == nil || reenabled.Pairing.Code == oldCode {
		t.Fatalf("re-enable pairing = %+v, want new code != %q", reenabled.Pairing, oldCode)
	}

	resp = exchangeCode(t, env, oldCode)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("pre-disable code exchange status = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestMobilePairExchangeRateLimit(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	now := time.Unix(1_700_000_000, 0)
	originalNow := mobileNow
	mobileNow = func() time.Time { return now }
	defer func() {
		mobileNow = originalNow
	}()

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)
	validCode := enabled.Pairing.Code

	for i := 0; i < mobileExchangeMaxFailures; i++ {
		resp = exchangeCode(t, env, "wrong-code")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("failed exchange %d status = %d, want 401", i+1, resp.StatusCode)
		}
		resp.Body.Close()
	}

	resp = exchangeCode(t, env, "wrong-code")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("exchange after limit status = %d, want 429", resp.StatusCode)
	}
	limited := decodeResponse[struct {
		Error string `json:"error"`
	}](t, resp)
	if limited.Error == "" {
		t.Fatal("rate-limited exchange returned empty error")
	}

	// Once the window passes, exchanges are allowed again.
	now = now.Add(mobileExchangeFailWindow + time.Second)
	resp = exchangeCode(t, env, validCode)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exchange after window status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestMobilePairingResponsesNoStore(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("enable Cache-Control = %q, want no-store", got)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodGet, "/api/mobile/status", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("status Cache-Control = %q, want no-store", got)
	}
	status := decodeResponse[mobileStatusResponse](t, resp)
	if status.Pairing == nil {
		t.Fatal("status missing pairing code")
	}

	resp = env.do(t, http.MethodPost, "/api/mobile/pair", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pair status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("pair Cache-Control = %q, want no-store", got)
	}
	rotated := decodeResponse[pairingResponse](t, resp)

	resp = exchangeCode(t, env, rotated.Code)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exchange status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("exchange Cache-Control = %q, want no-store", got)
	}
	resp.Body.Close()
}

func TestMobileTailscaleOwnerLoginAuthorized(t *testing.T) {
	env := newMobileTestEnv(t, "", configureFakeTailscale)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "tailscale"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable tailscale status = %d", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)
	if !enabled.Enabled || enabled.Mode != mobile.ModeTailscale {
		t.Fatalf("unexpected tailscale status: %+v", enabled)
	}

	tests := []struct {
		name  string
		login string
		want  int
	}{
		{name: "owner login", login: "user@example.com", want: http.StatusOK},
		{name: "owner login case-insensitive and trimmed", login: "  USER@Example.com  ", want: http.StatusOK},
		{name: "different tailnet member", login: "mallory@example.com", want: http.StatusUnauthorized},
		{name: "empty login", login: "  ", want: http.StatusUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := mobileDirectRequest(env.server, http.MethodGet, "/api/health",
				"127.0.0.1:7337", "127.0.0.1:5555",
				map[string]string{
					"X-Forwarded-For":      "100.64.0.10",
					"Tailscale-User-Login": tc.login,
				}, "")
			if rec.Code != tc.want {
				t.Fatalf("health with Tailscale-User-Login %q = %d, want %d: %s",
					tc.login, rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestMobileTailscaleUnknownOwnerFallsBackToToken(t *testing.T) {
	env := newMobileTestEnv(t, "", func(cfg *mobile.Config) {
		cfg.LookPath = func(string) (string, error) { return "/fake/tailscale", nil }
		cfg.CommandContext = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			if len(args) > 0 && args[0] == "status" {
				return exec.CommandContext(ctx, "/bin/sh", "-c",
					`printf '%s' '{"BackendState":"Running","Self":{"UserID":1,"DNSName":"box.tailnet.ts.net."}}'`)
			}
			return exec.CommandContext(ctx, "/bin/sh", "-c",
				`printf 'Available within your tailnet:\n'; exec /bin/sleep 60`)
		}
	})

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "tailscale"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable tailscale status = %d", resp.StatusCode)
	}
	enabled := decodeResponse[mobileStatusResponse](t, resp)
	if !enabled.Enabled || enabled.Mode != mobile.ModeTailscale || enabled.Pairing == nil {
		t.Fatalf("unexpected tailscale status: %+v", enabled)
	}

	rec := mobileDirectRequest(env.server, http.MethodGet, "/api/health",
		"127.0.0.1:7337", "127.0.0.1:5555",
		map[string]string{
			"X-Forwarded-For":      "100.64.0.10",
			"Tailscale-User-Login": "user@example.com",
		}, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown owner tailscale-user health = %d, want 401", rec.Code)
	}

	resp = exchangeCode(t, env, enabled.Pairing.Code)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pair exchange status = %d", resp.StatusCode)
	}
	exchanged := decodeResponse[struct {
		Token string `json:"token"`
	}](t, resp)
	if exchanged.Token == "" {
		t.Fatal("exchange returned empty token")
	}
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health",
		"127.0.0.1:7337", "127.0.0.1:5555",
		map[string]string{
			"X-Forwarded-For":      "100.64.0.10",
			"Tailscale-User-Login": "user@example.com",
			"Authorization":        "Bearer " + exchanged.Token,
		}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("bearer fallback health = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// Rotating the mobile token signs out every paired phone: the old token stops
// working, a stream opened with it closes, and only the desktop may rotate.
func TestMobileTokenRotateSignsOutDevices(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)
	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	resp.Body.Close()
	thread := env.createThread(t, map[string]any{"cwd": t.TempDir(), "provider": store.ProviderOpenCode, "model": store.DefaultOpenCodeModel})

	const lanHost, phone = "192.168.1.20:7337", "100.64.0.10:41234"
	oldToken := env.server.effectiveMobileToken()
	bearer := map[string]string{"Authorization": "Bearer " + oldToken}

	// A phone cannot rotate, even holding a valid token.
	rec := mobileDirectRequest(env.server, http.MethodPost, "/api/mobile/token/rotate", lanHost, phone, bearer, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("phone rotate = %d, want 403", rec.Code)
	}

	// The phone holds a live stream opened with the old token.
	streamDone := make(chan int, 1)
	go func() {
		rec := mobileDirectRequest(env.server, http.MethodGet, "/api/threads/"+thread.ID+"/events?token="+oldToken, lanHost, phone, nil, "")
		streamDone <- rec.Code
	}()
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for subscribed := false; !subscribed; {
		select {
		case <-deadline:
			t.Fatal("phone stream never subscribed")
		case code := <-streamDone:
			t.Fatalf("phone stream ended early with %d", code)
		case <-tick.C:
			env.server.mu.Lock()
			subscribed = env.server.sseClients > 0
			env.server.mu.Unlock()
		}
	}

	resp = env.do(t, http.MethodPost, "/api/mobile/token/rotate", nil, "")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("desktop rotate = %d, want 204", resp.StatusCode)
	}
	resp.Body.Close()

	select {
	case <-streamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("stream opened with the old token stayed open after rotation")
	}
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health", lanHost, phone, bearer, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old token after rotate = %d, want 401", rec.Code)
	}
	newToken := env.server.effectiveMobileToken()
	if newToken == oldToken {
		t.Fatal("token did not change")
	}
	rec = mobileDirectRequest(env.server, http.MethodGet, "/api/health", lanHost, phone,
		map[string]string{"Authorization": "Bearer " + newToken}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("new token after rotate = %d, want 200", rec.Code)
	}
}

func TestMobileTokenRotateRefusedWithFixedToken(t *testing.T) {
	env := newMobileTestEnv(t, "fixed-secret", nil)
	resp := env.do(t, http.MethodPost, "/api/mobile/token/rotate", nil, "fixed-secret")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("rotate with fixed token = %d, want 409", resp.StatusCode)
	}
	resp.Body.Close()
}
