package store

import (
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkHistory(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "history.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	th, err := s.CreateThread(CreateThreadParams{CWD: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	_, err = s.db.Exec(`WITH RECURSIVE series(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM series WHERE n<10000)
 INSERT INTO messages(id,thread_id,seq,role,content,created_at) SELECT 'm'||n,?,n,'assistant',?,n FROM series`, th.ID, strings.Repeat("a", 1024))
	if err != nil {
		b.Fatal(err)
	}
	for _, name := range []string{"Full", "Page"} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if name == "Full" {
					_, err = s.ListMessages(th.ID)
				} else {
					_, _, err = s.MessagePage(th.ID, 0)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
