package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Dachacho/acp-connector/internal/store"
)

const gitNetworkTimeout = 30 * time.Second

func (s *Server) gitAction(action func(http.ResponseWriter, *http.Request, *store.Thread)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		t, err := s.store.GetThread(id)
		if err != nil {
			writeStoreError(w, err, "thread not found")
			return
		}
		if r.Method == http.MethodPost {
			if s.turnActive(id) {
				writeError(w, 409, "Wait for the current turn to finish before running git actions")
				return
			}
			if info, err := os.Stat(t.CWD); err != nil || !info.IsDir() {
				writeError(w, 409, "Thread working directory is missing")
				return
			}
		}
		timeout := defaultGitTimeout
		if r.Method == http.MethodPost {
			timeout += 2 * gitNetworkTimeout
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		action(w, r.WithContext(ctx), t)
	}
}

func gitDirty(ctx context.Context, dir string) (bool, error) {
	out, err := runGit(ctx, dir, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none")
	return out != "", err
}

func gitBaseBranch(ctx context.Context, t *store.Thread) string {
	if t.WorktreeBranch != nil && t.WorktreeRepo != nil {
		if branch := gitCurrentBranch(ctx, *t.WorktreeRepo); branch != "" {
			return branch
		}
	}
	if ref, err := runGit(ctx, t.CWD, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		return strings.TrimPrefix(ref, "origin/")
	}
	for _, name := range []string{"main", "master"} {
		if _, err := runGit(ctx, t.CWD, "show-ref", "--verify", "--quiet", "refs/heads/"+name); err == nil {
			return name
		}
	}
	return ""
}

func (s *Server) gitStatus(w http.ResponseWriter, r *http.Request, t *store.Thread) {
	ctx := r.Context()
	dirty, err := gitDirty(ctx, t.CWD)
	if err != nil {
		writeJSON(w, 200, map[string]bool{"isGit": false})
		return
	}
	branch, base := gitCurrentBranch(ctx, t.CWD), gitBaseBranch(ctx, t)
	remote, _ := runGit(ctx, t.CWD, "remote")
	_, ghErr := exec.LookPath("gh")
	count, err := runGit(ctx, t.CWD, "rev-list", "--count", "@{u}..HEAD")
	if err != nil && t.WorktreeBranch != nil {
		ref := base
		if t.WorktreeBase != nil && *t.WorktreeBase != "" {
			ref = *t.WorktreeBase
		}
		if ref != "" {
			count, _ = runGit(ctx, t.CWD, "rev-list", "--count", ref+"..HEAD")
		}
	}
	ahead, _ := strconv.Atoi(count)
	status := map[string]any{"isGit": true, "branch": branch, "baseBranch": base, "isWorktree": t.WorktreeBranch != nil, "dirty": dirty, "ahead": ahead, "hasRemote": remote != "", "hasGH": ghErr == nil}
	if dirty {
		if files, cut, err := gitDiffFiles(ctx, t.CWD, false); err == nil && !cut {
			var added, deleted int
			for _, file := range files {
				added += file.Added
				deleted += file.Deleted
			}
			status["scope"] = map[string]int{"files": len(files), "added": added, "deleted": deleted}
		}
		status["suggestedMessage"] = suggestCommitDeterministic(ctx, t.CWD, base)
	}
	if ghErr == nil && remote != "" && branch != "" && branch != base {
		if link, err := ghPR(ctx, t.CWD, 2*time.Second, "view", "--json", "url", "-q", ".url"); err == nil {
			status["prUrl"] = link
		}
	}
	writeJSON(w, 200, status)
}

func (s *Server) gitSuggest(w http.ResponseWriter, r *http.Request, t *store.Thread) {
	var in struct {
		Kind string `json:"kind"`
		Base string `json:"base"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &in); err != nil {
			writeError(w, 400, err.Error())
			return
		}
	}
	ctx := r.Context()
	base := strings.TrimSpace(in.Base)
	if base == "" {
		base = gitBaseBranch(ctx, t)
	}
	switch strings.ToLower(strings.TrimSpace(in.Kind)) {
	case "pr":
		writeJSON(w, 200, s.suggestPR(ctx, t.CWD, base, true))
	case "", "commit":
		writeJSON(w, 200, s.suggestCommit(ctx, t.CWD, base, true))
	default:
		writeError(w, 400, "Unknown suggest kind")
	}
}

func ghPR(ctx context.Context, dir string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", append([]string{"pr"}, args...)...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	stdout, stderr := &boundedBuffer{max: maxGitAuxBytes}, &boundedBuffer{max: maxGitAuxBytes}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("gh pr %s: %w %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	fields := strings.Fields(stdout.String())
	for i := len(fields) - 1; i >= 0; i-- {
		u, err := url.Parse(fields[i])
		if err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
			return fields[i], nil
		}
	}
	return "", errors.New("GitHub CLI returned no PR URL")
}

func commitChanges(ctx context.Context, dir, msg string) error {
	if _, err := runGit(ctx, dir, "add", "-A"); err != nil {
		return err
	}
	_, err := runGit(ctx, dir, "commit", "-m", msg)
	return err
}

func pushHead(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, gitNetworkTimeout)
	defer cancel()
	_, err := runGit(ctx, dir, "push", "-u", "origin", "HEAD")
	return err
}

func (s *Server) gitCommit(w http.ResponseWriter, r *http.Request, t *store.Thread) {
	var in struct {
		Message string
		Push    bool
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	ctx := r.Context()
	dirty, err := gitDirty(ctx, t.CWD)
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	if !dirty {
		writeError(w, 400, "No changes to commit")
		return
	}
	msg := strings.TrimSpace(in.Message)
	if msg == "" {
		msg = s.suggestCommit(ctx, t.CWD, gitBaseBranch(ctx, t), true).Message
	}
	if err := commitChanges(ctx, t.CWD, msg); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	hash, err := runGit(ctx, t.CWD, "rev-parse", "--short", "HEAD")
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	if in.Push {
		if err := pushHead(ctx, t.CWD); err != nil {
			writeError(w, 409, "Committed "+hash+" locally. Push failed: "+err.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "commit": hash, "message": msg, "pushed": in.Push})
}

func (s *Server) gitPush(w http.ResponseWriter, r *http.Request, t *store.Thread) {
	branch := gitCurrentBranch(r.Context(), t.CWD)
	if err := pushHead(r.Context(), t.CWD); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "branch": branch})
}

func (s *Server) gitPR(w http.ResponseWriter, r *http.Request, t *store.Thread) {
	var in struct{ Title, Body, Base string }
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	ctx := r.Context()
	if _, err := exec.LookPath("gh"); err != nil {
		writeError(w, 400, "Install GitHub CLI (gh) to create a PR")
		return
	}
	if gitCurrentBranch(ctx, t.CWD) == "" {
		writeError(w, 400, "Check out a branch before creating a PR")
		return
	}
	dirty, err := gitDirty(ctx, t.CWD)
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	if dirty {
		writeError(w, 409, "Commit local changes before creating a PR")
		return
	}
	base := strings.TrimSpace(in.Base)
	if base == "" {
		base = gitBaseBranch(ctx, t)
	}
	title := strings.TrimSpace(in.Title)
	body := strings.TrimSpace(in.Body)
	if title == "" || body == "" {
		suggested := s.suggestPR(ctx, t.CWD, base, true)
		if title == "" {
			title = suggested.Title
		}
		if body == "" {
			body = suggested.Body
		}
	}
	args := []string{"create", "--title", title, "--body", body}
	if base != "" {
		args = append(args, "--base", base)
	}
	if err := pushHead(ctx, t.CWD); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	link, err := ghPR(ctx, t.CWD, gitNetworkTimeout, args...)
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "url": link, "title": title, "body": body})
}

func (s *Server) gitMerge(w http.ResponseWriter, r *http.Request, t *store.Thread) {
	if t.WorktreeBranch == nil || t.WorktreeRepo == nil {
		writeError(w, 400, "Merge requires a worktree thread")
		return
	}
	var in struct {
		Squash, CommitFirst bool
		Message             string
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	ctx, repo := r.Context(), *t.WorktreeRepo
	branch, target := gitCurrentBranch(ctx, t.CWD), gitCurrentBranch(ctx, repo)
	if branch == "" || target == "" {
		writeError(w, 409, "Both checkouts must be on a branch")
		return
	}
	msg := strings.TrimSpace(in.Message)
	dirty, err := gitDirty(ctx, t.CWD)
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	if dirty {
		if !in.CommitFirst {
			writeError(w, 409, "Worktree has uncommitted changes")
			return
		}
		commitMsg := msg
		if commitMsg == "" {
			commitMsg = s.suggestCommit(ctx, t.CWD, target, true).Message
		}
		if err := commitChanges(ctx, t.CWD, commitMsg); err != nil {
			writeError(w, 409, err.Error())
			return
		}
	}
	dirty, err = gitDirty(ctx, repo)
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	if dirty {
		writeError(w, 409, "Main repository has uncommitted changes")
		return
	}
	mode, rollback := "--no-edit", []string{"merge", "--abort"}
	if in.Squash {
		mode, rollback = "--squash", []string{"reset", "--merge"}
	}
	_, err = runGit(ctx, repo, "merge", mode, "--", branch)
	if err == nil && in.Squash {
		if msg == "" {
			msg = s.suggestCommit(ctx, t.CWD, target, true).Message
		}
		_, err = runGit(ctx, repo, "commit", "-m", msg)
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
		defer cancel()
		message := "Merge failed: " + err.Error()
		// Git prints conflict details to stdout, which runGit discards on failure.
		if unmerged, _ := runGit(cleanup, repo, "ls-files", "--unmerged"); unmerged != "" {
			message = fmt.Sprintf("Merge conflict between %s and %s. Resolve the conflicts in the worktree before retrying.", branch, target)
		}
		if _, abortErr := runGit(cleanup, repo, rollback...); abortErr != nil {
			message += ". Cleanup failed: " + abortErr.Error()
		}
		writeError(w, 409, message)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "targetBranch": target, "mergedBranch": branch})
}
