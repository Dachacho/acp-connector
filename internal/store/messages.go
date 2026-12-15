package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// --- messages -----------------------------------------------------------

// ErrNotUserMessage rejects edit/truncate operations aimed at an assistant,
// tool, or system row instead of a user prompt.
var ErrNotUserMessage = errors.New("store: message is not a user message")

const messageSelect = `SELECT m.id, m.thread_id, m.seq, m.role, m.provider, m.model, m.content, m.created_at
	FROM messages m`

// threadMessageSelect is the hot transcript projection for queries already
// scoped to one thread. It omits thread_id (the caller fills it from the
// argument) and returns the four known roles as small integers so scanning
// reuses the role constants instead of allocating a string per row. Any other
// stored role falls through as text.
const threadMessageSelect = `SELECT m.id, m.seq,
	CASE m.role WHEN 'user' THEN 1 WHEN 'assistant' THEN 2 WHEN 'tool_summary' THEN 3 WHEN 'system' THEN 4 ELSE m.role END,
	m.provider, m.model, m.content, m.created_at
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

	if p.QueueID != "" {
		result, err := tx.Exec(`DELETE FROM queued_prompts WHERE thread_id=? AND id=?`, p.ThreadID, p.QueueID)
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil {
			return nil, err
		} else if n != 1 {
			return nil, sql.ErrNoRows
		}
	}

	msg := &Message{
		ID:        newID("msg"),
		ThreadID:  p.ThreadID,
		Role:      p.Role,
		Provider:  strings.TrimSpace(p.Provider),
		Model:     strings.TrimSpace(p.Model),
		Content:   p.Content,
		CreatedAt: nowMillis(),
	}

	// Assign the next per-thread seq inside the INSERT itself: the MAX is an
	// O(log n) probe of the UNIQUE(thread_id, seq) index and the immediate
	// transaction already holds the write lock, so this saves a round trip
	// without opening a race.
	if err := tx.QueryRow(`INSERT INTO messages
		(id, thread_id, seq, role, provider, model, content, created_at)
		SELECT ?, ?, COALESCE(MAX(seq), 0) + 1, ?, ?, ?, ?, ?
		FROM messages WHERE thread_id = ?
		RETURNING seq`,
		msg.ID, msg.ThreadID, msg.Role, nullText(msg.Provider), nullText(msg.Model),
		msg.Content, msg.CreatedAt, msg.ThreadID,
	).Scan(&msg.Seq); err != nil {
		return nil, fmt.Errorf("store: append message: %w", err)
	}

	// Attachments belong to the message and are inserted in the same
	// transaction so a failed write can never leave an orphan row or a message
	// whose thumbnails are missing.
	if len(p.Attachments) > 0 {
		msg.Attachments = make([]Attachment, 0, len(p.Attachments))
	}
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
		if _, err := tx.Exec(`INSERT INTO message_attachments
			(id, thread_id, message_id, name, mime_type, size_bytes, rel_path, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			att.ID, att.ThreadID, att.MessageID, att.Name, att.MimeType,
			att.SizeBytes, att.RelPath, att.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("store: append attachment: %w", err)
		}
		msg.Attachments = append(msg.Attachments, att)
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
	messages, err := s.queryThreadMessages(threadID, 0,
		threadMessageSelect+` WHERE m.thread_id = ? ORDER BY m.seq ASC`, threadID)
	if err != nil {
		return nil, err
	}
	if err := s.hydrateAttachments(messages); err != nil {
		return nil, err
	}
	return messages, nil
}

// GetMessage returns one message scoped to its thread, with attachments
// hydrated. A missing message or a message from another thread returns
// sql.ErrNoRows.
func (s *Store) GetMessage(threadID, messageID string) (*Message, error) {
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(messageID) == "" {
		return nil, sql.ErrNoRows
	}
	msg, err := scanMessage(s.db.QueryRow(messageSelect+` WHERE m.thread_id = ? AND m.id = ?`, threadID, messageID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("store: get message %q: %w", messageID, err)
	}
	messages := []Message{msg}
	if err := s.hydrateAttachments(messages); err != nil {
		return nil, err
	}
	return &messages[0], nil
}

var ErrNotLatestUser = errors.New("only the latest user message can be edited")

func (s *Store) CheckLatestUser(threadID, messageID string) error {
	return checkLatestUser(s.db, threadID, messageID)
}

func checkLatestUser(q interface{ QueryRow(string, ...any) *sql.Row }, threadID, messageID string) error {
	var latest string
	err := q.QueryRow(`SELECT id FROM messages WHERE thread_id = ? AND role = ? ORDER BY seq DESC LIMIT 1`, threadID, RoleUser).Scan(&latest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if latest != messageID {
		return ErrNotLatestUser
	}
	return nil
}

// TruncateMessagesFrom deletes the latest user message and every later row in
// one transaction, returning the attachments that belonged to the deleted
// range and the subset attached to the target message (so callers can choose
// to preserve the original prompt's images). It also clears every cached
// provider session and synced cursor on the thread, forcing the next turn to
// create a fresh provider session seeded from the surviving transcript.
func (s *Store) TruncateMessagesFrom(threadID, messageID string) (deletedAttachments []Attachment, keptAttachments []Attachment, err error) {
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(messageID) == "" {
		return nil, nil, sql.ErrNoRows
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, fmt.Errorf("store: truncate messages: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := requireThreadTx(tx, threadID); err != nil {
		return nil, nil, err
	}

	var (
		seq  int
		role string
	)
	if err := tx.QueryRow(`SELECT seq, role FROM messages WHERE id = ? AND thread_id = ?`,
		messageID, threadID).Scan(&seq, &role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, sql.ErrNoRows
		}
		return nil, nil, fmt.Errorf("store: load target message: %w", err)
	}
	if role != RoleUser {
		return nil, nil, ErrNotUserMessage
	}

	if err := checkLatestUser(tx, threadID, messageID); err != nil {
		return nil, nil, err
	}

	rows, err := tx.Query(`SELECT a.id, a.thread_id, a.message_id, a.name, a.mime_type,
			a.size_bytes, a.rel_path, a.created_at
		FROM message_attachments a
		JOIN messages m ON m.id = a.message_id
		WHERE a.thread_id = ? AND m.thread_id = ? AND m.seq >= ?
		ORDER BY m.seq ASC, a.created_at ASC, a.id ASC`, threadID, threadID, seq)
	if err != nil {
		return nil, nil, fmt.Errorf("store: load truncated attachments: %w", err)
	}
	deletedAttachments = make([]Attachment, 0)
	keptAttachments = make([]Attachment, 0)
	for rows.Next() {
		att, err := scanAttachment(rows)
		if err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("store: scan truncated attachment: %w", err)
		}
		deletedAttachments = append(deletedAttachments, att)
		if att.MessageID == messageID {
			keptAttachments = append(keptAttachments, att)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, fmt.Errorf("store: iterate truncated attachments: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("store: close truncated attachments: %w", err)
	}

	if _, err := tx.Exec(`DELETE FROM messages WHERE thread_id = ? AND seq >= ?`, threadID, seq); err != nil {
		return nil, nil, fmt.Errorf("store: delete messages: %w", err)
	}

	now := nowMillis()
	if _, err := tx.Exec(`UPDATE thread_sessions
		SET session_id = NULL, synced_seq = 0, updated_at = ?
		WHERE thread_id = ?`, now, threadID); err != nil {
		return nil, nil, fmt.Errorf("store: clear provider sessions: %w", err)
	}
	if _, err := tx.Exec(`UPDATE threads SET
		opencode_session_id = NULL,
		acp_session_id = NULL,
		codex_session_id = NULL,
		opencode_synced_seq = 0,
		acp_synced_seq = 0,
		codex_synced_seq = 0,
		updated_at = ?
		WHERE id = ?`, now, threadID); err != nil {
		return nil, nil, fmt.Errorf("store: reset thread sessions: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("store: truncate messages: %w", err)
	}
	return deletedAttachments, keptAttachments, nil
}

const MessagePageSize = 75

// MessagePage returns chronological messages strictly before the cursor.
// Zero starts at the newest message. Fetch one extra row to detect more.
func (s *Store) MessagePage(id string, before int) ([]Message, bool, error) {
	var (
		rows []Message
		err  error
	)
	if before > 0 {
		rows, err = s.queryThreadMessages(id, MessagePageSize+1, threadMessageSelect+
			` WHERE m.thread_id = ? AND m.seq < ? ORDER BY m.seq DESC LIMIT ?`, id, before, MessagePageSize+1)
	} else {
		rows, err = s.queryThreadMessages(id, MessagePageSize+1, threadMessageSelect+
			` WHERE m.thread_id = ? ORDER BY m.seq DESC LIMIT ?`, id, MessagePageSize+1)
	}
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > MessagePageSize
	if more {
		rows[MessagePageSize] = Message{}
		rows = rows[:MessagePageSize]
	}
	if err := s.hydrateAttachments(rows); err != nil {
		return nil, false, err
	}
	slices.Reverse(rows)
	return rows, more, nil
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

// queryThreadMessages runs a threadMessageSelect query scoped to threadID.
// capHint pre-sizes the result when the caller knows the row bound.
func (s *Store) queryThreadMessages(threadID string, capHint int, query string, args ...any) ([]Message, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list messages: %w", err)
	}

	messages := make([]Message, 0, capHint)
	var (
		role     any
		provider sql.NullString
		model    sql.NullString
	)
	for rows.Next() {
		messages = append(messages, Message{ThreadID: threadID})
		msg := &messages[len(messages)-1]
		if err := rows.Scan(&msg.ID, &msg.Seq, &role, &provider, &model,
			&msg.Content, &msg.CreatedAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("store: scan message: %w", err)
		}
		msg.Role = roleFromColumn(role)
		if provider.Valid {
			msg.Provider = provider.String
		}
		if model.Valid {
			msg.Model = model.String
		}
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
	return messages, nil
}

// roleFromColumn decodes threadMessageSelect's role column.
func roleFromColumn(v any) string {
	switch r := v.(type) {
	case int64:
		switch r {
		case 1:
			return RoleUser
		case 2:
			return RoleAssistant
		case 3:
			return RoleToolSummary
		case 4:
			return RoleSystem
		}
		return fmt.Sprint(r)
	case string:
		return r
	case []byte:
		return string(r)
	case nil:
		return ""
	default:
		return fmt.Sprint(r)
	}
}

// hydrateAttachments loads message attachments with one query per thread and
// attaches each row to its message, avoiding an N+1 lookup per message. Rows for
// messages outside the slice (a filtered handoff window) are ignored.
//
// Most transcripts carry no attachments, so the message index is built lazily
// on the first attachment row rather than up front.
func (s *Store) hydrateAttachments(messages []Message) error {
	if len(messages) == 0 {
		return nil
	}
	// Nearly every call is scoped to a single thread; only allocate a set
	// when the slice really spans several.
	threadIDs := []string{messages[0].ThreadID}
	var seen map[string]struct{}
	for i := 1; i < len(messages); i++ {
		tid := messages[i].ThreadID
		if seen == nil {
			if tid == threadIDs[0] {
				continue
			}
			seen = map[string]struct{}{threadIDs[0]: {}}
		}
		if _, ok := seen[tid]; !ok {
			seen[tid] = struct{}{}
			threadIDs = append(threadIDs, tid)
		}
	}

	filtered := len(messages) <= MessagePageSize+1
	query := attachmentSelect + ` WHERE thread_id = ? ORDER BY created_at ASC, id ASC`
	if filtered {
		query = attachmentSelect + ` WHERE thread_id = ? AND message_id IN (` +
			strings.Repeat("?,", len(messages)-1) + `?) ORDER BY created_at ASC, id ASC`
	}
	var args []any
	if filtered {
		args = make([]any, 1, len(messages)+1)
		for i := range messages {
			args = append(args, messages[i].ID)
		}
	} else {
		args = make([]any, 1)
	}

	var index map[string]int
	for _, threadID := range threadIDs {
		args[0] = threadID
		rows, err := s.db.Query(query, args...)
		if err != nil {
			return fmt.Errorf("store: list attachments: %w", err)
		}
		for rows.Next() {
			att, err := scanAttachment(rows)
			if err != nil {
				_ = rows.Close()
				return fmt.Errorf("store: scan attachment: %w", err)
			}
			if index == nil {
				index = make(map[string]int, len(messages))
				for i := range messages {
					index[messages[i].ID] = i
				}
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
