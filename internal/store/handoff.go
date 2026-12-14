package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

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
	return buildHandoffTx(tx, threadID, syncedSeq, 0, maxChars)
}

// BuildHistoryHandoff renders the transcript through upToSeq for a provider
// session that no longer exists. A vanished thread still needs the context it
// had already consumed; the caller's delta handoff covers everything after
// upToSeq, so the two blocks never overlap.
func (s *Store) BuildHistoryHandoff(threadID string, upToSeq, maxChars int) (string, error) {
	if strings.TrimSpace(threadID) == "" {
		return "", errors.New("store: thread id is required")
	}
	if maxChars <= 0 {
		maxChars = DefaultHandoffChars
	}

	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", fmt.Errorf("store: begin handoff: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRow(`SELECT 1 FROM threads WHERE id = ?`, threadID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", sql.ErrNoRows
		}
		return "", fmt.Errorf("store: load handoff thread: %w", err)
	}
	if upToSeq <= 0 {
		return "", nil
	}
	return buildHandoffTx(tx, threadID, 0, upToSeq, maxChars)
}

// buildHandoffTx reads newest-first within the inclusive upper bound and stops
// as soon as the rune budget is exhausted, so a long transcript is never fully
// loaded just to be truncated.
func buildHandoffTx(tx *sql.Tx, threadID string, afterSeq, upToSeq, maxChars int) (string, error) {
	overhead := utf8.RuneCountInString(handoffOpen) + utf8.RuneCountInString(handoffClose)
	budget := maxChars - overhead
	if budget <= 0 {
		return "", nil
	}

	query := messageSelect + ` WHERE m.thread_id = ? AND m.seq > ?`
	args := []any{threadID, afterSeq}
	if upToSeq > 0 {
		query += ` AND m.seq <= ?`
		args = append(args, upToSeq)
	}
	query += ` ORDER BY m.seq DESC`

	rows, err := tx.Query(query, args...)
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
