package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigrationV10Backfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backfill.db")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		t.Fatalf("create schema_migrations error = %v", err)
	}
	for _, m := range migrations {
		if m.version > 9 {
			break
		}
		for _, stmt := range m.statements {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("apply migration %d error = %v", m.version, err)
			}
		}
		if _, err := db.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			m.version, nowMillis()); err != nil {
			t.Fatalf("record migration %d error = %v", m.version, err)
		}
	}

	type seed struct {
		id        string
		ocSess    any
		ocSeq     int
		acpSess   any
		acpSeq    int
		codexSess any
		codexSeq  int
		updatedAt int64
	}
	seeds := []seed{
		{id: "t1", ocSess: "ses_oc", ocSeq: 3, updatedAt: 1000},
		{id: "t2", acpSess: "acp_1", acpSeq: 2, updatedAt: 2000},
		{id: "t3", codexSess: "codex_1", codexSeq: 0, updatedAt: 3000},
		{id: "t4", updatedAt: 4000},
		{id: "t5", ocSess: nil, ocSeq: 5, updatedAt: 5000},
	}
	for _, sd := range seeds {
		if _, err := db.Exec(`INSERT INTO threads (
			id, title, cwd, active_provider, active_model,
			opencode_session_id, acp_session_id, opencode_synced_seq, acp_synced_seq,
			codex_session_id, codex_synced_seq, status, created_at, updated_at
		) VALUES (?, ?, '/work', 'opencode', 'model', ?, ?, ?, ?, ?, ?, 'idle', ?, ?)`,
			sd.id, sd.id, sd.ocSess, sd.acpSess, sd.ocSeq, sd.acpSeq,
			sd.codexSess, sd.codexSeq, sd.updatedAt, sd.updatedAt); err != nil {
			t.Fatalf("seed thread %q error = %v", sd.id, err)
		}
	}

	if err := migrate(db); err != nil {
		t.Fatalf("migrate() error = %v", err)
	}

	var indexName string
	if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`,
		"idx_thread_sessions_lookup").Scan(&indexName); err != nil {
		t.Fatalf("lookup index missing: %v", err)
	}

	type sessionRow struct {
		sessionID sql.NullString
		syncedSeq int
		updatedAt int64
	}
	rows, err := db.Query(`SELECT thread_id, provider, session_id, synced_seq, updated_at FROM thread_sessions`)
	if err != nil {
		t.Fatalf("query thread_sessions error = %v", err)
	}
	got := make(map[string]sessionRow)
	for rows.Next() {
		var threadID, provider string
		var row sessionRow
		if err := rows.Scan(&threadID, &provider, &row.sessionID, &row.syncedSeq, &row.updatedAt); err != nil {
			_ = rows.Close()
			t.Fatalf("scan thread_sessions error = %v", err)
		}
		got[threadID+"|"+provider] = row
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close thread_sessions rows error = %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("backfilled rows = %d, want 4: %+v", len(got), got)
	}
	checks := []struct {
		key        string
		wantSess   string
		wantValid  bool
		wantSeq    int
		wantUpdate int64
	}{
		{key: "t1|opencode", wantSess: "ses_oc", wantValid: true, wantSeq: 3, wantUpdate: 1000},
		{key: "t2|acp", wantSess: "acp_1", wantValid: true, wantSeq: 2, wantUpdate: 2000},
		{key: "t3|codex", wantSess: "codex_1", wantValid: true, wantSeq: 0, wantUpdate: 3000},
		{key: "t5|opencode", wantValid: false, wantSeq: 5, wantUpdate: 5000},
	}
	for _, c := range checks {
		row, ok := got[c.key]
		if !ok {
			t.Errorf("missing backfilled row %q", c.key)
			continue
		}
		if row.sessionID.Valid != c.wantValid || row.sessionID.String != c.wantSess {
			t.Errorf("%s session_id = %+v, want %q (valid=%v)", c.key, row.sessionID, c.wantSess, c.wantValid)
		}
		if row.syncedSeq != c.wantSeq || row.updatedAt != c.wantUpdate {
			t.Errorf("%s seq/updated = %d/%d, want %d/%d",
				c.key, row.syncedSeq, row.updatedAt, c.wantSeq, c.wantUpdate)
		}
	}
	if _, ok := got["t4|opencode"]; ok {
		t.Errorf("thread with no legacy session/seq should not be backfilled")
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	// Reopening must be idempotent and keep the backfilled rows.
	s, err := Open(path)
	if err != nil {
		t.Fatalf("reopen Open() error = %v", err)
	}
	defer s.Close()
	sess, seq, err := s.GetProviderSession("t1", ProviderOpenCode)
	if err != nil || sess != "ses_oc" || seq != 3 {
		t.Fatalf("GetProviderSession(t1) = %q/%d/%v, want ses_oc/3/nil", sess, seq, err)
	}
}

func TestArbitraryProviderSessions(t *testing.T) {
	s := newTestStore(t)

	th, err := s.CreateThread(CreateThreadParams{CWD: "/work", ActiveProvider: "acp-claude"})
	if err != nil {
		t.Fatalf("CreateThread(acp-claude) error = %v", err)
	}
	if th.ActiveProvider != "acp-claude" || th.ActiveModel != "default" {
		t.Fatalf("thread provider/model = %q/%q, want acp-claude/default", th.ActiveProvider, th.ActiveModel)
	}

	if sess, seq, err := s.GetProviderSession(th.ID, "acp-claude"); err != nil || sess != "" || seq != 0 {
		t.Fatalf("GetProviderSession(fresh) = %q/%d/%v, want empty/0/nil", sess, seq, err)
	}
	if _, _, err := s.GetProviderSession("thr_missing", "acp-claude"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetProviderSession(missing thread) error = %v, want sql.ErrNoRows", err)
	}

	if _, err := s.db.Exec(`UPDATE threads SET updated_at = 1 WHERE id = ?`, th.ID); err != nil {
		t.Fatalf("reset updated_at error = %v", err)
	}
	if err := s.SetProviderSession(th.ID, "acp-claude", "claude-ses"); err != nil {
		t.Fatalf("SetProviderSession(acp-claude) error = %v", err)
	}
	updated, err := s.GetThread(th.ID)
	if err != nil {
		t.Fatalf("GetThread() error = %v", err)
	}
	if updated.UpdatedAt <= 1 {
		t.Errorf("updated_at = %d, want > 1", updated.UpdatedAt)
	}
	if updated.OpenCodeSessionID != nil || updated.ACPSessionID != nil || updated.CodexSessionID != nil {
		t.Errorf("legacy session columns changed for arbitrary provider: %+v", updated)
	}

	if err := s.SetSyncedSeq(th.ID, "acp-claude", 2); err != nil {
		t.Fatalf("SetSyncedSeq(acp-claude) error = %v", err)
	}
	sess, seq, err := s.GetProviderSession(th.ID, "acp-claude")
	if err != nil || sess != "claude-ses" || seq != 2 {
		t.Fatalf("GetProviderSession() = %q/%d/%v, want claude-ses/2/nil", sess, seq, err)
	}
	if err := s.SetProviderSession(th.ID, "acp-claude", "claude-ses-2"); err != nil {
		t.Fatalf("SetProviderSession(update) error = %v", err)
	}
	sess, seq, err = s.GetProviderSession(th.ID, "acp-claude")
	if err != nil || sess != "claude-ses-2" || seq != 2 {
		t.Fatalf("GetProviderSession(update) = %q/%d/%v, want claude-ses-2/2/nil", sess, seq, err)
	}

	if err := s.SetProviderSession(th.ID, "acp-gemini", "gemini-ses"); err != nil {
		t.Fatalf("SetProviderSession(acp-gemini) error = %v", err)
	}
	if err := s.SetSyncedSeq(th.ID, "acp-gemini", 1); err != nil {
		t.Fatalf("SetSyncedSeq(acp-gemini) error = %v", err)
	}

	found, err := s.GetThreadByProviderSession("acp-claude", "claude-ses-2")
	if err != nil {
		t.Fatalf("GetThreadByProviderSession() error = %v", err)
	}
	if found.ID != th.ID {
		t.Errorf("GetThreadByProviderSession() id = %q, want %q", found.ID, th.ID)
	}
	if _, err := s.GetThreadByProviderSession("acp-claude", "nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetThreadByProviderSession(missing session) error = %v, want sql.ErrNoRows", err)
	}

	seedTranscript(t, s, th.ID)
	delta, err := s.BuildDeltaHandoff(th.ID, "acp-claude", 0)
	if err != nil {
		t.Fatalf("BuildDeltaHandoff(acp-claude) error = %v", err)
	}
	if !strings.Contains(delta, "second question") || strings.Contains(delta, "first question") {
		t.Errorf("delta handoff = %q, want only seq > 2", delta)
	}
	geminiDelta, err := s.BuildDeltaHandoff(th.ID, "acp-gemini", 0)
	if err != nil {
		t.Fatalf("BuildDeltaHandoff(acp-gemini) error = %v", err)
	}
	if !strings.Contains(geminiDelta, "first answer") || strings.Contains(geminiDelta, "first question") {
		t.Errorf("gemini delta handoff = %q, want only seq > 1", geminiDelta)
	}

	if err := s.ClearProviderSessions("acp-claude"); err != nil {
		t.Fatalf("ClearProviderSessions(acp-claude) error = %v", err)
	}
	if sess, seq, err := s.GetProviderSession(th.ID, "acp-claude"); err != nil || sess != "" || seq != 0 {
		t.Fatalf("GetProviderSession(cleared) = %q/%d/%v, want empty/0/nil", sess, seq, err)
	}
	var storedSeq int
	var storedSession sql.NullString
	if err := s.db.QueryRow(`SELECT session_id, synced_seq FROM thread_sessions
		WHERE thread_id = ? AND provider = ?`, th.ID, "acp-claude").Scan(&storedSession, &storedSeq); err != nil {
		t.Fatalf("query cleared session error = %v", err)
	}
	if storedSession.Valid || storedSeq != 2 {
		t.Errorf("cleared row session/seq = %+v/%d, want NULL/2", storedSession, storedSeq)
	}
	if sess, seq, err := s.GetProviderSession(th.ID, "acp-gemini"); err != nil || sess != "gemini-ses" || seq != 1 {
		t.Fatalf("GetProviderSession(other provider) = %q/%d/%v, want gemini-ses/1/nil", sess, seq, err)
	}
	full, err := s.BuildDeltaHandoff(th.ID, "acp-claude", 0)
	if err != nil {
		t.Fatalf("BuildDeltaHandoff(cleared) error = %v", err)
	}
	for _, want := range []string{"first question", "first answer", "second question"} {
		if !strings.Contains(full, want) {
			t.Errorf("full handoff missing %q: %q", want, full)
		}
	}

	for _, provider := range []string{"", "   ", " acp-claude", "acp claude", "acp-claude\n"} {
		if err := s.SetProviderSession(th.ID, provider, "x"); err == nil {
			t.Errorf("SetProviderSession(%q) error = nil, want error", provider)
		}
		if err := s.SetSyncedSeq(th.ID, provider, 1); err == nil {
			t.Errorf("SetSyncedSeq(%q) error = nil, want error", provider)
		}
		if _, _, err := s.GetProviderSession(th.ID, provider); err == nil {
			t.Errorf("GetProviderSession(%q) error = nil, want error", provider)
		}
		if _, err := s.GetThreadByProviderSession(provider, "x"); err == nil {
			t.Errorf("GetThreadByProviderSession(%q) error = nil, want error", provider)
		}
		if _, err := s.BuildDeltaHandoff(th.ID, provider, 0); err == nil {
			t.Errorf("BuildDeltaHandoff(%q) error = nil, want error", provider)
		}
		if err := s.ClearProviderSessions(provider); err == nil {
			t.Errorf("ClearProviderSessions(%q) error = nil, want error", provider)
		}
	}

	if err := s.SetProviderSession("thr_missing", "acp-claude", "x"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("SetProviderSession(missing thread) error = %v, want sql.ErrNoRows", err)
	}
	if err := s.SetSyncedSeq("thr_missing", "acp-claude", 1); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("SetSyncedSeq(missing thread) error = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.BuildDeltaHandoff("thr_missing", "acp-claude", 0); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("BuildDeltaHandoff(missing thread) error = %v, want sql.ErrNoRows", err)
	}
}

func TestLegacySessionFallbackAndMirroring(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	seedTranscript(t, s, th.ID)

	if _, err := s.db.Exec(`UPDATE threads SET opencode_session_id = ?, opencode_synced_seq = ? WHERE id = ?`,
		"legacy-oc", 1, th.ID); err != nil {
		t.Fatalf("seed legacy session error = %v", err)
	}
	sess, seq, err := s.GetProviderSession(th.ID, ProviderOpenCode)
	if err != nil || sess != "legacy-oc" || seq != 1 {
		t.Fatalf("GetProviderSession(legacy) = %q/%d/%v, want legacy-oc/1/nil", sess, seq, err)
	}
	found, err := s.GetThreadByProviderSession(ProviderOpenCode, "legacy-oc")
	if err != nil || found.ID != th.ID {
		t.Fatalf("GetThreadByProviderSession(legacy) = %+v/%v, want thread %q", found, err, th.ID)
	}
	delta, err := s.BuildDeltaHandoff(th.ID, ProviderOpenCode, 0)
	if err != nil {
		t.Fatalf("BuildDeltaHandoff(legacy) error = %v", err)
	}
	if !strings.Contains(delta, "first answer") || strings.Contains(delta, "first question") {
		t.Errorf("legacy delta handoff = %q, want seq > 1", delta)
	}

	if err := s.SetProviderSession(th.ID, ProviderACP, "new-acp"); err != nil {
		t.Fatalf("SetProviderSession(acp) error = %v", err)
	}
	if err := s.SetSyncedSeq(th.ID, ProviderACP, 2); err != nil {
		t.Fatalf("SetSyncedSeq(acp) error = %v", err)
	}
	var (
		tsSession  string
		tsSeq      int
		legacySess string
		legacySeq  int
	)
	if err := s.db.QueryRow(`SELECT session_id, synced_seq FROM thread_sessions WHERE thread_id = ? AND provider = ?`,
		th.ID, ProviderACP).Scan(&tsSession, &tsSeq); err != nil {
		t.Fatalf("query thread_sessions(acp) error = %v", err)
	}
	if err := s.db.QueryRow(`SELECT acp_session_id, acp_synced_seq FROM threads WHERE id = ?`,
		th.ID).Scan(&legacySess, &legacySeq); err != nil {
		t.Fatalf("query legacy acp columns error = %v", err)
	}
	if tsSession != "new-acp" || tsSeq != 2 || legacySess != "new-acp" || legacySeq != 2 {
		t.Errorf("mirrored acp = thread_sessions %q/%d, threads %q/%d; want new-acp/2 both",
			tsSession, tsSeq, legacySess, legacySeq)
	}

	if err := s.ClearProviderSessions(ProviderACP); err != nil {
		t.Fatalf("ClearProviderSessions(acp) error = %v", err)
	}
	var legacyCleared sql.NullString
	if err := s.db.QueryRow(`SELECT acp_session_id FROM threads WHERE id = ?`, th.ID).Scan(&legacyCleared); err != nil {
		t.Fatalf("query cleared legacy acp column error = %v", err)
	}
	if legacyCleared.Valid {
		t.Errorf("legacy acp_session_id = %+v, want NULL", legacyCleared)
	}
	if sess, seq, err := s.GetProviderSession(th.ID, ProviderACP); err != nil || sess != "" || seq != 0 {
		t.Fatalf("GetProviderSession(cleared acp) = %q/%d/%v, want empty/0/nil", sess, seq, err)
	}
}
