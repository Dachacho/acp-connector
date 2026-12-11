// Package store persists threads and messages in a single SQLite database.
//
// The schema and handoff behavior are defined by SPEC.md §2. The package uses
// the pure-Go modernc.org/sqlite driver so the daemon builds without CGO.
package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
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
	ParentThreadID    *string `json:"parentThreadId,omitempty"`
	ActiveProvider    string  `json:"activeProvider"`
	ActiveModel       string  `json:"activeModel"`
	OpenCodeSessionID *string `json:"opencodeSessionId,omitempty"`
	ACPSessionID      *string `json:"acpSessionId,omitempty"`
	OpenCodeSyncedSeq int     `json:"opencodeSyncedSeq"`
	ACPSyncedSeq      int     `json:"acpSyncedSeq"`
	Status            string  `json:"status"`
	CreatedAt         int64   `json:"createdAt"`
	UpdatedAt         int64   `json:"updatedAt"`
	ChildCount        int     `json:"childCount"`
}

// Message is one ordered entry in a thread transcript.
type Message struct {
	ID        string `json:"id"`
	ThreadID  string `json:"threadId"`
	Seq       int    `json:"seq"`
	Role      string `json:"role"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
	Content   string `json:"content"`
	CreatedAt int64  `json:"createdAt"`
}

// CreateThreadParams describes a new thread. Empty optional fields fall back to
// sensible defaults.
type CreateThreadParams struct {
	Title          string `json:"title,omitempty"`
	CWD            string `json:"cwd"`
	WorktreeBranch string `json:"worktreeBranch,omitempty"`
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
}

// AppendMessageParams appends a message. Seq is assigned by the store.
type AppendMessageParams struct {
	ThreadID string `json:"threadId"`
	Role     string `json:"role"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Content  string `json:"content"`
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

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}

	// A single connection serializes SQLite writes and keeps the per-connection
	// pragmas below in effect for every statement.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("store: %s: %w", pragma, err)
		}
	}

	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{db: db, path: path}, nil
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
}

func migrate(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := db.Query(`SELECT version FROM schema_migrations`)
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
	// Close before opening a transaction: the pool has exactly one connection.
	if err := rows.Close(); err != nil {
		return fmt.Errorf("store: close schema_migrations: %w", err)
	}

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("store: begin migration %d: %w", m.version, err)
		}
		for _, stmt := range m.statements {
			if _, err := tx.Exec(stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("store: migration %d: %w", m.version, err)
			}
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, m.version, nowMillis()); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: record migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %d: %w", m.version, err)
		}
	}

	return nil
}

// --- threads ------------------------------------------------------------

const threadSelect = `SELECT t.id, t.title, t.cwd, t.worktree_branch, t.parent_thread_id,
	t.active_provider, t.active_model, t.opencode_session_id, t.acp_session_id,
	t.opencode_synced_seq, t.acp_synced_seq, t.status, t.created_at, t.updated_at,
	(SELECT COUNT(*) FROM threads c WHERE c.parent_thread_id = t.id)
	FROM threads t`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanThread(sc rowScanner) (Thread, error) {
	var (
		th      Thread
		branch  sql.NullString
		parent  sql.NullString
		ocSess  sql.NullString
		acpSess sql.NullString
	)
	if err := sc.Scan(
		&th.ID, &th.Title, &th.CWD, &branch, &parent,
		&th.ActiveProvider, &th.ActiveModel, &ocSess, &acpSess,
		&th.OpenCodeSyncedSeq, &th.ACPSyncedSeq, &th.Status,
		&th.CreatedAt, &th.UpdatedAt, &th.ChildCount,
	); err != nil {
		return Thread{}, err
	}
	th.WorktreeBranch = stringPtr(branch)
	th.ParentThreadID = stringPtr(parent)
	th.OpenCodeSessionID = stringPtr(ocSess)
	th.ACPSessionID = stringPtr(acpSess)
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
		id, title, cwd, worktree_branch, parent_thread_id, active_provider, active_model,
		opencode_session_id, acp_session_id, opencode_synced_seq, acp_synced_seq,
		status, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, NULL, 0, 0, ?, ?, ?)`,
		id, title, cwd, nullText(p.WorktreeBranch), nullText(p.ParentThreadID),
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

// DeleteThread deletes a thread; its messages cascade.
func (s *Store) DeleteThread(id string) error {
	if _, err := s.db.Exec(`DELETE FROM threads WHERE id = ?`, id); err != nil {
		return fmt.Errorf("store: delete thread %q: %w", id, err)
	}
	return nil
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

	if _, err := tx.Exec(`INSERT INTO messages
		(id, thread_id, seq, role, provider, model, content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.ThreadID, msg.Seq, msg.Role, nullText(msg.Provider), nullText(msg.Model),
		msg.Content, msg.CreatedAt,
	); err != nil {
		return nil, fmt.Errorf("store: append message: %w", err)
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
	defer rows.Close()

	messages := make([]Message, 0)
	for rows.Next() {
		var (
			msg      Message
			provider sql.NullString
			model    sql.NullString
		)
		if err := rows.Scan(&msg.ID, &msg.ThreadID, &msg.Seq, &msg.Role, &provider, &model,
			&msg.Content, &msg.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: scan message: %w", err)
		}
		if provider.Valid {
			msg.Provider = provider.String
		}
		if model.Valid {
			msg.Model = model.String
		}
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate messages: %w", err)
	}
	return messages, nil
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
// seq 0. No new messages yields "". When the newest messages exceed maxChars
// (default DefaultHandoffChars), the oldest are dropped and marked.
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

	var (
		sessionID sql.NullString
		syncedSeq int
	)
	err = s.db.QueryRow(`SELECT `+sessionCol+`, `+seqCol+` FROM threads WHERE id = ?`,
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

	messages, err := s.listMessages(
		messageSelect+` WHERE m.thread_id = ? AND m.seq > ? ORDER BY m.seq ASC`,
		threadID, syncedSeq)
	if err != nil {
		return "", err
	}
	if len(messages) == 0 {
		return "", nil
	}

	return renderHandoff(messages, maxChars), nil
}

func renderHandoff(messages []Message, maxChars int) string {
	overhead := utf8.RuneCountInString(handoffOpen) + utf8.RuneCountInString(handoffClose)
	if maxChars <= overhead {
		return ""
	}

	entries := make([]string, len(messages))
	for i, msg := range messages {
		entries[i] = renderHandoffEntry(msg)
	}

	body, complete := fitNewestEntries(entries, maxChars-overhead)
	prefix := ""
	if !complete {
		prefix = handoffTruncated
		budget := maxChars - overhead - utf8.RuneCountInString(prefix)
		var fits bool
		body, fits = fitNewestEntries(entries, budget)
		if !fits {
			// Even the newest message is too large: keep its start.
			body = takeRunes(entries[len(entries)-1], budget)
		}
	}

	body = strings.TrimRight(body, "\n")
	return handoffOpen + prefix + body + handoffClose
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
