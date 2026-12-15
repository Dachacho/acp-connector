package store

import "encoding/json"

// QueueAttachment keeps the private path in SQLite, outside the public JSON.
type QueueAttachment struct {
	ID, Name, MimeType, RelPath string
}

type QueuedPrompt struct {
	ID, Content, Provider, Model string
	CreatedAt                    int64
	Attachments                  []QueueAttachment
	// ModelMentions is the opaque JSON of the prompt's @model mappings; the
	// HTTP layer owns its shape. Empty means none.
	ModelMentions string
}

func (s *Store) ListQueue(threadID string) ([]QueuedPrompt, error) {
	rows, err := s.db.Query(`SELECT id, content, provider, model, created_at, attachments, model_mentions
		FROM queued_prompts WHERE thread_id=? ORDER BY position`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []QueuedPrompt
	for rows.Next() {
		var item QueuedPrompt
		var data []byte
		if err := rows.Scan(&item.ID, &item.Content, &item.Provider, &item.Model, &item.CreatedAt, &data, &item.ModelMentions); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &item.Attachments); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) Enqueue(threadID string, item QueuedPrompt) error {
	data, err := json.Marshal(item.Attachments)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO queued_prompts(thread_id,id,position,content,provider,model,created_at,attachments,model_mentions)
		VALUES(?,?,(SELECT COALESCE(MAX(position),0)+1 FROM queued_prompts WHERE thread_id=?),?,?,?,?,?,?)`,
		threadID, item.ID, threadID, item.Content, item.Provider, item.Model, item.CreatedAt, data, item.ModelMentions)
	return err
}

func (s *Store) EditQueued(threadID, id, content, provider, model string) error {
	_, err := s.db.Exec(`UPDATE queued_prompts SET content=?, provider=?, model=? WHERE thread_id=? AND id=?`,
		content, provider, model, threadID, id)
	return err
}

func (s *Store) RemoveQueued(threadID, id string) error {
	_, err := s.db.Exec(`DELETE FROM queued_prompts WHERE thread_id=? AND id=?`, threadID, id)
	return err
}

func (s *Store) ClearQueue(threadID string) error {
	_, err := s.db.Exec(`DELETE FROM queued_prompts WHERE thread_id=?`, threadID)
	return err
}

// ReorderQueue applies a validated permutation in one transaction.
func (s *Store) ReorderQueue(threadID string, ids []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, id := range ids {
		if _, err := tx.Exec(`UPDATE queued_prompts SET position=? WHERE thread_id=? AND id=?`, i, threadID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
