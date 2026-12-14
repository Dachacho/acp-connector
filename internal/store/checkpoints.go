package store

import "encoding/json"

// Checkpoint metadata and the in-progress restore marker share one atomic row.
func (s *Store) PutCheckpoint(root, thread string, record any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO checkpoints(root,thread_id,record) VALUES(?,?,?)
		ON CONFLICT(root) DO UPDATE SET thread_id=excluded.thread_id,record=excluded.record`, root, thread, data)
	return err
}

func (s *Store) Checkpoint(root string, record any) error {
	var b []byte
	if err := s.db.QueryRow("SELECT record FROM checkpoints WHERE root=?", root).Scan(&b); err != nil {
		return err
	}
	return json.Unmarshal(b, record)
}

func (s *Store) CheckpointForThread(thread string, record any) (string, error) {
	var root string
	var b []byte
	if err := s.db.QueryRow("SELECT root,record FROM checkpoints WHERE thread_id=? ORDER BY rowid DESC LIMIT 1", thread).Scan(&root, &b); err != nil {
		return "", err
	}
	return root, json.Unmarshal(b, record)
}
