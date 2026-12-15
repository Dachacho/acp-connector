package httpapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (e *testEnv) gitRequest(t *testing.T, id, action string, body any, want int) map[string]any {
	t.Helper()
	method := "POST"
	if action == "status" {
		method = "GET"
	}
	resp := e.do(t, method, "/api/threads/"+id+"/git/"+action, body, "")
	out := decodeResponse[map[string]any](t, resp)
	if resp.StatusCode != want {
		t.Fatalf("%s: got %d want %d: %v", action, resp.StatusCode, want, out)
	}
	return out
}

func writeGitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestGitActions(t *testing.T) {
	repo := newTestGitRepo(t)
	remote := t.TempDir()
	gitInDir(t, remote, "init", "--bare")
	gitInDir(t, repo, "remote", "add", "origin", remote)
	gitInDir(t, repo, "checkout", "-b", "topic")
	bin := t.TempDir()
	writeGitFile(t, bin, "gh", `#!/bin/sh
case "$*" in
"pr view --json url -q .url") ;;
"pr create --title feat: add new --body details --base main") echo created ;;
*) exit 1 ;;
esac
echo https://example.org/pull/1
`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	env := newTestEnv(t, "")
	id := env.createThread(t, map[string]any{"cwd": repo}).ID
	env.gitRequest(t, id, "merge", map[string]any{}, 400)
	env.gitRequest(t, id, "commit", map[string]string{"message": "clean"}, 400)
	writeGitFile(t, repo, "new", "hello")
	status := env.gitRequest(t, id, "status", nil, 200)
	if status["dirty"] != true || status["branch"] != "topic" || status["prUrl"] != "https://example.org/pull/1" || status["suggestedMessage"] != "feat: add new" {
		t.Fatal(status)
	}
	env.gitRequest(t, id, "pr", map[string]string{}, 409)
	// Blank commit message auto-generates a conventional commit instead of failing.
	auto := env.gitRequest(t, id, "commit", map[string]any{"message": " ", "push": true}, 200)
	if auto["pushed"] != true || auto["message"] != "feat: add new" || auto["commit"] != gitInDir(t, remote, "rev-parse", "--short", "topic") {
		t.Fatal(auto)
	}
	writeGitFile(t, repo, "new", "updated")
	env.gitRequest(t, id, "commit", map[string]string{"message": "new subject"}, 200)
	if status := env.gitRequest(t, id, "status", nil, 200); status["ahead"] != float64(1) || status["dirty"] != false {
		t.Fatal(status)
	}
	if out := env.gitRequest(t, id, "push", nil, 200); out["branch"] != "topic" {
		t.Fatal(out)
	}
	if out := env.gitRequest(t, id, "pr", map[string]string{"body": "details", "base": "main"}, 200); out["url"] != status["prUrl"] {
		t.Fatal(out)
	}
	gitInDir(t, repo, "remote", "remove", "origin")
	writeGitFile(t, repo, "new", "local only")
	failed := env.gitRequest(t, id, "commit", map[string]any{"message": "local", "push": true}, 409)
	if !strings.Contains(failed["error"].(string), "locally") || gitInDir(t, repo, "log", "-1", "--format=%s") != "local" {
		t.Fatal(failed)
	}
	gitInDir(t, repo, "checkout", "--detach")
	env.gitRequest(t, id, "pr", map[string]string{}, 400)
}

func TestGitGuards(t *testing.T) {
	env := newTestEnv(t, "")
	dir := t.TempDir()
	id := env.createThread(t, map[string]any{"cwd": dir}).ID
	for _, missing := range []bool{false, true} {
		if missing {
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
		}
		if out := env.gitRequest(t, id, "status", nil, 200); out["isGit"] != false {
			t.Fatal(out)
		}
		if !missing {
			env.server.mu.Lock()
			env.server.turns[id] = &turnState{}
			env.server.mu.Unlock()
		}
		for _, action := range []string{"push", "commit", "merge", "pr"} {
			out := env.gitRequest(t, id, action, nil, 409)
			if !missing && !strings.Contains(out["error"].(string), "current turn") {
				t.Fatal(out)
			}
		}
		env.server.mu.Lock()
		delete(env.server.turns, id)
		env.server.mu.Unlock()
	}
}

func TestGitMerge(t *testing.T) {
	for _, tc := range []struct {
		name             string
		squash, conflict bool
	}{
		{"regular", false, false}, {"squash", true, false}, {"regular conflict", false, true}, {"squash conflict", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newTestGitRepo(t)
			env := newTestEnv(t, "")
			thread := env.createThread(t, map[string]any{"cwd": repo, "createWorktree": true, "branch": "topic", "title": "Work"})
			gitInDir(t, thread.CWD, "branch", "-m", "live")
			writeGitFile(t, thread.CWD, "README.md", "topic\n")
			env.gitRequest(t, thread.ID, "merge", map[string]bool{}, 409)
			writeGitFile(t, repo, "README.md", "main\n")
			body := map[string]bool{"commitFirst": true, "squash": tc.squash}
			env.gitRequest(t, thread.ID, "merge", body, 409)
			status := env.gitRequest(t, thread.ID, "status", nil, 200)
			if status["ahead"] != float64(1) || status["baseBranch"] != "main" || status["dirty"] != false {
				t.Fatal(status)
			}
			if tc.conflict {
				gitInDir(t, repo, "commit", "-am", "main change")
				before := gitInDir(t, repo, "rev-parse", "HEAD")
				conflict := env.gitRequest(t, thread.ID, "merge", body, 409)
				if !strings.Contains(conflict["error"].(string), "Merge conflict") {
					t.Fatal(conflict)
				}
				if gitInDir(t, repo, "rev-parse", "HEAD") != before {
					t.Fatal("main moved")
				}
			} else {
				gitInDir(t, repo, "restore", "README.md")
				out := env.gitRequest(t, thread.ID, "merge", body, 200)
				if out["mergedBranch"] != "live" || out["targetBranch"] != "main" || gitInDir(t, repo, "show", "HEAD:README.md") != "topic" {
					t.Fatal(out)
				}
				if tc.squash && gitInDir(t, repo, "log", "-1", "--format=%s") != "docs: update README.md" {
					t.Fatalf("wrong squash message: %q", gitInDir(t, repo, "log", "-1", "--format=%s"))
				}
			}
			if changes := gitInDir(t, repo, "status", "--porcelain"); changes != "" {
				t.Fatal(changes)
			}
		})
	}
}
