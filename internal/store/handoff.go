package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// --- delta handoff ------------------------------------------------------

const (
	handoffOpen      = "<context_handoff>\n"
	handoffClose     = "</context_handoff>\n"
	handoffTruncated = "[...earlier context truncated]\n"
)

var (
	// handoffOverhead accounts for the wrapper plus the newline that always
	// separates the body from the closing tag.
	handoffOverhead  = utf8.RuneCountInString(handoffOpen) + utf8.RuneCountInString(handoffClose) + 1
	handoffMarkerLen = utf8.RuneCountInString(handoffTruncated)
)

// HandoffReport describes the <context_handoff> block a provider would
// receive on its next turn. Text is exactly what is prepended to the prompt.
type HandoffReport struct {
	Text string `json:"text"`
	// Mode is "fresh" when the provider has no live session and receives the
	// whole transcript, or "delta" when it only receives what it has not seen.
	Mode string `json:"mode"`
	// Total counts the messages the provider has not seen yet.
	Total int `json:"total"`
	// Included counts messages rendered in Text (fully or clipped).
	Included int `json:"included"`
	// Dropped counts unseen messages left out to fit the budget.
	Dropped int `json:"dropped"`
	// AnchorPinned reports that the first unseen user message was kept at the
	// top even though messages after it were dropped.
	AnchorPinned bool `json:"anchorPinned"`
	Chars        int  `json:"chars"`
	ApproxTokens int  `json:"approxTokens"`
}

// handoffAnchorMaxChars caps the pinned first user message so it cannot crowd
// out the newest context.
const handoffAnchorMaxChars = 2000

// BuildDeltaHandoff renders the messages targetProvider has not seen yet.
//
// The cursor is targetProvider's synced_seq, except that an empty session id
// (first use or after the idle reaper cleared it) forces a full handoff from
// seq 0. No new messages yields "". Messages are read newest-first and stop as
// soon as the rune budget is exhausted, so a long transcript can never be
// loaded into memory just to be truncated. When older messages do not fit they
// are dropped and marked, except the first unseen user message (usually the
// original task), which stays pinned at the top.
func (s *Store) BuildDeltaHandoff(threadID, targetProvider string, maxChars int) (string, error) {
	report, err := s.PreviewDeltaHandoff(threadID, targetProvider, maxChars)
	return report.Text, err
}

// PreviewDeltaHandoff returns the handoff BuildDeltaHandoff would render plus
// statistics about what was kept and dropped. It has no side effects.
func (s *Store) PreviewDeltaHandoff(threadID, targetProvider string, maxChars int) (HandoffReport, error) {
	if strings.TrimSpace(threadID) == "" {
		return HandoffReport{}, errors.New("store: thread id is required")
	}
	if !validProvider(targetProvider) {
		return HandoffReport{}, fmt.Errorf("store: unknown provider %q", targetProvider)
	}
	if maxChars <= 0 {
		maxChars = DefaultHandoffChars
	}

	// One read transaction keeps the cursor and the messages on the same
	// snapshot even if another connection appends while the handoff is built.
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return HandoffReport{}, fmt.Errorf("store: begin handoff: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	sessionID, syncedSeq, err := loadProviderSession(tx, threadID, targetProvider)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return HandoffReport{}, sql.ErrNoRows
		}
		return HandoffReport{}, fmt.Errorf("store: load handoff cursor: %w", err)
	}
	mode := "delta"
	if strings.TrimSpace(sessionID) == "" {
		syncedSeq = 0
		mode = "fresh"
	}
	report, err := buildHandoffTx(tx, threadID, syncedSeq, 0, maxChars)
	report.Mode = mode
	return report, err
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
	report, err := buildHandoffTx(tx, threadID, 0, upToSeq, maxChars)
	return report.Text, err
}

type handoffEntry struct {
	seq  int
	text string
}

// buildHandoffTx reads newest-first within (afterSeq, upToSeq] and stops as
// soon as the rune budget is exhausted, so a long transcript is never fully
// loaded just to be truncated. upToSeq <= 0 means no upper bound.
func buildHandoffTx(tx *sql.Tx, threadID string, afterSeq, upToSeq, maxChars int) (HandoffReport, error) {
	var report HandoffReport
	budget := maxChars - handoffOverhead

	where := ` WHERE thread_id = ? AND seq > ?`
	args := []any{threadID, afterSeq}
	if upToSeq > 0 {
		where += ` AND seq <= ?`
		args = append(args, upToSeq)
	}

	if err := tx.QueryRow(`SELECT COUNT(*) FROM messages`+where, args...).Scan(&report.Total); err != nil {
		return report, fmt.Errorf("store: count handoff messages: %w", err)
	}
	if report.Total == 0 || budget <= 0 {
		report.Dropped = report.Total
		return report, nil
	}

	rows, err := tx.Query(`SELECT seq, role, content FROM messages`+where+` ORDER BY seq DESC`, args...)
	if err != nil {
		return report, fmt.Errorf("store: list handoff messages: %w", err)
	}
	// entries is newest-first while reading; it is reversed before rendering.
	entries := make([]handoffEntry, 0, 16)
	used := 0
	truncated := false
	var newest handoffEntry
	for rows.Next() {
		var (
			seq           int
			role, content string
		)
		if err := rows.Scan(&seq, &role, &content); err != nil {
			rows.Close()
			return report, fmt.Errorf("store: scan handoff message: %w", err)
		}
		entry := handoffEntry{seq: seq, text: renderHandoffEntry(role, content)}
		if newest.text == "" {
			newest = entry
		}
		cost := utf8.RuneCountInString(entry.text)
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
		rows.Close()
		return report, fmt.Errorf("store: iterate handoff messages: %w", err)
	}
	rows.Close()
	if len(entries) == 0 {
		// Even the newest message is larger than the budget.
		entries = append(entries, newest)
	}
	slices.Reverse(entries)

	// The first unseen user message is usually the task itself. When it would
	// be dropped, pin it (clipped) above the truncation marker.
	var anchor *handoffEntry
	if truncated {
		var (
			seq     int
			content string
		)
		err := tx.QueryRow(`SELECT seq, content FROM messages`+where+` AND role = ? ORDER BY seq ASC LIMIT 1`,
			append(args, RoleUser)...).Scan(&seq, &content)
		switch {
		case err == nil:
			if seq < entries[0].seq && seq != newest.seq {
				anchor = &handoffEntry{seq: seq, text: renderHandoffEntry(RoleUser, content)}
			}
		case !errors.Is(err, sql.ErrNoRows):
			return report, fmt.Errorf("store: load handoff anchor: %w", err)
		}
	}

	report.Text, report.Included, report.AnchorPinned = renderHandoffEntries(entries, anchor, maxChars, truncated)
	report.Dropped = report.Total - report.Included
	report.Chars = utf8.RuneCountInString(report.Text)
	report.ApproxTokens = (report.Chars + 3) / 4
	return report, nil
}

// renderHandoffEntries renders chronological entries within maxChars runes and
// reports how many messages it kept and whether the anchor was pinned. It
// never exceeds the budget: the newest entry is clipped on a rune boundary
// when the truncation marker and earlier entries do not fit.
func renderHandoffEntries(entries []handoffEntry, anchor *handoffEntry, maxChars int, truncated bool) (string, int, bool) {
	if len(entries) == 0 || maxChars <= handoffOverhead {
		return "", 0, false
	}

	budget := maxChars - handoffOverhead
	marker := ""
	markerLen := 0
	if truncated {
		// At very small budgets the marker itself does not fit; drop it rather
		// than exceed the caller's cap or split a rune.
		if budget > handoffMarkerLen {
			marker = handoffTruncated
			markerLen = handoffMarkerLen
		}
	}

	bodyBudget := budget - markerLen
	if bodyBudget <= 0 {
		return handoffOpen + marker + handoffClose, 0, false
	}

	// The anchor gets at most a quarter of the body budget so the newest
	// context always dominates; at tiny budgets it is skipped entirely.
	pinned := ""
	if anchor != nil {
		limit := min(bodyBudget/4, handoffAnchorMaxChars)
		if limit >= 16 {
			pinned = clipRunes(anchor.text, limit)
			bodyBudget -= utf8.RuneCountInString(pinned) + 1 // newline before marker
		}
	}

	body, kept := fitNewestEntries(entries, bodyBudget)
	if strings.TrimSpace(body) == "" {
		// Even the newest entry does not fit: keep its start.
		body = takeRunes(entries[len(entries)-1].text, bodyBudget)
		kept = 1
	}

	body = strings.TrimRight(body, "\n")
	if body == "" {
		return handoffOpen + marker + handoffClose, 0, false
	}
	if pinned != "" {
		return handoffOpen + pinned + "\n" + marker + body + "\n" + handoffClose, kept + 1, true
	}
	return handoffOpen + marker + body + "\n" + handoffClose, kept, false
}

func renderHandoffEntry(role, content string) string {
	if role == "" {
		role = "message"
	}
	if role == RoleSystem {
		if card, ok := subagentCardText(content); ok {
			return card
		}
	}
	return "[" + role + "] " + content
}

// subagentCardText renders a persisted delegated-task card as one readable
// line instead of handing the model its raw UI JSON.
func subagentCardText(content string) (string, bool) {
	if !strings.HasPrefix(content, `{"kind":"subagent"`) {
		return "", false
	}
	var card struct {
		TaskID  string `json:"taskId"`
		Title   string `json:"title"`
		Status  string `json:"status"`
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(content), &card); err != nil {
		return "", false
	}
	text := fmt.Sprintf("[subagent] %s (%s): %s", card.Title, card.TaskID, card.Status)
	if summary := strings.TrimSpace(card.Summary); summary != "" && card.Status != "running" {
		text += "\n" + summary
	}
	return text, true
}

// fitNewestEntries keeps as many of the newest entries as fit in budget and
// reports how many it kept.
func fitNewestEntries(entries []handoffEntry, budget int) (string, int) {
	if budget <= 0 {
		return "", 0
	}

	kept := make([]string, 0, len(entries))
	used := 0
	for i := len(entries) - 1; i >= 0; i-- {
		cost := utf8.RuneCountInString(entries[i].text)
		if len(kept) > 0 {
			cost++ // newline separator
		}
		if used+cost > budget {
			break
		}
		kept = append(kept, entries[i].text)
		used += cost
	}

	slices.Reverse(kept)
	return strings.Join(kept, "\n"), len(kept)
}

// clipRunes returns s when it fits in n runes, otherwise its first n-1 runes
// followed by an ellipsis.
func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return takeRunes(s, n-1) + "…"
}

func takeRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}
