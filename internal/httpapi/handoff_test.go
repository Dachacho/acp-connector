package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Dachacho/acp-connector/internal/store"
)

func TestHandoffPreviewEndpoint(t *testing.T) {
	env := newTestEnv(t, "")
	th, err := env.store.CreateThread(store.CreateThreadParams{CWD: t.TempDir(), ActiveProvider: store.ProviderOpenCode})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"the original task", "an answer"} {
		role := store.RoleUser
		if c == "an answer" {
			role = store.RoleAssistant
		}
		if _, err := env.store.AppendMessage(store.AppendMessageParams{ThreadID: th.ID, Role: role, Content: c}); err != nil {
			t.Fatal(err)
		}
	}

	type payload struct {
		Provider       string              `json:"provider"`
		ActiveProvider string              `json:"activeProvider"`
		Handoff        store.HandoffReport `json:"handoff"`
	}

	tests := []struct {
		name       string
		path       string
		wantStatus int
		check      func(t *testing.T, p payload)
	}{
		{
			name:       "switching provider previews the full transcript",
			path:       "/api/threads/" + th.ID + "/handoff?provider=" + store.ProviderACP,
			wantStatus: http.StatusOK,
			check: func(t *testing.T, p payload) {
				if p.Provider != store.ProviderACP || p.ActiveProvider != store.ProviderOpenCode {
					t.Errorf("provider = %q active = %q", p.Provider, p.ActiveProvider)
				}
				h := p.Handoff
				if h.Mode != "fresh" || h.Total != 2 || h.Included != 2 || h.Dropped != 0 {
					t.Errorf("handoff = %+v", h)
				}
				if !strings.Contains(h.Text, "the original task") {
					t.Errorf("text = %q", h.Text)
				}
			},
		},
		{
			name:       "defaults to the active provider",
			path:       "/api/threads/" + th.ID + "/handoff",
			wantStatus: http.StatusOK,
			check: func(t *testing.T, p payload) {
				if p.Provider != store.ProviderOpenCode {
					t.Errorf("provider = %q", p.Provider)
				}
			},
		},
		{name: "unknown provider", path: "/api/threads/" + th.ID + "/handoff?provider=nope", wantStatus: http.StatusBadRequest},
		{name: "missing thread", path: "/api/threads/thr_missing/handoff", wantStatus: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := env.do(t, http.MethodGet, tt.path, nil, "")
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if tt.check != nil {
				tt.check(t, decodeResponse[payload](t, resp))
			} else {
				_ = resp.Body.Close()
			}
		})
	}

	// Preview must not move cursors: the real send still hands off everything.
	if h, err := env.store.BuildDeltaHandoff(th.ID, store.ProviderACP, 0); err != nil || !strings.Contains(h, "the original task") {
		t.Fatalf("preview had side effects: %q, %v", h, err)
	}
}
