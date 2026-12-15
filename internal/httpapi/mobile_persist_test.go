package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/Dachacho/acp-connector/internal/mobile"
	"github.com/Dachacho/acp-connector/internal/store"
)

func storedMobileMode(t *testing.T, st *store.Store) (string, bool) {
	t.Helper()
	value, ok, err := st.GetPref(store.PrefMobileMode)
	if err != nil {
		t.Fatalf("get %s: %v", store.PrefMobileMode, err)
	}
	return value, ok
}

func TestMobileEnablePersistsMode(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable lan = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	if got, ok := storedMobileMode(t, env.store); !ok || got != mobile.ModeLAN {
		t.Fatalf("persisted mobile mode = %q (ok=%v), want %q", got, ok, mobile.ModeLAN)
	}
	if got := env.server.SavedMobileMode(); got != mobile.ModeLAN {
		t.Fatalf("SavedMobileMode = %q, want %q", got, mobile.ModeLAN)
	}
}

func TestMobileEnableTailscalePersistsMode(t *testing.T) {
	env := newMobileTestEnv(t, "", configureFakeTailscale)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "tailscale"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable tailscale = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	if got, ok := storedMobileMode(t, env.store); !ok || got != mobile.ModeTailscale {
		t.Fatalf("persisted mobile mode = %q (ok=%v), want %q", got, ok, mobile.ModeTailscale)
	}
	if got := env.server.SavedMobileMode(); got != mobile.ModeTailscale {
		t.Fatalf("SavedMobileMode = %q, want %q", got, mobile.ModeTailscale)
	}
}

func TestMobileDisablePersistsOff(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable lan = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	resp = env.do(t, http.MethodPost, "/api/mobile/disable", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	if got, ok := storedMobileMode(t, env.store); !ok || got != mobile.ModeOff {
		t.Fatalf("persisted mobile mode = %q (ok=%v), want %q", got, ok, mobile.ModeOff)
	}
	if got := env.server.SavedMobileMode(); got != "" {
		t.Fatalf("SavedMobileMode after disable = %q, want empty", got)
	}
}

func TestMobileFailedEnableKeepsSavedMode(t *testing.T) {
	env := newMobileTestEnv(t, "", func(cfg *mobile.Config) {
		cfg.DetectLANIP = func() string { return "" }
	})
	if err := env.store.SetPref(store.PrefMobileMode, mobile.ModeTailscale); err != nil {
		t.Fatalf("seed pref: %v", err)
	}

	resp := env.do(t, http.MethodPost, "/api/mobile/enable", map[string]any{"mode": "lan"}, "")
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("failed enable = %d, want 422", resp.StatusCode)
	}
	resp.Body.Close()

	if got, ok := storedMobileMode(t, env.store); !ok || got != mobile.ModeTailscale {
		t.Fatalf("persisted mobile mode after failure = %q (ok=%v), want %q", got, ok, mobile.ModeTailscale)
	}
	if got := env.server.SavedMobileMode(); got != mobile.ModeTailscale {
		t.Fatalf("SavedMobileMode after failure = %q, want %q", got, mobile.ModeTailscale)
	}
}

func TestEnableMobileStartupPathDoesNotPersist(t *testing.T) {
	env := newMobileTestEnv(t, "", nil)

	if _, err := env.server.EnableMobile(context.Background(), mobile.ModeLAN); err != nil {
		t.Fatalf("EnableMobile(lan): %v", err)
	}
	if got, ok := storedMobileMode(t, env.store); ok {
		t.Fatalf("EnableMobile persisted mobile mode %q, want unset", got)
	}
	if got := env.server.SavedMobileMode(); got != "" {
		t.Fatalf("SavedMobileMode after startup EnableMobile = %q, want empty", got)
	}
}

func TestSavedMobileMode(t *testing.T) {
	cases := []struct {
		name string
		seed string
		set  bool
		want string
	}{
		{"unset", "", false, ""},
		{"lan", mobile.ModeLAN, true, mobile.ModeLAN},
		{"tailscale", mobile.ModeTailscale, true, mobile.ModeTailscale},
		{"off", mobile.ModeOff, true, ""},
		{"invalid", "bogus", true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newMobileTestEnv(t, "", nil)
			if tc.set {
				if err := env.store.SetPref(store.PrefMobileMode, tc.seed); err != nil {
					t.Fatalf("seed pref: %v", err)
				}
			}
			if got := env.server.SavedMobileMode(); got != tc.want {
				t.Fatalf("SavedMobileMode = %q, want %q", got, tc.want)
			}
		})
	}

	noStore := &Server{}
	if got := noStore.SavedMobileMode(); got != "" {
		t.Fatalf("SavedMobileMode without store = %q, want empty", got)
	}
}
