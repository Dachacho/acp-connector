package httpapi

import (
	"strings"
	"sync"
	"testing"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

func TestResolveModel(t *testing.T) {
	env := newTestEnvWith(t, "", func(cfg *Config) {
		cfg.Providers["claude"] = newFakeProvider("claude", []provider.ModelInfo{{ID: "opus", Label: "Opus", ReasoningEfforts: []string{"low", "medium", "high", "max"}}})
		cfg.Providers["codex"] = newFakeProvider("codex", []provider.ModelInfo{{ID: "gpt-6.3-astra", Label: "Astra", ReasoningEfforts: []string{"medium", "xhigh"}}})
	})
	env.acp.setModels([]provider.ModelInfo{{ID: "claude-opus-5-5-medium", Label: "Claude Opus 5.5 Medium"}, {ID: "alpha-one", Label: "Alpha One"}, {ID: "alpha-two", Label: "Alpha Two"}}, nil)
	var wg sync.WaitGroup
	for _, tc := range []struct{ hint, q, pin, name, id string }{
		{"", "claude-opus-5-5-medium", "", "acp", "claude-opus-5-5-medium"},
		{"", "deepseek-v4.1-flash", "", "opencode", store.DefaultOpenCodeModel},
		{"oc", "deepseek flash", "", "opencode", store.DefaultOpenCodeModel},
		{"", "opus#effort=medium", "", "claude", "opus#effort=medium"},
		{"cc", "opus hi", "", "claude", "opus#effort=high"},
		{"cc", "opus lo", "", "claude", "opus#effort=low"},
		{"agy", "opus med", "", "acp", "claude-opus-5-5-medium"},
		{"", "gpt-6.3-astra#effort=medium", "", "codex", "gpt-6.3-astra#effort=medium"},
		{"", "astra xh", "", "codex", "gpt-6.3-astra#effort=xhigh"},
		{"", "alpha", "acp::alpha-two", "acp", "alpha-two"},
	} {
		wg.Go(func() {
			name, id, err := env.server.ResolveModel(t.Context(), "", tc.hint, tc.q, []string{tc.pin})
			if err != nil || name != tc.name || id != tc.id {
				t.Errorf("%s: %s / %s %v", tc.q, name, id, err)
			}
		})
	}
	wg.Wait()
	for q, reason := range map[string]string{"alpha": "ambiguous", "nonsense": "unknown"} {
		_, _, err := env.server.ResolveModel(t.Context(), "", "antigravity", q, nil)
		if err == nil || !strings.Contains(err.Error(), reason) || !strings.Contains(err.Error(), "acp / alpha-one (Alpha One)") {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestDelegateWorkerPreferences(t *testing.T) {
	e := newTestEnv(t, "")
	cwd := t.TempDir()
	for _, worker := range []struct{ name, id string }{{"opencode", store.DefaultOpenCodeModel}, {"acp", store.DefaultACPModel}} {
		if worker.name == "acp" {
			r := e.do(t, "PATCH", "/api/prefs", preferences{Provider: worker.name, Model: worker.id, Pins: []string{"acp::" + worker.id}}, "")
			r.Body.Close()
			if r.StatusCode != 200 {
				t.Fatal(r.Status)
			}
		}
		status, err := e.server.DelegateTask(t.Context(), mcp.DelegateRequest{Task: "worker", CWD: cwd, Wait: true})
		if err != nil {
			t.Fatal(err)
		}
		child, err := e.store.GetThread(status.ChildThreadID)
		if err != nil || child.ActiveProvider != worker.name || child.ActiveModel != worker.id {
			t.Fatal(child, err)
		}
	}
}

func TestProviderOnlyModelReferences(t *testing.T) {
	e := newTestEnv(t, "")
	th := e.createThread(t, map[string]any{"cwd": t.TempDir(), "provider": "opencode", "model": store.DefaultOpenCodeModel})
	scanner, stop := e.openSSE(t, th.ID)
	defer stop()
	content := "ask @opus, please"
	r := e.do(t, "POST", "/api/threads/"+th.ID+"/messages", sendMessageRequest{Content: content, ModelMentions: []provider.ModelMention{{Token: "@opus", Provider: "claude", Model: "opus#effort=high"}, {Token: "@gone", Provider: "acp", Model: "removed"}}}, "")
	r.Body.Close()
	if r.StatusCode != 202 {
		t.Fatal(r.Status)
	}
	readUntil(t, scanner, isDone)
	if got := e.opencode.lastCall(t).Prompt; got != content+"\n\n"+`[Model references: @opus -> provider="claude", model="opus#effort=high"]` {
		t.Fatal(got)
	}
	msgs, err := e.store.ListMessages(th.ID)
	if err != nil || len(msgs) == 0 || msgs[0].Content != content {
		t.Fatal(msgs, err)
	}
}

func TestCatalogRefreshAndPinnedIDs(t *testing.T) {
	e := newTestEnv(t, "")
	e.acp.setModels([]provider.ModelInfo{{ID: "alpha-low", Label: "Alpha Low"}, {ID: "alpha-high", Label: "Alpha High"}}, nil)
	if err := e.store.SetPref(store.PrefPinnedModels, `["acp::alpha"]`); err != nil {
		t.Fatal(err)
	}
	if got := e.server.ModelSummary(t.Context()); !strings.Contains(got, "acp / alpha-low, alpha-high") {
		t.Fatal(got)
	}
	e.acp.setModels([]provider.ModelInfo{{ID: "beta-low", Label: "Beta Low"}}, nil)
	r := e.do(t, "GET", "/api/models", nil, "")
	r.Body.Close()
	if got, err := e.server.ListModels(t.Context(), "agy", ""); err != nil || got != "acp / beta-low (Beta Low)" {
		t.Fatal(got, err)
	}
}
