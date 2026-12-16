package store

import (
	"database/sql"
	"fmt"
)

// --- migrations ---------------------------------------------------------

type migration struct {
	version    int
	statements []string
}

// migrations is append-only. Never edit a released migration.
var migrations = []migration{
	{
		version: 1,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS threads (
				id                  TEXT PRIMARY KEY,
				title               TEXT NOT NULL,
				cwd                 TEXT NOT NULL,
				worktree_branch     TEXT,
				parent_thread_id    TEXT,
				active_provider     TEXT NOT NULL,
				active_model        TEXT NOT NULL,
				opencode_session_id TEXT,
				acp_session_id      TEXT,
				opencode_synced_seq INTEGER NOT NULL DEFAULT 0,
				acp_synced_seq      INTEGER NOT NULL DEFAULT 0,
				status              TEXT NOT NULL DEFAULT 'idle',
				created_at          INTEGER NOT NULL,
				updated_at          INTEGER NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS messages (
				id         TEXT PRIMARY KEY,
				thread_id  TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
				seq        INTEGER NOT NULL,
				role       TEXT NOT NULL,
				provider   TEXT,
				model      TEXT,
				content    TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				UNIQUE(thread_id, seq)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_threads_parent ON threads(parent_thread_id)`,
		},
	},
	{
		version: 2,
		statements: []string{
			`ALTER TABLE threads ADD COLUMN resolved_at INTEGER`,
		},
	},
	{
		version: 3,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS usage_events (
				id                  TEXT PRIMARY KEY,
				thread_id           TEXT NOT NULL,
				provider            TEXT NOT NULL,
				model               TEXT NOT NULL,
				input_tokens        INTEGER NOT NULL DEFAULT 0,
				output_tokens       INTEGER NOT NULL DEFAULT 0,
				cached_read_tokens  INTEGER NOT NULL DEFAULT 0,
				cached_write_tokens INTEGER NOT NULL DEFAULT 0,
				thought_tokens      INTEGER NOT NULL DEFAULT 0,
				total_tokens        INTEGER NOT NULL DEFAULT 0,
				context_used        INTEGER NOT NULL DEFAULT 0,
				context_size        INTEGER NOT NULL DEFAULT 0,
				cost_usd            REAL NOT NULL DEFAULT 0,
				created_at          INTEGER NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_usage_events_created ON usage_events(created_at)`,
			`CREATE TABLE IF NOT EXISTS settings (
				key        TEXT PRIMARY KEY,
				value      TEXT NOT NULL,
				updated_at INTEGER NOT NULL
			)`,
		},
	},
	{
		version: 4,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS message_attachments (
				id         TEXT PRIMARY KEY,
				thread_id  TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
				message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
				name       TEXT NOT NULL,
				mime_type  TEXT NOT NULL,
				size_bytes INTEGER NOT NULL,
				rel_path   TEXT NOT NULL,
				created_at INTEGER NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_message_attachments_thread ON message_attachments(thread_id, message_id)`,
		},
	},
	{
		version: 5,
		statements: []string{
			`ALTER TABLE threads ADD COLUMN worktree_repo TEXT`,
		},
	},
	{
		version: 6,
		statements: []string{
			`ALTER TABLE threads ADD COLUMN codex_session_id TEXT`,
			`ALTER TABLE threads ADD COLUMN codex_synced_seq INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		version: 7,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS checkpoints (
				root      TEXT PRIMARY KEY,
				thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
				record    BLOB NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS checkpoints_thread ON checkpoints(thread_id)`,
		},
	},
	{
		version: 8,
		statements: []string{
			`CREATE INDEX IF NOT EXISTS idx_threads_opencode_session ON threads(opencode_session_id) WHERE opencode_session_id IS NOT NULL`,
			`CREATE INDEX IF NOT EXISTS idx_threads_list ON threads(parent_thread_id, updated_at DESC, created_at DESC, id ASC)`,
			`CREATE INDEX IF NOT EXISTS idx_threads_cwd ON threads(cwd) WHERE cwd <> ''`,
		},
	},
	{
		version: 9,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS queued_prompts (
				thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
				id TEXT NOT NULL,
				position INTEGER NOT NULL,
				content TEXT NOT NULL,
				provider TEXT NOT NULL,
				model TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				attachments BLOB NOT NULL,
				PRIMARY KEY(thread_id, id)
			)`,
		},
	},
	{
		version: 10,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS thread_sessions (
				thread_id  TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
				provider   TEXT NOT NULL,
				session_id TEXT,
				synced_seq INTEGER NOT NULL DEFAULT 0,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY (thread_id, provider)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_thread_sessions_lookup ON thread_sessions(provider, session_id) WHERE session_id IS NOT NULL`,
			`INSERT OR IGNORE INTO thread_sessions (thread_id, provider, session_id, synced_seq, updated_at)
			 SELECT id, 'opencode', opencode_session_id, opencode_synced_seq, updated_at
			 FROM threads
			 WHERE opencode_session_id IS NOT NULL OR opencode_synced_seq > 0`,
			`INSERT OR IGNORE INTO thread_sessions (thread_id, provider, session_id, synced_seq, updated_at)
			 SELECT id, 'acp', acp_session_id, acp_synced_seq, updated_at
			 FROM threads
			 WHERE acp_session_id IS NOT NULL OR acp_synced_seq > 0`,
			`INSERT OR IGNORE INTO thread_sessions (thread_id, provider, session_id, synced_seq, updated_at)
			 SELECT id, 'codex', codex_session_id, codex_synced_seq, updated_at
			 FROM threads
			 WHERE codex_session_id IS NOT NULL OR codex_synced_seq > 0`,
		},
	},
	{
		version: 11,
		statements: []string{
			`ALTER TABLE threads ADD COLUMN worktree_base TEXT`,
		},
	},
	{
		// Covering lookups for the latest user message (edit/truncate checks)
		// and for per-thread attachment hydration in display order.
		version: 12,
		statements: []string{
			`CREATE INDEX IF NOT EXISTS idx_messages_thread_role_seq ON messages(thread_id, role, seq DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_message_attachments_thread_order ON message_attachments(thread_id, created_at, id)`,
		},
	},
	{
		// UI/delegation preferences (pinned models, default delegate worker)
		// and the exact @model mention mappings of queued prompts.
		version: 13,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS app_prefs (
				key        TEXT PRIMARY KEY,
				value      TEXT NOT NULL,
				updated_at INTEGER NOT NULL
			)`,
			`ALTER TABLE queued_prompts ADD COLUMN model_mentions TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// Last-known subscription quota snapshot per provider, so the usage
		// drawer still shows limits while a cold probe runs or after a daemon
		// restart before any live probe has answered.
		version: 14,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS provider_quotas (
				provider   TEXT PRIMARY KEY,
				quota_json TEXT NOT NULL,
				updated_at INTEGER NOT NULL
			)`,
		},
	},
}

func migrate(db *sql.DB) error {
	// Check and apply the migrations inside one immediate transaction. A
	// concurrent opener blocks on the busy timeout and then observes the
	// committed schema_migrations rows instead of re-running ALTER TABLE and
	// failing with "duplicate column name".
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin migrations: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := tx.Query(`SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("store: read schema_migrations: %w", err)
	}
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: scan schema_migrations: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("store: iterate schema_migrations: %w", err)
	}
	// Close the rows before issuing more statements on the single connection.
	if err := rows.Close(); err != nil {
		return fmt.Errorf("store: close schema_migrations: %w", err)
	}

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		for _, stmt := range m.statements {
			if _, err := tx.Exec(stmt); err != nil {
				return fmt.Errorf("store: migration %d: %w", m.version, err)
			}
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, m.version, nowMillis()); err != nil {
			return fmt.Errorf("store: record migration %d: %w", m.version, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit migrations: %w", err)
	}
	return nil
}
