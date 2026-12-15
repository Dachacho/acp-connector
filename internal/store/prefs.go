package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
)

// --- app preferences ----------------------------------------------------

// Preference keys shared by the HTTP API and the web UI.
const (
	PrefPinnedModels            = "pinnedModels"
	PrefDefaultDelegateProvider = "defaultDelegateProvider"
	PrefDefaultDelegateModel    = "defaultDelegateModel"
	PrefGitProvider             = "gitProvider"
	PrefGitModel                = "gitModel"
	PrefMobileToken             = "mobileToken"
	PrefMobileMode              = "mobileMode"
)

// GetPref returns the stored value for key and whether it exists.
func (s *Store) GetPref(key string) (string, bool, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM app_prefs WHERE key = ?`, key).Scan(&value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("store: get pref %q: %w", key, err)
	}
	return value, true, nil
}

// SetPref inserts or replaces one preference value.
func (s *Store) SetPref(key, value string) error {
	return s.SetPrefs(map[string]string{key: value})
}

// SetPrefs upserts several preferences in one transaction so a PATCH never
// leaves a half-applied default worker (provider without its model).
func (s *Store) SetPrefs(values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin prefs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := nowMillis()
	for _, key := range keys {
		if _, err := tx.Exec(`INSERT INTO app_prefs (key, value, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			key, values[key], now); err != nil {
			return fmt.Errorf("store: set pref %q: %w", key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit prefs: %w", err)
	}
	return nil
}

// ListPrefs returns every stored preference.
func (s *Store) ListPrefs() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value FROM app_prefs`)
	if err != nil {
		return nil, fmt.Errorf("store: list prefs: %w", err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("store: scan pref: %w", err)
		}
		out[key] = value
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate prefs: %w", err)
	}
	return out, nil
}
