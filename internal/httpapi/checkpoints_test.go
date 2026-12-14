package httpapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

func writeCheckpointFile(t *testing.T, repo, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(value), 0644); err != nil {
		t.Fatal(err)
	}
}

func checkFile(t *testing.T, repo, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(repo, name))
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v, want %q", name, got, err, want)
	}
}

func checkpointThread(t *testing.T, e *testEnv, repo string) store.Thread {
	return e.createThread(t, map[string]any{"cwd": repo, "provider": "opencode"})
}

func checkpointSend(t *testing.T, e *testEnv, th store.Thread) checkpointRecord {
	t.Helper()
	_, _, err := e.server.launchTurn(t.Context(), &th, th.ActiveProvider, th.ActiveModel, "change files", nil)
	if err != nil {
		t.Fatal(err)
	}
	e.server.mu.Lock()
	turn := e.server.turns[th.ID]
	e.server.mu.Unlock()
	if turn != nil && !turn.waitReleased(10*time.Second) {
		t.Fatal("turn timeout")
	}
	var c checkpointRecord
	if _, err = e.store.CheckpointForThread(th.ID, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func restoreStatus(t *testing.T, e *testEnv, thread, id string, want int) {
	t.Helper()
	resp := e.do(t, "POST", "/api/threads/"+thread+"/revert", map[string]string{"id": id}, "")
	got := decodeResponse[map[string]any](t, resp)
	if resp.StatusCode != want {
		t.Fatalf("restore %d: %v, want %d", resp.StatusCode, got, want)
	}
}

func TestCheckpointRevert(t *testing.T) {
	repo := newTestGitRepo(t)
	e := newTestEnv(t, "")
	th := checkpointThread(t, e, repo)
	write := func(name, value string) { writeCheckpointFile(t, repo, name, value) }
	write("README.md", "staged")
	gitInDir(t, repo, "add", "README.md")
	write("README.md", "unstaged")
	write("notes", "user")
	write("deleted", "binary\x00")
	write(".env", "local")
	write(".gitignore", "ignored\n")
	write("ignored", "local")
	e.opencode.setSend(func(context.Context, provider.SendParams, func(provider.StreamEvent)) (string, string, []string, error) {
		for _, name := range []string{"README.md", "notes", "new", ".env", "ignored"} {
			if err := os.WriteFile(filepath.Join(repo, name), []byte("agent"), 0755); err != nil {
				return "", "", nil, err
			}
		}
		return "", "done", nil, os.Remove(filepath.Join(repo, "deleted"))
	})
	c := checkpointSend(t, e, th)
	if len(c.Changes) != 4 {
		t.Fatalf("checkpoint: %+v", c)
	}
	write("notes", "newer")
	restoreStatus(t, e, th.ID, c.ID, 409)
	checkFile(t, repo, "README.md", "agent")
	checkFile(t, repo, "notes", "newer")
	write("notes", "agent")
	write("later", "unrelated")
	restoreStatus(t, e, th.ID, c.ID, 200)
	restoreStatus(t, e, th.ID, c.ID, 409)
	if got := gitInDir(t, repo, "show", ":README.md"); got != "staged" {
		t.Fatalf("index changed: %q", got)
	}
	for name, want := range map[string]string{"README.md": "unstaged", "notes": "user", "deleted": "binary\x00", "later": "unrelated", ".env": "agent", "ignored": "agent"} {
		checkFile(t, repo, name, want)
	}
	if _, err := os.Stat(filepath.Join(repo, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("new file was not removed")
	}
	var undo checkpointRecord
	if _, err := e.store.CheckpointForThread(th.ID, &undo); err != nil || !undo.Undo {
		t.Fatalf("undo: %+v %v", undo, err)
	}
	restoreStatus(t, e, th.ID, undo.ID, 200)
	checkFile(t, repo, "new", "agent")
	checkFile(t, repo, "README.md", "agent")
	msgs, err := e.store.ListMessages(th.ID)
	if err != nil || msgs[len(msgs)-1].Role != store.RoleSystem {
		t.Fatal("missing context note")
	}
}

func TestCheckpointSafety(t *testing.T) {
	for _, test := range []string{"branch", "index", "symlink", "overlapping", "active", "cancelled", "failed", "resume", "damaged backup", "ignored becomes visible"} {
		t.Run(test, func(t *testing.T) {
			repo := newTestGitRepo(t)
			e := newTestEnv(t, "")
			th := checkpointThread(t, e, repo)
			other := checkpointThread(t, e, repo)
			if test == "ignored becomes visible" {
				writeCheckpointFile(t, repo, ".gitignore", "local\n")
				writeCheckpointFile(t, repo, "local", "mine")
			}
			e.opencode.setSend(func(context.Context, provider.SendParams, func(provider.StreamEvent)) (string, string, []string, error) {
				if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("agent"), 0644); err != nil {
					return "", "", nil, err
				}
				switch test {
				case "cancelled":
					return "", "", nil, context.Canceled
				case "failed":
					return "", "", nil, errors.New("test")
				case "ignored becomes visible":
					return "", "", nil, os.Remove(filepath.Join(repo, ".gitignore"))
				}
				return "", "", nil, nil
			})
			if test == "overlapping" {
				release := e.server.watchWorkspace(repo)
				defer release()
				_, _, _, err := e.server.sendWithCheckpoint(t.Context(), e.opencode, provider.SendParams{CWD: repo, ThreadID: th.ID}, nil, 1)
				if err != nil {
					t.Fatal(err)
				}
				var c checkpointRecord
				if _, err = e.store.CheckpointForThread(th.ID, &c); err == nil && len(c.Changes) > 0 {
					t.Fatal("overlap can revert")
				}
				return
			}
			c := checkpointSend(t, e, th)
			if len(c.Changes) == 0 {
				t.Fatalf("missing checkpoint: %+v", c)
			}
			path := filepath.Join(repo, "README.md")
			switch test {
			case "branch":
				gitInDir(t, repo, "switch", "-c", "other")
			case "index":
				gitInDir(t, repo, "add", "README.md")
			case "symlink":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				writeCheckpointFile(t, repo, "target", "agent")
				if err := os.Symlink("target", path); err != nil {
					t.Fatal(err)
				}
			case "active":
				_, turn, err := e.server.beginTurn(other.ID, "opencode", "model")
				if err != nil {
					t.Fatal(err)
				}
				defer e.server.endTurn(other.ID, turn)
			case "damaged backup":
				ws, err := e.server.workspace(repo)
				if err != nil {
					t.Fatal(err)
				}
				writeCheckpointFile(t, ws.Dir, c.Changes[0].Before.Hash, "corrupted")
			default:
				if test == "resume" {
					root, err := e.store.CheckpointForThread(th.ID, &c)
					if err != nil {
						t.Fatal(err)
					}
					c.Pending = true
					if err = e.store.PutCheckpoint(root, th.ID, c); err != nil {
						t.Fatal(err)
					}
					writeCheckpointFile(t, repo, "README.md", "# test\n")
				}
				restoreStatus(t, e, th.ID, c.ID, 200)
				checkFile(t, repo, "README.md", "# test\n")
				if strings.HasPrefix(test, "ignored") {
					checkFile(t, repo, "local", "mine")
				}
				return
			}
			restoreStatus(t, e, th.ID, c.ID, 409)
			checkFile(t, repo, "README.md", "agent")
		})
	}
}

func TestConcurrentTurnsInvalidateCheckpoint(t *testing.T) {
	repo := newTestGitRepo(t)
	e := newTestEnv(t, "")
	a, b := checkpointThread(t, e, repo), checkpointThread(t, e, repo)
	started, release := make(chan struct{}), make(chan struct{})
	e.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		if p.ThreadID == a.ID {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return "", "", nil, ctx.Err()
			}
		}
		return "", "", nil, os.WriteFile(filepath.Join(repo, "README.md"), []byte(p.ThreadID), 0644)
	})
	_, _, err := e.server.launchTurn(t.Context(), &a, a.ActiveProvider, a.ActiveModel, "first", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitStarted(t, started, "first turn")
	e.server.mu.Lock()
	turn := e.server.turns[a.ID]
	e.server.mu.Unlock()
	second := checkpointSend(t, e, b)
	close(release)
	if !turn.waitReleased(10 * time.Second) {
		t.Fatal("first turn timeout")
	}
	var first checkpointRecord
	if _, err := e.store.CheckpointForThread(a.ID, &first); err != nil {
		t.Fatal(err)
	}
	for _, c := range []checkpointRecord{first, second} {
		if !strings.Contains(c.Notice, "overlapping") || len(c.Changes) > 0 {
			t.Fatalf("overlapping turn has checkpoint: %+v", c)
		}
	}
}

func TestCheckpointExpirationAndCleanup(t *testing.T) {
	repo := newTestGitRepo(t)
	e := newTestEnv(t, "")
	a, b := checkpointThread(t, e, repo), checkpointThread(t, e, repo)
	e.opencode.setSend(func(ctx context.Context, p provider.SendParams, _ func(provider.StreamEvent)) (string, string, []string, error) {
		return "", "", nil, os.WriteFile(filepath.Join(repo, "README.md"), []byte(p.ThreadID), 0644)
	})
	first := checkpointSend(t, e, a)
	second := checkpointSend(t, e, b)
	restoreStatus(t, e, a.ID, first.ID, 409)
	ws, err := e.server.workspace(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, th := range []store.Thread{a, b} {
		resp := e.do(t, "DELETE", "/api/threads/"+th.ID, nil, "")
		resp.Body.Close()
		if resp.StatusCode != 204 {
			t.Fatalf("delete status %d", resp.StatusCode)
		}
		if th.ID == a.ID {
			restoreStatus(t, e, b.ID, second.ID, 200)
			checkFile(t, repo, "README.md", a.ID)
		}
	}
	if _, err := os.Stat(ws.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan checkpoint: %v", err)
	}
}
