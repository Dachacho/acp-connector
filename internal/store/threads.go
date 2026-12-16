package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// --- threads ------------------------------------------------------------

const threadSelect = `SELECT t.id, t.title, t.cwd, t.worktree_branch, t.worktree_repo, t.worktree_base, t.parent_thread_id,
	t.active_provider, t.active_model, t.opencode_session_id, t.acp_session_id,
	t.opencode_synced_seq, t.acp_synced_seq, t.codex_session_id, t.codex_synced_seq, t.status, t.resolved_at, t.created_at, t.updated_at,
	(SELECT COUNT(*) FROM threads c WHERE c.parent_thread_id = t.id)
	FROM threads t`

// The child count above stays a correlated subquery on purpose: SQLite plans
// it as one covering probe of idx_threads_parent per row. A LEFT JOIN against
// a GROUP BY aggregate was measured ~45% slower for ListThreads because it
// materializes the aggregate and builds an automatic index on every call.

type rowScanner interface {
	Scan(dest ...any) error
}

type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

func scanThread(sc rowScanner) (Thread, error) {
	var (
		th           Thread
		branch       sql.NullString
		worktreeRepo sql.NullString
		worktreeBase sql.NullString
		parent       sql.NullString
		ocSess       sql.NullString
		acpSess      sql.NullString
		codexSess    sql.NullString
		resolvedAt   sql.NullInt64
	)
	if err := sc.Scan(
		&th.ID, &th.Title, &th.CWD, &branch, &worktreeRepo, &worktreeBase, &parent,
		&th.ActiveProvider, &th.ActiveModel, &ocSess, &acpSess,
		&th.OpenCodeSyncedSeq, &th.ACPSyncedSeq, &codexSess, &th.CodexSyncedSeq, &th.Status, &resolvedAt,
		&th.CreatedAt, &th.UpdatedAt, &th.ChildCount,
	); err != nil {
		return Thread{}, err
	}
	th.WorktreeBranch = stringPtr(branch)
	th.WorktreeRepo = stringPtr(worktreeRepo)
	th.WorktreeBase = stringPtr(worktreeBase)
	th.ParentThreadID = stringPtr(parent)
	th.OpenCodeSessionID = stringPtr(ocSess)
	th.ACPSessionID = stringPtr(acpSess)
	th.CodexSessionID = stringPtr(codexSess)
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
	branch := nullText(p.WorktreeBranch)
	repo := nullText(p.WorktreeRepo)
	base := nullText(p.WorktreeBase)
	parent := nullText(p.ParentThreadID)

	if _, err := s.db.Exec(`INSERT INTO threads (
		id, title, cwd, worktree_branch, worktree_repo, worktree_base, parent_thread_id, active_provider, active_model,
		opencode_session_id, acp_session_id, opencode_synced_seq, acp_synced_seq,
		status, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, 0, 0, ?, ?, ?)`,
		id, title, cwd, branch, repo, base, parent,
		provider, model, status, now, now,
	); err != nil {
		return nil, fmt.Errorf("store: create thread: %w", err)
	}

	// Build the row we just wrote instead of reading it back. It mirrors
	// scanThread exactly: optional text goes through nullText then stringPtr
	// (stored verbatim when non-blank, nil otherwise), session ids are NULL,
	// synced seqs and codex columns take their zero defaults, resolved_at is
	// NULL, and a brand-new id cannot have children yet.
	return &Thread{
		ID:             id,
		Title:          title,
		CWD:            cwd,
		WorktreeBranch: textPtr(branch),
		WorktreeRepo:   textPtr(repo),
		WorktreeBase:   textPtr(base),
		ParentThreadID: textPtr(parent),
		ActiveProvider: provider,
		ActiveModel:    model,
		Status:         status,
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

// textPtr converts a nullText value to the pointer scanThread would produce.
func textPtr(v any) *string {
	s, ok := v.(string)
	if !ok || s == "" {
		return nil
	}
	return &s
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
	if !validProvider(provider) {
		return nil, fmt.Errorf("store: unknown provider %q", provider)
	}
	th, err := scanThread(s.db.QueryRow(
		threadSelect+` JOIN thread_sessions ts ON ts.thread_id = t.id
			WHERE ts.provider = ? AND ts.session_id = ?
			ORDER BY t.created_at ASC, t.id ASC LIMIT 1`, provider, sessionID))
	if err == nil {
		return &th, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: get thread by session %q: %w", sessionID, err)
	}
	sessionCol, _, ok := legacyProviderColumns(provider)
	if !ok {
		return nil, sql.ErrNoRows
	}
	th, err = scanThread(s.db.QueryRow(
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
	if p.WorktreeBase != nil {
		if strings.TrimSpace(*p.WorktreeBase) == "" {
			sets = append(sets, "worktree_base = NULL")
		} else {
			sets = append(sets, "worktree_base = ?")
			args = append(args, *p.WorktreeBase)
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

// GetProviderSession returns the cached session id and synced cursor for a
// provider on a thread. It falls back to the legacy threads columns for
// built-in providers when no thread_sessions row exists yet. A missing thread
// returns sql.ErrNoRows; an existing thread with no session returns "", 0, nil.
func (s *Store) GetProviderSession(threadID, provider string) (string, int, error) {
	if !validProvider(provider) {
		return "", 0, fmt.Errorf("store: unknown provider %q", provider)
	}
	return loadProviderSession(s.db, threadID, provider)
}

func loadProviderSession(q queryRower, threadID, provider string) (string, int, error) {
	var (
		sessionID sql.NullString
		syncedSeq int
	)
	err := q.QueryRow(`SELECT session_id, synced_seq FROM thread_sessions
		WHERE thread_id = ? AND provider = ?`, threadID, provider).Scan(&sessionID, &syncedSeq)
	if err == nil {
		if !sessionID.Valid || strings.TrimSpace(sessionID.String) == "" {
			return "", 0, nil
		}
		return sessionID.String, syncedSeq, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", 0, fmt.Errorf("store: get provider session: %w", err)
	}

	sessionCol, seqCol, ok := legacyProviderColumns(provider)
	if ok {
		err = q.QueryRow(`SELECT `+sessionCol+`, `+seqCol+` FROM threads WHERE id = ?`, threadID).Scan(&sessionID, &syncedSeq)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", 0, sql.ErrNoRows
			}
			return "", 0, fmt.Errorf("store: get provider session: %w", err)
		}
		if !sessionID.Valid || strings.TrimSpace(sessionID.String) == "" {
			return "", 0, nil
		}
		return sessionID.String, syncedSeq, nil
	}

	var exists int
	if err := q.QueryRow(`SELECT 1 FROM threads WHERE id = ?`, threadID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, sql.ErrNoRows
		}
		return "", 0, fmt.Errorf("store: get provider session: %w", err)
	}
	return "", 0, nil
}

// SetProviderSession stores (or clears, when sessionID is empty) the cached
// provider session id for a thread.
func (s *Store) SetProviderSession(threadID, provider, sessionID string) error {
	if !validProvider(provider) {
		return fmt.Errorf("store: unknown provider %q", provider)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: set provider session: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := requireThreadTx(tx, threadID); err != nil {
		return err
	}
	now := nowMillis()
	session := nullText(sessionID)
	if _, err := tx.Exec(`INSERT INTO thread_sessions (thread_id, provider, session_id, synced_seq, updated_at)
		VALUES (?, ?, ?, 0, ?)
		ON CONFLICT(thread_id, provider) DO UPDATE SET
			session_id = excluded.session_id,
			updated_at = excluded.updated_at`,
		threadID, provider, session, now); err != nil {
		return fmt.Errorf("store: set provider session: %w", err)
	}
	if sessionCol, _, ok := legacyProviderColumns(provider); ok {
		if _, err := tx.Exec(`UPDATE threads SET `+sessionCol+` = ?, updated_at = ? WHERE id = ?`,
			session, now, threadID); err != nil {
			return fmt.Errorf("store: set provider session: %w", err)
		}
	} else if _, err := tx.Exec(`UPDATE threads SET updated_at = ? WHERE id = ?`, now, threadID); err != nil {
		return fmt.Errorf("store: set provider session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: set provider session: %w", err)
	}
	return nil
}

// SetSyncedSeq records how far targetProvider has seen the transcript.
func (s *Store) SetSyncedSeq(threadID, provider string, seq int) error {
	if !validProvider(provider) {
		return fmt.Errorf("store: unknown provider %q", provider)
	}
	if seq < 0 {
		return fmt.Errorf("store: synced seq must be >= 0, got %d", seq)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: set synced seq: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := requireThreadTx(tx, threadID); err != nil {
		return err
	}
	now := nowMillis()
	if _, err := tx.Exec(`INSERT INTO thread_sessions (thread_id, provider, session_id, synced_seq, updated_at)
		VALUES (?, ?, NULL, ?, ?)
		ON CONFLICT(thread_id, provider) DO UPDATE SET
			synced_seq = excluded.synced_seq,
			updated_at = excluded.updated_at`,
		threadID, provider, seq, now); err != nil {
		return fmt.Errorf("store: set synced seq: %w", err)
	}
	if _, seqCol, ok := legacyProviderColumns(provider); ok {
		if _, err := tx.Exec(`UPDATE threads SET `+seqCol+` = ?, updated_at = ? WHERE id = ?`,
			seq, now, threadID); err != nil {
			return fmt.Errorf("store: set synced seq: %w", err)
		}
	} else if _, err := tx.Exec(`UPDATE threads SET updated_at = ? WHERE id = ?`, now, threadID); err != nil {
		return fmt.Errorf("store: set synced seq: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: set synced seq: %w", err)
	}
	return nil
}

func requireThreadTx(tx *sql.Tx, threadID string) error {
	var exists int
	if err := tx.QueryRow(`SELECT 1 FROM threads WHERE id = ?`, threadID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sql.ErrNoRows
		}
		return fmt.Errorf("store: verify thread %q: %w", threadID, err)
	}
	return nil
}

// ClearProviderSessions drops every cached session id for provider while
// keeping synced_seq values: BuildDeltaHandoff treats an empty session as
// synced_seq 0, so the next turn re-handoffs the transcript.
func (s *Store) ClearProviderSessions(provider string) error {
	if !validProvider(provider) {
		return fmt.Errorf("store: unknown provider %q", provider)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: clear %s sessions: %w", provider, err)
	}
	defer func() { _ = tx.Rollback() }()

	now := nowMillis()
	if _, err := tx.Exec(`UPDATE thread_sessions SET session_id = NULL, updated_at = ?
		WHERE provider = ? AND session_id IS NOT NULL`, now, provider); err != nil {
		return fmt.Errorf("store: clear %s sessions: %w", provider, err)
	}
	if sessionCol, _, ok := legacyProviderColumns(provider); ok {
		if _, err := tx.Exec(`UPDATE threads SET `+sessionCol+` = NULL, updated_at = ?
			WHERE `+sessionCol+` IS NOT NULL`, now); err != nil {
			return fmt.Errorf("store: clear %s sessions: %w", provider, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: clear %s sessions: %w", provider, err)
	}
	return nil
}

// ClearProviderSessionIDs drops provider's cached session ids that are in
// ids, keeping synced_seq like ClearProviderSessions. Threads already bound to
// a different (newer) session are left alone.
func (s *Store) ClearProviderSessionIDs(provider string, ids []string) error {
	if !validProvider(provider) {
		return fmt.Errorf("store: unknown provider %q", provider)
	}
	if len(ids) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: clear %s sessions: %w", provider, err)
	}
	defer func() { _ = tx.Rollback() }()

	now := nowMillis()
	args := make([]any, 0, len(ids)+2)
	args = append(args, now, provider)
	for _, id := range ids {
		args = append(args, id)
	}
	if _, err := tx.Exec(`UPDATE thread_sessions SET session_id = NULL, updated_at = ?
		WHERE provider = ? AND session_id IN (`+placeholders+`)`, args...); err != nil {
		return fmt.Errorf("store: clear %s sessions: %w", provider, err)
	}
	if sessionCol, _, ok := legacyProviderColumns(provider); ok {
		legacy := append([]any{now}, args[2:]...)
		if _, err := tx.Exec(`UPDATE threads SET `+sessionCol+` = NULL, updated_at = ?
			WHERE `+sessionCol+` IN (`+placeholders+`)`, legacy...); err != nil {
			return fmt.Errorf("store: clear %s sessions: %w", provider, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: clear %s sessions: %w", provider, err)
	}
	return nil
}

// ClearACPSessions drops every cached ACP session id (used by the idle reaper).
// Synced seq values are kept: BuildDeltaHandoff treats an empty session as
// synced_seq 0, so the next ACP turn re-handoffs the transcript.
func (s *Store) ClearACPSessions() error {
	return s.ClearProviderSessions(ProviderACP)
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
