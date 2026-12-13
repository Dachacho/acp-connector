// Package store persists threads and messages in a single SQLite database.
//
// The schema and handoff behavior are defined by SPEC.md §2. The package uses
// the pure-Go modernc.org/sqlite driver so the daemon builds without CGO.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	sqlite "modernc.org/sqlite"
)

// Providers supported by the connector.
const (
	ProviderOpenCode = "opencode"
	ProviderACP      = "acp"
)

// Default models used when a caller does not pin one.
const (
	DefaultOpenCodeModel = "opencode-go/deepseek-v4.1-flash"
	DefaultACPModel      = "gemini-4-neon-high"
)

// Thread run states.
const (
	StatusIdle    = "idle"
	StatusRunning = "running"
	StatusError   = "error"
)

// Message roles.
const (
	RoleUser        = "user"
	RoleAssistant   = "assistant"
	RoleToolSummary = "tool_summary"
	RoleSystem      = "system"
)

// DefaultHandoffChars is the `<context_handoff>` budget from SPEC.md §2.
const DefaultHandoffChars = 16000

// Thread is a conversation. Delegated subagent threads carry ParentThreadID.
type Thread struct {
	ID                string  `json:"id"`
	Title             string  `json:"title"`
	CWD               string  `json:"cwd"`
	WorktreeBranch    *string `json:"worktreeBranch,omitempty"`
	WorktreeRepo      *string `json:"worktreeRepo,omitempty"`
	ParentThreadID    *string `json:"parentThreadId,omitempty"`
	ActiveProvider    string  `json:"activeProvider"`
	ActiveModel       string  `json:"activeModel"`
	OpenCodeSessionID *string `json:"opencodeSessionId,omitempty"`
	ACPSessionID      *string `json:"acpSessionId,omitempty"`
	OpenCodeSyncedSeq int     `json:"opencodeSyncedSeq"`
	ACPSyncedSeq      int     `json:"acpSyncedSeq"`
	Status            string  `json:"status"`
	Resolved          bool    `json:"resolved"`
	ResolvedAt        *int64  `json:"resolvedAt,omitempty"`
	CreatedAt         int64   `json:"createdAt"`
	UpdatedAt         int64   `json:"updatedAt"`
	ChildCount        int     `json:"childCount"`
	// GitBranch is transient: the checked-out branch of CWD, filled by the
	// thread-detail handler for the topbar breadcrumb. It is never persisted.
	GitBranch string `json:"gitBranch,omitempty"`
}

// Attachment is one image pasted into a user message. The bytes live on disk
// (RelPath is relative to the server's attachments directory) so neither the
// database nor the process keeps base64 image data in memory.
type Attachment struct {
	ID        string `json:"id"`
	ThreadID  string `json:"threadId"`
	MessageID string `json:"messageId"`
	Name      string `json:"name"`
	MimeType  string `json:"mimeType"`
	SizeBytes int64  `json:"sizeBytes"`
	// RelPath is server-internal; clients fetch the bytes through URL.
	RelPath   string `json:"-"`
	URL       string `json:"url,omitempty"`
	CreatedAt int64  `json:"createdAt"`
}

// Message is one ordered entry in a thread transcript.
type Message struct {
	ID          string       `json:"id"`
	ThreadID    string       `json:"threadId"`
	Seq         int          `json:"seq"`
	Role        string       `json:"role"`
	Provider    string       `json:"provider,omitempty"`
	Model       string       `json:"model,omitempty"`
	Content     string       `json:"content"`
	Attachments []Attachment `json:"attachments,omitempty"`
	CreatedAt   int64        `json:"createdAt"`
}

// CreateThreadParams describes a new thread. Empty optional fields fall back to
// sensible defaults.
type CreateThreadParams struct {
	Title          string `json:"title,omitempty"`
	CWD            string `json:"cwd"`
	WorktreeBranch string `json:"worktreeBranch,omitempty"`
	WorktreeRepo   string `json:"worktreeRepo,omitempty"`
	ParentThreadID string `json:"parentThreadId,omitempty"`
	ActiveProvider string `json:"activeProvider,omitempty"`
	ActiveModel    string `json:"activeModel,omitempty"`
	Status         string `json:"status,omitempty"`
}

// UpdateThreadParams patches a thread. Nil fields are left untouched.
type UpdateThreadParams struct {
	Title          *string `json:"title,omitempty"`
	ActiveProvider *string `json:"activeProvider,omitempty"`
	ActiveModel    *string `json:"activeModel,omitempty"`
	WorktreeBranch *string `json:"worktreeBranch,omitempty"`
	Status         *string `json:"status,omitempty"`
	Resolved       *bool   `json:"resolved,omitempty"`
}

// AppendMessageParams appends a message. Seq is assigned by the store.
type AppendMessageParams struct {
	ThreadID    string       `json:"threadId"`
	Role        string       `json:"role"`
	Provider    string       `json:"provider,omitempty"`
	Model       string       `json:"model,omitempty"`
	Content     string       `json:"content"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

// UsageEvent is one provider turn's token/cost telemetry.
type UsageEvent struct {
	ID                string  `json:"id"`
	ThreadID          string  `json:"threadId"`
	Provider          string  `json:"provider"`
	Model             string  `json:"model"`
	InputTokens       int64   `json:"inputTokens"`
	OutputTokens      int64   `json:"outputTokens"`
	CachedReadTokens  int64   `json:"cachedReadTokens"`
	CachedWriteTokens int64   `json:"cachedWriteTokens"`
	ThoughtTokens     int64   `json:"thoughtTokens"`
	TotalTokens       int64   `json:"totalTokens"`
	ContextUsed       int64   `json:"contextUsed"`
	ContextSize       int64   `json:"contextSize"`
	CostUSD           float64 `json:"costUsd"`
	CreatedAt         int64   `json:"createdAt"`
}

// UsageBucket is an aggregate of usage events over a time window.
type UsageBucket struct {
	Turns             int64   `json:"turns"`
	InputTokens       int64   `json:"inputTokens"`
	OutputTokens      int64   `json:"outputTokens"`
	CachedReadTokens  int64   `json:"cachedReadTokens"`
	CachedWriteTokens int64   `json:"cachedWriteTokens"`
	ThoughtTokens     int64   `json:"thoughtTokens"`
	TotalTokens       int64   `json:"totalTokens"`
	CostUSD           float64 `json:"costUsd"`
}

// ProviderUsageSummary groups usage by window for one provider.
type ProviderUsageSummary struct {
	Today   UsageBucket `json:"today"`
	Week    UsageBucket `json:"week"`
	AllTime UsageBucket `json:"allTime"`
}

// Store is a handle to the SQLite database. It is safe for concurrent use.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens (or creates) the database at path, applies the connection pragmas,
// and runs additive migrations.
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("store: database path is required")
	}

	// Bind the pragmas to the DSN so every physical connection is configured
	// before it is used. Executing them one by one is racy: a concurrent opener
	// can reach journal_mode=WAL before busy_timeout is in effect and fail with
	// SQLITE_BUSY. `_txlock=immediate` also makes `BEGIN` take the write lock up
	// front, avoiding SQLITE_BUSY_SNAPSHOT on cross-connection writers.
	//
	// The very first open still races the WAL conversion itself: SQLite may
	// return SQLITE_BUSY rather than invoking the busy handler while another
	// process takes the exclusive lock to switch the journal mode. Retry the
	// whole open bounded; once WAL + the migrations exist, every retry is a
	// no-op.
	dsn := sqliteDSN(path)
	var lastErr error
	for attempt := 1; attempt <= openMaxAttempts; attempt++ {
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			return nil, fmt.Errorf("store: open sqlite: %w", err)
		}

		// A single connection serializes SQLite writes and keeps the
		// per-connection DSN pragmas in effect for every statement.
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)

		if err := migrate(db); err == nil {
			return &Store{db: db, path: path}, nil
		} else {
			lastErr = err
			_ = db.Close()
		}

		if !isSQLiteBusy(lastErr) || attempt == openMaxAttempts {
			return nil, lastErr
		}
		time.Sleep(openRetryDelay(attempt))
	}
	return nil, lastErr
}

const openMaxAttempts = 10

// openRetryDelay grows from 25ms to a 1s cap. The total wait is about 6s,
// comfortably inside a daemon startup budget.
func openRetryDelay(attempt int) time.Duration {
	delay := 25 * time.Millisecond << (attempt - 1)
	if delay > time.Second {
		delay = time.Second
	}
	return delay
}

// isSQLiteBusy reports whether err is SQLITE_BUSY or SQLITE_BUSY_SNAPSHOT.
func isSQLiteBusy(err error) bool {
	var sqlErr *sqlite.Error
	if !errors.As(err, &sqlErr) {
		return false
	}
	return sqlErr.Code()&0xff == 5 // SQLITE_BUSY
}

// sqliteDSN appends the connection pragmas the daemon depends on. It works for
// both a plain file name and a `file:` URI (the driver peels the query off a
// plain name before opening it).
func sqliteDSN(path string) string {
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "foreign_keys(1)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Set("_txlock", "immediate")

	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + query.Encode()
}

// Close releases the database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Path reports the database file path.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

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

// --- threads ------------------------------------------------------------

const threadSelect = `SELECT t.id, t.title, t.cwd, t.worktree_branch, t.worktree_repo, t.parent_thread_id,
	t.active_provider, t.active_model, t.opencode_session_id, t.acp_session_id,
	t.opencode_synced_seq, t.acp_synced_seq, t.status, t.resolved_at, t.created_at, t.updated_at,
	(SELECT COUNT(*) FROM threads c WHERE c.parent_thread_id = t.id)
	FROM threads t`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanThread(sc rowScanner) (Thread, error) {
	var (
		th           Thread
		branch       sql.NullString
		worktreeRepo sql.NullString
		parent       sql.NullString
		ocSess       sql.NullString
		acpSess      sql.NullString
		resolvedAt   sql.NullInt64
	)
	if err := sc.Scan(
		&th.ID, &th.Title, &th.CWD, &branch, &worktreeRepo, &parent,
		&th.ActiveProvider, &th.ActiveModel, &ocSess, &acpSess,
		&th.OpenCodeSyncedSeq, &th.ACPSyncedSeq, &th.Status, &resolvedAt,
		&th.CreatedAt, &th.UpdatedAt, &th.ChildCount,
	); err != nil {
		return Thread{}, err
	}
	th.WorktreeBranch = stringPtr(branch)
	th.WorktreeRepo = stringPtr(worktreeRepo)
	th.ParentThreadID = stringPtr(parent)
	th.OpenCodeSessionID = stringPtr(ocSess)
	th.ACPSessionID = stringPtr(acpSess)
	if resolvedAt.Valid {
		v := resolvedAt.Int64
		th.Resolved = true
		th.ResolvedAt = &v
	}
	return th, nil
}

// CreateThread inserts a thread and returns the stored row.
func (s *Store) CreateThread(p CreateThreadParams) (*Thread, error) {
	cwd := strings.TrimSpace(p.CWD)
	if cwd == "" {
		return nil, errors.New("store: cwd is required")
	}

	provider := p.ActiveProvider
	if provider == "" {
		provider = ProviderOpenCode
	}
	if !validProvider(provider) {
		return nil, fmt.Errorf("store: unknown provider %q", provider)
	}

	model := p.ActiveModel
	if model == "" {
		model = defaultModel(provider)
	}

	status := p.Status
	if status == "" {
		status = StatusIdle
	}
	if !validStatus(status) {
		return nil, fmt.Errorf("store: unknown status %q", status)
	}

	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = "New Thread"
	}

	id := newID("thr")
	now := nowMillis()

	if _, err := s.db.Exec(`INSERT INTO threads (
		id, title, cwd, worktree_branch, worktree_repo, parent_thread_id, active_provider, active_model,
		opencode_session_id, acp_session_id, opencode_synced_seq, acp_synced_seq,
		status, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, 0, 0, ?, ?, ?)`,
		id, title, cwd, nullText(p.WorktreeBranch), nullText(p.WorktreeRepo), nullText(p.ParentThreadID),
		provider, model, status, now, now,
	); err != nil {
		return nil, fmt.Errorf("store: create thread: %w", err)
	}

	return s.GetThread(id)
}

// GetThread fetches one thread, or sql.ErrNoRows when it does not exist.
func (s *Store) GetThread(id string) (*Thread, error) {
	th, err := scanThread(s.db.QueryRow(threadSelect+` WHERE t.id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("store: get thread %q: %w", id, err)
	}
	return &th, nil
}

// GetThreadByProviderSession finds the thread that mirrors a provider session
// id (for example an OpenCode child session). It returns sql.ErrNoRows when no
// thread has claimed the session yet.
func (s *Store) GetThreadByProviderSession(provider, sessionID string) (*Thread, error) {
	sessionCol, _, err := providerColumns(provider)
	if err != nil {
		return nil, err
	}
	th, err := scanThread(s.db.QueryRow(
		threadSelect+` WHERE t.`+sessionCol+` = ? ORDER BY t.created_at ASC, t.id ASC LIMIT 1`, sessionID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("store: get thread by session %q: %w", sessionID, err)
	}
	return &th, nil
}

// ListThreads returns top-level threads (no parent) with their child counts.
func (s *Store) ListThreads() ([]Thread, error) {
	return s.listThreads(threadSelect + ` WHERE t.parent_thread_id IS NULL
		ORDER BY t.updated_at DESC, t.created_at DESC, t.id ASC`)
}

// ListChildThreads returns the delegated child threads of parentID.
func (s *Store) ListChildThreads(parentID string) ([]Thread, error) {
	return s.listThreads(threadSelect+` WHERE t.parent_thread_id = ?
		ORDER BY t.created_at ASC, t.id ASC`, parentID)
}

func (s *Store) listThreads(query string, args ...any) ([]Thread, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list threads: %w", err)
	}
	defer rows.Close()

	threads := make([]Thread, 0)
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan thread: %w", err)
		}
		threads = append(threads, th)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate threads: %w", err)
	}
	return threads, nil
}

// UpdateThread patches a thread and returns the stored row.
func (s *Store) UpdateThread(id string, p UpdateThreadParams) (*Thread, error) {
	sets := make([]string, 0, 5)
	args := make([]any, 0, 6)

	if p.Title != nil {
		sets = append(sets, "title = ?")
		args = append(args, *p.Title)
	}
	if p.ActiveProvider != nil {
		if !validProvider(*p.ActiveProvider) {
			return nil, fmt.Errorf("store: unknown provider %q", *p.ActiveProvider)
		}
		sets = append(sets, "active_provider = ?")
		args = append(args, *p.ActiveProvider)
	}
	if p.ActiveModel != nil {
		sets = append(sets, "active_model = ?")
		args = append(args, *p.ActiveModel)
	}
	if p.WorktreeBranch != nil {
		if strings.TrimSpace(*p.WorktreeBranch) == "" {
			sets = append(sets, "worktree_branch = NULL")
		} else {
			sets = append(sets, "worktree_branch = ?")
			args = append(args, *p.WorktreeBranch)
		}
	}
	if p.Status != nil {
		if !validStatus(*p.Status) {
			return nil, fmt.Errorf("store: unknown status %q", *p.Status)
		}
		sets = append(sets, "status = ?")
		args = append(args, *p.Status)
	}
	if p.Resolved != nil {
		if *p.Resolved {
			sets = append(sets, "resolved_at = ?")
			args = append(args, nowMillis())
		} else {
			sets = append(sets, "resolved_at = NULL")
		}
	}

	if len(sets) == 0 {
		return s.GetThread(id)
	}

	sets = append(sets, "updated_at = ?")
	args = append(args, nowMillis(), id)

	res, err := s.db.Exec(`UPDATE threads SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: update thread %q: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("store: update thread %q: %w", id, err)
	}
	if affected == 0 {
		return nil, sql.ErrNoRows
	}
	return s.GetThread(id)
}

// SetThreadWorktreeRepo records the repository a worktree thread came from.
// It deliberately leaves updated_at alone: the sidebar orders threads by it,
// so a lazy backfill must not reshuffle the list.
func (s *Store) SetThreadWorktreeRepo(id, repo string) error {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return errors.New("store: worktree repo is required")
	}
	res, err := s.db.Exec(`UPDATE threads SET worktree_repo = ? WHERE id = ?`, repo, id)
	if err != nil {
		return fmt.Errorf("store: set worktree repo for %q: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: set worktree repo for %q: %w", id, err)
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeleteThread deletes a thread; its messages cascade.
func (s *Store) DeleteThread(id string) error {
	if _, err := s.db.Exec(`DELETE FROM threads WHERE id = ?`, id); err != nil {
		return fmt.Errorf("store: delete thread %q: %w", id, err)
	}
	return nil
}

// ListThreadCWDs returns every distinct working directory in use by a thread,
// including delegated child threads. The file API uses it as the set of roots
// a relative or absolute target may resolve inside.
func (s *Store) ListThreadCWDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT cwd FROM threads WHERE cwd <> ''`)
	if err != nil {
		return nil, fmt.Errorf("store: list thread cwds: %w", err)
	}
	defer rows.Close()

	cwds := make([]string, 0)
	for rows.Next() {
		var cwd string
		if err := rows.Scan(&cwd); err != nil {
			return nil, fmt.Errorf("store: scan thread cwd: %w", err)
		}
		cwds = append(cwds, cwd)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate thread cwds: %w", err)
	}
	return cwds, nil
}

// DeleteThreadTree deletes id and every descendant thread in one transaction,
// returning the deleted rows. Messages cascade with each thread.
func (s *Store) DeleteThreadTree(id string) ([]Thread, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: delete thread tree: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const treeCTE = `WITH RECURSIVE tree(id) AS (
		SELECT id FROM threads WHERE id = ?
		UNION ALL
		SELECT t.id FROM threads t JOIN tree ON t.parent_thread_id = tree.id
	)`

	rows, err := tx.Query(treeCTE+` `+threadSelect+` JOIN tree ON t.id = tree.id`, id)
	if err != nil {
		return nil, fmt.Errorf("store: load thread tree: %w", err)
	}
	threads := make([]Thread, 0, 4)
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("store: scan thread tree: %w", err)
		}
		threads = append(threads, th)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("store: iterate thread tree: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: close thread tree: %w", err)
	}
	if len(threads) == 0 {
		return nil, sql.ErrNoRows
	}

	if _, err := tx.Exec(treeCTE+` DELETE FROM threads WHERE id IN (SELECT id FROM tree)`, id); err != nil {
		return nil, fmt.Errorf("store: delete thread tree: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: delete thread tree: %w", err)
	}
	return threads, nil
}

// SetThreadStatus updates only the run status.
func (s *Store) SetThreadStatus(threadID, status string) error {
	if !validStatus(status) {
		return fmt.Errorf("store: unknown status %q", status)
	}
	return s.execThreadUpdate(`UPDATE threads SET status = ?, updated_at = ? WHERE id = ?`,
		status, nowMillis(), threadID)
}

// ResetRunningThreads flips every thread left `running` by a crashed or killed
// daemon to `error`, so a stale status can never wedge a thread forever. It is
// called once at startup and returns how many rows were repaired.
func (s *Store) ResetRunningThreads() (int64, error) {
	res, err := s.db.Exec(`UPDATE threads SET status = ?, updated_at = ? WHERE status = ?`,
		StatusError, nowMillis(), StatusRunning)
	if err != nil {
		return 0, fmt.Errorf("store: reset running threads: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: reset running threads: %w", err)
	}
	return affected, nil
}

// SetProviderSession stores (or clears, when sessionID is empty) the cached
// provider session id for a thread.
func (s *Store) SetProviderSession(threadID, provider, sessionID string) error {
	sessionCol, _, err := providerColumns(provider)
	if err != nil {
		return err
	}
	return s.execThreadUpdate(`UPDATE threads SET `+sessionCol+` = ?, updated_at = ? WHERE id = ?`,
		nullText(sessionID), nowMillis(), threadID)
}

// SetSyncedSeq records how far targetProvider has seen the transcript.
func (s *Store) SetSyncedSeq(threadID, provider string, seq int) error {
	_, seqCol, err := providerColumns(provider)
	if err != nil {
		return err
	}
	if seq < 0 {
		return fmt.Errorf("store: synced seq must be >= 0, got %d", seq)
	}
	return s.execThreadUpdate(`UPDATE threads SET `+seqCol+` = ?, updated_at = ? WHERE id = ?`,
		seq, nowMillis(), threadID)
}

// ClearACPSessions drops every cached ACP session id (used by the idle reaper).
// Synced seq values are kept: BuildDeltaHandoff treats an empty session as
// synced_seq 0, so the next ACP turn re-handoffs the transcript.
func (s *Store) ClearACPSessions() error {
	if _, err := s.db.Exec(`UPDATE threads SET acp_session_id = NULL, updated_at = ? WHERE acp_session_id IS NOT NULL`,
		nowMillis()); err != nil {
		return fmt.Errorf("store: clear acp sessions: %w", err)
	}
	return nil
}

func (s *Store) execThreadUpdate(query string, args ...any) error {
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("store: update thread: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update thread: %w", err)
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// --- messages -----------------------------------------------------------

const messageSelect = `SELECT m.id, m.thread_id, m.seq, m.role, m.provider, m.model, m.content, m.created_at
	FROM messages m`

// AppendMessage appends a message, assigning the next per-thread seq in a
// transaction so concurrent writers cannot duplicate it.
func (s *Store) AppendMessage(p AppendMessageParams) (*Message, error) {
	if strings.TrimSpace(p.ThreadID) == "" {
		return nil, errors.New("store: thread id is required")
	}
	if !validRole(p.Role) {
		return nil, fmt.Errorf("store: unknown role %q", p.Role)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: append message: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var seq int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE thread_id = ?`,
		p.ThreadID).Scan(&seq); err != nil {
		return nil, fmt.Errorf("store: next message seq: %w", err)
	}

	msg := &Message{
		ID:        newID("msg"),
		ThreadID:  p.ThreadID,
		Seq:       seq,
		Role:      p.Role,
		Provider:  strings.TrimSpace(p.Provider),
		Model:     strings.TrimSpace(p.Model),
		Content:   p.Content,
		CreatedAt: nowMillis(),
	}

	// Attachments belong to the message and are inserted in the same
	// transaction so a failed write can never leave an orphan row or a message
	// whose thumbnails are missing.
	for i := range p.Attachments {
		att := p.Attachments[i]
		if strings.TrimSpace(att.ID) == "" {
			att.ID = newID("att")
		}
		att.ThreadID = msg.ThreadID
		att.MessageID = msg.ID
		att.Name = strings.TrimSpace(att.Name)
		att.MimeType = strings.TrimSpace(att.MimeType)
		if att.CreatedAt <= 0 {
			att.CreatedAt = msg.CreatedAt
		}
		msg.Attachments = append(msg.Attachments, att)
	}

	if _, err := tx.Exec(`INSERT INTO messages
		(id, thread_id, seq, role, provider, model, content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.ThreadID, msg.Seq, msg.Role, nullText(msg.Provider), nullText(msg.Model),
		msg.Content, msg.CreatedAt,
	); err != nil {
		return nil, fmt.Errorf("store: append message: %w", err)
	}
	for _, att := range msg.Attachments {
		if _, err := tx.Exec(`INSERT INTO message_attachments
			(id, thread_id, message_id, name, mime_type, size_bytes, rel_path, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			att.ID, att.ThreadID, att.MessageID, att.Name, att.MimeType,
			att.SizeBytes, att.RelPath, att.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("store: append attachment: %w", err)
		}
	}
	if _, err := tx.Exec(`UPDATE threads SET updated_at = ? WHERE id = ?`,
		msg.CreatedAt, msg.ThreadID); err != nil {
		return nil, fmt.Errorf("store: touch thread: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: append message: %w", err)
	}
	return msg, nil
}

// ListMessages returns the full transcript in seq order.
func (s *Store) ListMessages(threadID string) ([]Message, error) {
	return s.listMessages(messageSelect+` WHERE m.thread_id = ? ORDER BY m.seq ASC`, threadID)
}

// UpdateMessageContent replaces a message's content in place. It is used to
// keep a persisted subagent card current as the child task progresses.
func (s *Store) UpdateMessageContent(id, content string) error {
	res, err := s.db.Exec(`UPDATE messages SET content = ? WHERE id = ?`, content, id)
	if err != nil {
		return fmt.Errorf("store: update message %q: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update message %q: %w", id, err)
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) listMessages(query string, args ...any) ([]Message, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list messages: %w", err)
	}

	messages := make([]Message, 0)
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("store: scan message: %w", err)
		}
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("store: iterate messages: %w", err)
	}
	// Close the transcript cursor before opening the attachment query so both
	// never sit on the same connection pool at once.
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: close messages: %w", err)
	}
	if err := s.hydrateAttachments(messages); err != nil {
		return nil, err
	}
	return messages, nil
}

// hydrateAttachments loads message attachments with one query per thread and
// attaches each row to its message, avoiding an N+1 lookup per message. Rows for
// messages outside the slice (a filtered handoff window) are ignored.
func (s *Store) hydrateAttachments(messages []Message) error {
	if len(messages) == 0 {
		return nil
	}
	index := make(map[string]int, len(messages))
	threadIDs := make(map[string]struct{}, 1)
	for i := range messages {
		index[messages[i].ID] = i
		threadIDs[messages[i].ThreadID] = struct{}{}
	}
	for threadID := range threadIDs {
		rows, err := s.db.Query(`SELECT id, thread_id, message_id, name, mime_type,
			size_bytes, rel_path, created_at
			FROM message_attachments WHERE thread_id = ?
			ORDER BY created_at ASC, id ASC`, threadID)
		if err != nil {
			return fmt.Errorf("store: list attachments: %w", err)
		}
		for rows.Next() {
			att, err := scanAttachment(rows)
			if err != nil {
				_ = rows.Close()
				return fmt.Errorf("store: scan attachment: %w", err)
			}
			if i, ok := index[att.MessageID]; ok {
				messages[i].Attachments = append(messages[i].Attachments, att)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: iterate attachments: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("store: close attachments: %w", err)
		}
	}
	return nil
}

const attachmentSelect = `SELECT id, thread_id, message_id, name, mime_type,
	size_bytes, rel_path, created_at FROM message_attachments`

func scanAttachment(sc rowScanner) (Attachment, error) {
	var att Attachment
	if err := sc.Scan(&att.ID, &att.ThreadID, &att.MessageID, &att.Name,
		&att.MimeType, &att.SizeBytes, &att.RelPath, &att.CreatedAt); err != nil {
		return Attachment{}, err
	}
	return att, nil
}

// GetAttachment returns one stored attachment scoped to its thread.
func (s *Store) GetAttachment(threadID, attachmentID string) (Attachment, error) {
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(attachmentID) == "" {
		return Attachment{}, sql.ErrNoRows
	}
	att, err := scanAttachment(s.db.QueryRow(
		attachmentSelect+` WHERE thread_id = ? AND id = ?`, threadID, attachmentID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Attachment{}, sql.ErrNoRows
		}
		return Attachment{}, fmt.Errorf("store: get attachment %q: %w", attachmentID, err)
	}
	return att, nil
}

func scanMessage(sc rowScanner) (Message, error) {
	var (
		msg      Message
		provider sql.NullString
		model    sql.NullString
	)
	if err := sc.Scan(&msg.ID, &msg.ThreadID, &msg.Seq, &msg.Role, &provider, &model,
		&msg.Content, &msg.CreatedAt); err != nil {
		return Message{}, err
	}
	if provider.Valid {
		msg.Provider = provider.String
	}
	if model.Valid {
		msg.Model = model.String
	}
	return msg, nil
}

// --- delta handoff ------------------------------------------------------

const (
	handoffOpen      = "<context_handoff>\n"
	handoffClose     = "</context_handoff>\n"
	handoffTruncated = "[...earlier context truncated]\n"
)

// BuildDeltaHandoff renders the messages targetProvider has not seen yet.
//
// The cursor is targetProvider's synced_seq, except that an empty session id
// (first use or after the idle reaper cleared it) forces a full handoff from
// seq 0. No new messages yields "". Messages are read newest-first and stop as
// soon as the rune budget is exhausted, so a long transcript can never be
// loaded into memory just to be truncated. When older messages do not fit they
// are dropped and marked.
func (s *Store) BuildDeltaHandoff(threadID, targetProvider string, maxChars int) (string, error) {
	if strings.TrimSpace(threadID) == "" {
		return "", errors.New("store: thread id is required")
	}
	sessionCol, seqCol, err := providerColumns(targetProvider)
	if err != nil {
		return "", err
	}
	if maxChars <= 0 {
		maxChars = DefaultHandoffChars
	}

	// One read transaction keeps the cursor and the messages on the same
	// snapshot even if another connection appends while the handoff is built.
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", fmt.Errorf("store: begin handoff: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		sessionID sql.NullString
		syncedSeq int
	)
	err = tx.QueryRow(`SELECT `+sessionCol+`, `+seqCol+` FROM threads WHERE id = ?`,
		threadID).Scan(&sessionID, &syncedSeq)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", sql.ErrNoRows
		}
		return "", fmt.Errorf("store: load handoff cursor: %w", err)
	}
	if !sessionID.Valid || strings.TrimSpace(sessionID.String) == "" {
		syncedSeq = 0
	}

	overhead := utf8.RuneCountInString(handoffOpen) + utf8.RuneCountInString(handoffClose)
	budget := maxChars - overhead
	if budget <= 0 {
		return "", nil
	}

	rows, err := tx.Query(
		messageSelect+` WHERE m.thread_id = ? AND m.seq > ? ORDER BY m.seq DESC`,
		threadID, syncedSeq)
	if err != nil {
		return "", fmt.Errorf("store: list handoff messages: %w", err)
	}
	defer rows.Close()

	// entries is newest-first while reading; it is reversed before rendering.
	entries := make([]string, 0, 16)
	used := 0
	truncated := false
	var newest string
	haveNewest := false

	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return "", fmt.Errorf("store: scan handoff message: %w", err)
		}
		entry := renderHandoffEntry(msg)
		if !haveNewest {
			newest = entry
			haveNewest = true
		}
		cost := utf8.RuneCountInString(entry)
		if len(entries) > 0 {
			cost++ // newline separator
		}
		if used+cost > budget {
			truncated = true
			break
		}
		entries = append(entries, entry)
		used += cost
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("store: iterate handoff messages: %w", err)
	}
	if !haveNewest {
		return "", nil
	}
	if len(entries) == 0 {
		// Even the newest message is larger than the budget.
		entries = append(entries, newest)
	}

	reverseStrings(entries)
	return renderHandoffEntries(entries, maxChars, truncated), nil
}

// renderHandoffEntries renders chronological entries within maxChars runes. It
// never exceeds the budget: the newest entry is clipped on a rune boundary when
// the truncation marker and earlier entries do not fit.
func renderHandoffEntries(entries []string, maxChars int, truncated bool) string {
	overhead := utf8.RuneCountInString(handoffOpen) + utf8.RuneCountInString(handoffClose)
	if len(entries) == 0 || maxChars <= overhead {
		return ""
	}

	budget := maxChars - overhead
	marker := ""
	if truncated {
		// At very small budgets the marker itself does not fit; drop it rather
		// than exceed the caller's cap or split a rune.
		if markerLen := utf8.RuneCountInString(handoffTruncated); budget > markerLen {
			marker = handoffTruncated
		}
	}

	bodyBudget := budget - utf8.RuneCountInString(marker)
	if bodyBudget <= 0 {
		return handoffOpen + marker + handoffClose
	}

	body, _ := fitNewestEntries(entries, bodyBudget)
	if strings.TrimSpace(body) == "" {
		// Even the newest entry does not fit: keep its start.
		body = takeRunes(entries[len(entries)-1], bodyBudget)
	}

	body = strings.TrimRight(body, "\n")
	return handoffOpen + marker + body + handoffClose
}

func renderHandoffEntry(msg Message) string {
	role := msg.Role
	if role == "" {
		role = "message"
	}
	return fmt.Sprintf("[%s] %s\n", role, msg.Content)
}

// fitNewestEntries keeps as many of the newest entries as fit in budget.
// It reports whether every entry was kept.
func fitNewestEntries(entries []string, budget int) (string, bool) {
	if budget <= 0 {
		return "", false
	}

	kept := make([]string, 0, len(entries))
	used := 0
	for i := len(entries) - 1; i >= 0; i-- {
		cost := utf8.RuneCountInString(entries[i])
		if len(kept) > 0 {
			cost++ // newline separator
		}
		if used+cost > budget {
			reverseStrings(kept)
			return strings.Join(kept, "\n"), false
		}
		kept = append(kept, entries[i])
		used += cost
	}

	reverseStrings(kept)
	return strings.Join(kept, "\n"), true
}

func reverseStrings(values []string) {
	for i, j := 0, len(values)-1; i < j; i, j = i+1, j-1 {
		values[i], values[j] = values[j], values[i]
	}
}

func takeRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[:n])
}

// --- usage telemetry ----------------------------------------------------

// RecordUsage inserts a usage event. An empty ID is generated, a non-positive
// CreatedAt is set to now, and a zero TotalTokens is derived from
// input + output + thought tokens. Negative counters and non-finite or negative
// costs are clamped so a single bad provider reading cannot poison the totals
// or make GET /api/usage fail to encode.
func (s *Store) RecordUsage(ev UsageEvent) error {
	id := ev.ID
	if strings.TrimSpace(id) == "" {
		id = newID("usg")
	}
	createdAt := ev.CreatedAt
	if createdAt <= 0 {
		createdAt = nowMillis()
	}
	input := sanitizeCount(ev.InputTokens)
	output := sanitizeCount(ev.OutputTokens)
	thought := sanitizeCount(ev.ThoughtTokens)
	cachedRead := sanitizeCount(ev.CachedReadTokens)
	cachedWrite := sanitizeCount(ev.CachedWriteTokens)
	contextUsed := sanitizeCount(ev.ContextUsed)
	contextSize := sanitizeCount(ev.ContextSize)
	total := sanitizeCount(ev.TotalTokens)
	if total == 0 {
		total = input + output + thought
	}

	if _, err := s.db.Exec(`INSERT INTO usage_events (
		id, thread_id, provider, model, input_tokens, output_tokens,
		cached_read_tokens, cached_write_tokens, thought_tokens, total_tokens,
		context_used, context_size, cost_usd, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, ev.ThreadID, ev.Provider, ev.Model, input, output,
		cachedRead, cachedWrite, thought, total,
		contextUsed, contextSize, sanitizeCost(ev.CostUSD), createdAt,
	); err != nil {
		return fmt.Errorf("store: record usage: %w", err)
	}
	return nil
}

// sanitizeCount clamps negative token counters to zero.
func sanitizeCount(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}

// sanitizeCost clamps negative, NaN, and infinite costs to zero. SQLite accepts
// all of them, but encoding +Inf or NaN as JSON fails and permanently breaks
// GET /api/usage.
func sanitizeCost(value float64) float64 {
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

// UsageSummary aggregates usage events per provider for today (since local
// midnight), the last seven days, and all time.
func (s *Store) UsageSummary() (map[string]ProviderUsageSummary, error) {
	now := nowMillis()

	today, err := s.usageBucketsSince(startOfLocalDayMillis(now))
	if err != nil {
		return nil, err
	}
	week, err := s.usageBucketsSince(now - weekMillis)
	if err != nil {
		return nil, err
	}
	allTime, err := s.usageBucketsSince(0)
	if err != nil {
		return nil, err
	}

	summary := make(map[string]ProviderUsageSummary, len(allTime))
	for _, buckets := range []map[string]UsageBucket{today, week, allTime} {
		for provider := range buckets {
			if _, ok := summary[provider]; !ok {
				summary[provider] = ProviderUsageSummary{}
			}
		}
	}
	for provider, bucket := range today {
		entry := summary[provider]
		entry.Today = bucket
		summary[provider] = entry
	}
	for provider, bucket := range week {
		entry := summary[provider]
		entry.Week = bucket
		summary[provider] = entry
	}
	for provider, bucket := range allTime {
		entry := summary[provider]
		entry.AllTime = bucket
		summary[provider] = entry
	}
	return summary, nil
}

// usageBucketsSince groups usage events at or after since (epoch millis) by
// provider. A since of 0 means all rows.
func (s *Store) usageBucketsSince(since int64) (map[string]UsageBucket, error) {
	query := `SELECT provider,
		COUNT(*),
		COALESCE(SUM(input_tokens), 0),
		COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(cached_read_tokens), 0),
		COALESCE(SUM(cached_write_tokens), 0),
		COALESCE(SUM(thought_tokens), 0),
		COALESCE(SUM(total_tokens), 0),
		COALESCE(SUM(cost_usd), 0)
		FROM usage_events`
	args := make([]any, 0, 1)
	if since > 0 {
		query += ` WHERE created_at >= ?`
		args = append(args, since)
	}
	query += ` GROUP BY provider`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: usage summary: %w", err)
	}
	defer rows.Close()

	buckets := make(map[string]UsageBucket)
	for rows.Next() {
		var (
			provider string
			bucket   UsageBucket
		)
		if err := rows.Scan(&provider, &bucket.Turns, &bucket.InputTokens, &bucket.OutputTokens,
			&bucket.CachedReadTokens, &bucket.CachedWriteTokens, &bucket.ThoughtTokens,
			&bucket.TotalTokens, &bucket.CostUSD); err != nil {
			return nil, fmt.Errorf("store: scan usage summary: %w", err)
		}
		buckets[provider] = bucket
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate usage summary: %w", err)
	}
	return buckets, nil
}

func startOfLocalDayMillis(now int64) int64 {
	t := time.UnixMilli(now).Local()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location()).UnixMilli()
}

// weekMillis is the rolling window used by UsageSummary's week bucket.
const weekMillis int64 = 7 * 24 * 60 * 60 * 1000

// --- settings -----------------------------------------------------------

// GetSetting returns the stored value for key, or "" when it is not set.
func (s *Store) GetSetting(key string) (string, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("store: get setting %q: %w", key, err)
	}
	return value, nil
}

// SetSetting inserts or replaces a setting value.
func (s *Store) SetSetting(key, value string) error {
	if _, err := s.db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, nowMillis()); err != nil {
		return fmt.Errorf("store: set setting %q: %w", key, err)
	}
	return nil
}

// --- helpers ------------------------------------------------------------

func nowMillis() int64 {
	return time.Now().UnixMilli()
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func nullText(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func stringPtr(ns sql.NullString) *string {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	value := ns.String
	return &value
}

func validProvider(provider string) bool {
	return provider == ProviderOpenCode || provider == ProviderACP
}

func validStatus(status string) bool {
	switch status {
	case StatusIdle, StatusRunning, StatusError:
		return true
	default:
		return false
	}
}

func validRole(role string) bool {
	switch role {
	case RoleUser, RoleAssistant, RoleToolSummary, RoleSystem:
		return true
	default:
		return false
	}
}

func defaultModel(provider string) string {
	if provider == ProviderACP {
		return DefaultACPModel
	}
	return DefaultOpenCodeModel
}

func providerColumns(provider string) (sessionCol, seqCol string, err error) {
	switch provider {
	case ProviderOpenCode:
		return "opencode_session_id", "opencode_synced_seq", nil
	case ProviderACP:
		return "acp_session_id", "acp_synced_seq", nil
	default:
		return "", "", fmt.Errorf("store: unknown provider %q", provider)
	}
}
