package store

import "fmt"

// --- provider quota snapshots -------------------------------------------

// SaveProviderQuota upserts the last-known quota snapshot JSON for provider.
// The payload is opaque to the store so it stays decoupled from internal/provider.
func (s *Store) SaveProviderQuota(provider, quotaJSON string) error {
	if _, err := s.db.Exec(`INSERT INTO provider_quotas (provider, quota_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(provider) DO UPDATE SET quota_json = excluded.quota_json, updated_at = excluded.updated_at`,
		provider, quotaJSON, nowMillis()); err != nil {
		return fmt.Errorf("store: save provider quota %q: %w", provider, err)
	}
	return nil
}

// LoadProviderQuotas returns every persisted provider quota snapshot keyed by
// provider name.
func (s *Store) LoadProviderQuotas() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT provider, quota_json FROM provider_quotas`)
	if err != nil {
		return nil, fmt.Errorf("store: load provider quotas: %w", err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var provider, quotaJSON string
		if err := rows.Scan(&provider, &quotaJSON); err != nil {
			return nil, fmt.Errorf("store: scan provider quota: %w", err)
		}
		out[provider] = quotaJSON
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate provider quotas: %w", err)
	}
	return out, nil
}
