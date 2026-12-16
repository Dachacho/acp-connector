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
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	sqlite "modernc.org/sqlite"
)

// Providers supported by the connector.
const (
	ProviderOpenCode = "opencode"
	ProviderCodex    = "codex"
	ProviderACP      = "acp"
	// ProviderClaude is Claude Code driven through its ACP adapter
	// (claude-agent-acp). It only uses thread_sessions, never legacy columns.
	ProviderClaude = "claude"
)

// Default models used when a caller does not pin one.
const (
	DefaultOpenCodeModel = "opencode-go/deepseek-v4.1-flash"
	DefaultCodexModel    = "default"
	DefaultACPModel      = "gemini-4-neon-high"
	DefaultClaudeModel   = "default"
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
	WorktreeBase      *string `json:"worktreeBase,omitempty"`
	ParentThreadID    *string `json:"parentThreadId,omitempty"`
	ActiveProvider    string  `json:"activeProvider"`
	ActiveModel       string  `json:"activeModel"`
	CodexSessionID    *string `json:"codexSessionId,omitempty"`
	CodexSyncedSeq    int     `json:"codexSyncedSeq,omitempty"`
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
	WorktreeBase   string `json:"worktreeBase,omitempty"`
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
	WorktreeBase   *string `json:"worktreeBase,omitempty"`
	Status         *string `json:"status,omitempty"`
	Resolved       *bool   `json:"resolved,omitempty"`
}

// AppendMessageParams appends a message. Seq is assigned by the store.
type AppendMessageParams struct {
	// QueueID consumes the pending prompt atomically with the user message.
	QueueID     string       `json:"-"`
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
	onDisk := isOnDiskPath(path)
	if onDisk {
		// Create the file private before SQLite touches it, so it is never
		// briefly world-readable; SQLite then copies this mode to -wal/-shm.
		if err := createPrivateFile(path); err != nil {
			return nil, fmt.Errorf("store: create database: %w", err)
		}
	}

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
			if onDisk {
				restrictDatabaseFiles(path)
			}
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

// databaseFileMode keeps conversation history readable by the owner only.
const databaseFileMode os.FileMode = 0o600

// isOnDiskPath reports whether path names a plain file (not an in-memory
// database or a file: URI, whose real path and mode SQLite resolves itself).
func isOnDiskPath(path string) bool {
	trimmed := strings.TrimSpace(path)
	return trimmed != ":memory:" && !strings.HasPrefix(trimmed, "file:")
}

// createPrivateFile creates path with databaseFileMode when it is missing and
// tightens the mode of an existing file.
func createPrivateFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, databaseFileMode)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(path, databaseFileMode)
}

// restrictDatabaseFiles best-effort tightens the database and its WAL
// sidecars, which a previous (older) daemon may have created 0644.
func restrictDatabaseFiles(path string) {
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		_ = os.Chmod(name, databaseFileMode)
	}
}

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
	// WAL makes synchronous=NORMAL durable against application crashes (only
	// an OS crash/power loss can roll back the last commits), and it skips the
	// per-commit fsync. The cache/mmap sizes are bounded for 8 GB machines:
	// an 8 MB page cache (negative = KiB) and up to 32 MB of mapped reads,
	// which are file-backed pages the OS can evict at will.
	query.Add("_pragma", "synchronous(NORMAL)")
	query.Add("_pragma", "temp_store(MEMORY)")
	query.Add("_pragma", "cache_size(-8000)")
	query.Add("_pragma", "mmap_size(33554432)")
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

// newID returns prefix + "_" + 24 hex chars, built in one allocation.
func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	const hexDigits = "0123456789abcdef"
	var sb strings.Builder
	sb.Grow(len(prefix) + 1 + hex.EncodedLen(len(b)))
	sb.WriteString(prefix)
	sb.WriteByte('_')
	for _, v := range b {
		sb.WriteByte(hexDigits[v>>4])
		sb.WriteByte(hexDigits[v&0x0f])
	}
	return sb.String()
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
	if provider == "" || provider != strings.TrimSpace(provider) {
		return false
	}
	return !strings.ContainsFunc(provider, unicode.IsSpace)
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
	switch provider {
	case ProviderCodex:
		return DefaultCodexModel
	case ProviderACP:
		return DefaultACPModel
	case ProviderClaude:
		return DefaultClaudeModel
	case ProviderOpenCode:
		return DefaultOpenCodeModel
	default:
		return "default"
	}
}

// legacyProviderColumns maps a built-in provider to its legacy columns on
// threads. Generic providers only live in thread_sessions.
func legacyProviderColumns(provider string) (sessionCol, seqCol string, ok bool) {
	switch provider {
	case ProviderOpenCode:
		return "opencode_session_id", "opencode_synced_seq", true
	case ProviderCodex:
		return "codex_session_id", "codex_synced_seq", true
	case ProviderACP:
		return "acp_session_id", "acp_synced_seq", true
	default:
		return "", "", false
	}
}
