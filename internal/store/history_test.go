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

func BenchmarkListThreads(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "threads.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	// 200 top-level threads, each with 5 delegated children.
	_, err = s.db.Exec(`WITH RECURSIVE series(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM series WHERE n<200)
 INSERT INTO threads(id,title,cwd,active_provider,active_model,status,created_at,updated_at)
 SELECT 't'||n,'Thread '||n,'/tmp','opencode','default','idle',n,n FROM series`)
	if err != nil {
		b.Fatal(err)
	}
	_, err = s.db.Exec(`WITH RECURSIVE series(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM series WHERE n<1000)
 INSERT INTO threads(id,title,cwd,parent_thread_id,active_provider,active_model,status,created_at,updated_at)
 SELECT 'c'||n,'Child '||n,'/tmp','t'||((n-1)/5+1),'opencode','default','idle',n,n FROM series`)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		threads, err := s.ListThreads()
		if err != nil {
			b.Fatal(err)
		}
		if len(threads) != 200 || threads[0].ChildCount != 5 {
			b.Fatalf("threads = %d, childCount = %d", len(threads), threads[0].ChildCount)
		}
	}
}

func BenchmarkAppendMessage(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "append.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	th, err := s.CreateThread(CreateThreadParams{CWD: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	content := strings.Repeat("a", 1024)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.AppendMessage(AppendMessageParams{
			ThreadID: th.ID, Role: RoleAssistant, Provider: ProviderOpenCode, Model: "m", Content: content,
		}); err != nil {
			b.Fatal(err)
		}
	}
}
