package store

import (
	"path/filepath"
	"testing"
)

func TestProviderQuotasPersistAndUpsert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	quotas, err := s.LoadProviderQuotas()
	if err != nil {
		t.Fatalf("LoadProviderQuotas() empty error = %v", err)
	}
	if len(quotas) != 0 {
		t.Fatalf("LoadProviderQuotas() empty = %+v, want empty map", quotas)
	}

	acpJSON := `{"provider":"acp","plan":"Google AI Pro","source":"tier"}`
	openCodeJSON := `{"provider":"opencode","plan":"OpenCode Go","source":"live"}`
	if err := s.SaveProviderQuota(ProviderACP, acpJSON); err != nil {
		t.Fatalf("SaveProviderQuota(acp) error = %v", err)
	}
	if err := s.SaveProviderQuota(ProviderOpenCode, openCodeJSON); err != nil {
		t.Fatalf("SaveProviderQuota(opencode) error = %v", err)
	}
	quotas, err = s.LoadProviderQuotas()
	if err != nil {
		t.Fatalf("LoadProviderQuotas() error = %v", err)
	}
	if len(quotas) != 2 || quotas[ProviderACP] != acpJSON || quotas[ProviderOpenCode] != openCodeJSON {
		t.Fatalf("LoadProviderQuotas() = %+v", quotas)
	}

	updatedACP := `{"provider":"acp","plan":"Google AI Ultra","source":"live"}`
	if err := s.SaveProviderQuota(ProviderACP, updatedACP); err != nil {
		t.Fatalf("SaveProviderQuota(acp upsert) error = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen Open() error = %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	quotas, err = reopened.LoadProviderQuotas()
	if err != nil {
		t.Fatalf("reopened LoadProviderQuotas() error = %v", err)
	}
	if len(quotas) != 2 || quotas[ProviderACP] != updatedACP || quotas[ProviderOpenCode] != openCodeJSON {
		t.Fatalf("reopened LoadProviderQuotas() = %+v", quotas)
	}
}
