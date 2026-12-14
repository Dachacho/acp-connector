package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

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

const MessagePageSize = 75

// MessagePage returns chronological messages strictly before the cursor.
// Zero starts at the newest message. Fetch one extra row to detect more.
func (s *Store) MessagePage(id string, before int) ([]Message, bool, error) {
	query := messageSelect + " WHERE m.thread_id = ?"
	args := []any{id}
	if before > 0 {
		query += " AND m.seq < ?"
		args = append(args, before)
	}
	rows, err := s.queryMessages(query+" ORDER BY m.seq DESC LIMIT ?", append(args, MessagePageSize+1)...)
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

func (s *Store) listMessages(query string, args ...any) ([]Message, error) {
	messages, err := s.queryMessages(query, args...)
	if err != nil {
		return nil, err
	}
	if err := s.hydrateAttachments(messages); err != nil {
		return nil, err
	}
	return messages, nil
}

func (s *Store) queryMessages(query string, args ...any) ([]Message, error) {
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
		filter := ""
		args := []any{threadID}
		if len(messages) <= MessagePageSize+1 {
			filter = " AND message_id IN (" + strings.Repeat("?,", len(messages)-1) + "?)"
			for _, m := range messages {
				args = append(args, m.ID)
			}
		}
		rows, err := s.db.Query(`SELECT id, thread_id, message_id, name, mime_type,
			size_bytes, rel_path, created_at
			FROM message_attachments WHERE thread_id = ?`+filter+` ORDER BY created_at ASC, id ASC`, args...)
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
