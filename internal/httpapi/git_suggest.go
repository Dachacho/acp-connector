package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Dachacho/acp-connector/internal/provider"
)

const (
	gitSuggestTimeout           = 20 * time.Second
	maxGitSuggestDiffBytes      = 12 << 10
	maxGitUntrackedPreviewBytes = 1024
	maxGitUntrackedPreviewFiles = 4
	maxCommitSubjectRunes       = 72
)

type gitCommitSuggestion struct {
	Message string `json:"message"`
	Source  string `json:"source"`
}

type gitPRSuggestion struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	Source string `json:"source"`
}

type gitChangedFile struct {
	status string // "A", "M", "D", "R"
	path   string
}

func (s *Server) suggestCommit(ctx context.Context, dir, base string, useModel bool) gitCommitSuggestion {
	fallback := suggestCommitDeterministic(ctx, dir, base)
	if !useModel {
		return gitCommitSuggestion{Message: fallback, Source: "deterministic"}
	}
	prov, modelID, ok := s.gitModelProvider()
	if !ok {
		return gitCommitSuggestion{Message: fallback, Source: "deterministic"}
	}
	diffCtx := collectCommitContext(ctx, dir, base)
	if strings.TrimSpace(diffCtx) == "" {
		return gitCommitSuggestion{Message: fallback, Source: "deterministic"}
	}
	prompt := "Generate a concise git commit message for the changes below.\n" +
		"Rules:\n" +
		"- Do NOT call any tools or run any commands; all context is provided below.\n" +
		"- Use Conventional Commits format: `type(scope): summary` (or `type: summary` when scope is unclear).\n" +
		"- Keep the first line under 72 characters, imperative mood, lowercase after the colon, no trailing period.\n" +
		"- Add a blank line and 2-4 brief bullet points ONLY if there are multiple distinct changes.\n" +
		"- Output ONLY the raw commit message. No code fences, no quotes, no preamble.\n\n" +
		diffCtx

	raw, err := runGitModelPrompt(ctx, prov, dir, modelID, prompt)
	if err != nil {
		s.logger.Printf("git suggest commit (%s/%s): %v", prov.Name(), modelID, err)
		return gitCommitSuggestion{Message: fallback, Source: "deterministic"}
	}
	msg := cleanCommitOutput(raw)
	if msg == "" {
		return gitCommitSuggestion{Message: fallback, Source: "deterministic"}
	}
	return gitCommitSuggestion{Message: msg, Source: "model"}
}

func (s *Server) suggestPR(ctx context.Context, dir, base string, useModel bool) gitPRSuggestion {
	fallbackTitle, fallbackBody := suggestPRDeterministic(ctx, dir, base)
	if !useModel {
		return gitPRSuggestion{Title: fallbackTitle, Body: fallbackBody, Source: "deterministic"}
	}
	prov, modelID, ok := s.gitModelProvider()
	if !ok {
		return gitPRSuggestion{Title: fallbackTitle, Body: fallbackBody, Source: "deterministic"}
	}
	prCtx := collectPRContext(ctx, dir, base)
	if strings.TrimSpace(prCtx) == "" {
		return gitPRSuggestion{Title: fallbackTitle, Body: fallbackBody, Source: "deterministic"}
	}
	prompt := "Generate a concise Pull Request title and markdown description for the branch changes below.\n" +
		"Rules:\n" +
		"- Do NOT call any tools or run any commands; all context is provided below.\n" +
		"- Use this exact format and nothing else (no code fences, no extra commentary):\n" +
		"TITLE: <concise PR title under 72 chars>\n" +
		"BODY:\n" +
		"## Summary\n" +
		"- <brief bullet describing what changed and why>\n\n" +
		prCtx

	raw, err := runGitModelPrompt(ctx, prov, dir, modelID, prompt)
	if err != nil {
		s.logger.Printf("git suggest pr (%s/%s): %v", prov.Name(), modelID, err)
		return gitPRSuggestion{Title: fallbackTitle, Body: fallbackBody, Source: "deterministic"}
	}
	title, body := parsePROutput(raw)
	if title == "" {
		title = fallbackTitle
	}
	if body == "" {
		body = fallbackBody
	}
	if title == fallbackTitle && body == fallbackBody {
		return gitPRSuggestion{Title: title, Body: body, Source: "deterministic"}
	}
	return gitPRSuggestion{Title: title, Body: body, Source: "model"}
}

func (s *Server) gitModelProvider() (provider.Provider, string, bool) {
	p, err := s.preferences()
	if err != nil {
		return nil, "", false
	}
	provName, modelID := p.gitHelper()
	if provName == "" || modelID == "" {
		return nil, "", false
	}
	prov := s.providers[provName]
	if prov == nil {
		return nil, "", false
	}
	return prov, modelID, true
}

func runGitModelPrompt(ctx context.Context, prov provider.Provider, dir, modelID, prompt string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, gitSuggestTimeout)
	defer cancel()
	_, finalText, _, err := prov.Send(runCtx, provider.SendParams{
		CWD:    dir,
		Model:  modelID,
		Prompt: prompt,
	}, func(provider.StreamEvent) {})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(finalText), nil
}

func collectCommitContext(ctx context.Context, dir, base string) string {
	var b strings.Builder
	status, _ := runGit(ctx, dir, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none")
	if status != "" {
		b.WriteString("Status:\n")
		b.WriteString(truncateUTF8(status, 2048))
		b.WriteString("\n\n")
		diff, err := runGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "HEAD", "--")
		if err != nil {
			// Repo may have no commits yet; combine staged and unstaged diffs.
			staged, _ := runGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--cached", "--")
			unstaged, _ := runGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--")
			diff = strings.TrimSpace(staged + "\n" + unstaged)
		}
		if diff != "" {
			b.WriteString("Diff:\n")
			b.WriteString(truncateUTF8(diff, maxGitSuggestDiffBytes-b.Len()))
			b.WriteString("\n")
		}
		appendUntrackedPreviews(&b, dir, parsePorcelainFiles(status))
		return b.String()
	}
	// Clean working tree (e.g. squash-merging a committed worktree branch).
	return collectPRContext(ctx, dir, base)
}

func collectPRContext(ctx context.Context, dir, base string) string {
	var b strings.Builder
	branch := gitCurrentBranch(ctx, dir)
	if branch != "" {
		fmt.Fprintf(&b, "Branch: %s\n", branch)
	}
	if base != "" && validateGitSuggestBase(base) == nil {
		fmt.Fprintf(&b, "Base: %s\n", base)
	}
	rangeRef := branchRange(ctx, dir, base)
	if rangeRef != "" {
		if commits, err := runGit(ctx, dir, "log", "--max-count=20", "--format=- %s", rangeRef); err == nil && commits != "" {
			b.WriteString("\nCommits:\n")
			b.WriteString(truncateUTF8(commits, 2048))
			b.WriteString("\n")
		}
		if stat, err := runGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--stat", diffRange(base)); err == nil && stat != "" {
			b.WriteString("\nDiff stat:\n")
			b.WriteString(truncateUTF8(stat, 2048))
			b.WriteString("\n")
		}
		if diff, err := runGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", diffRange(base)); err == nil && diff != "" {
			b.WriteString("\nDiff:\n")
			b.WriteString(truncateUTF8(diff, maxGitSuggestDiffBytes-b.Len()))
			b.WriteString("\n")
		}
	}
	return b.String()
}

func appendUntrackedPreviews(b *strings.Builder, dir string, files []gitChangedFile) {
	added := 0
	for _, f := range files {
		if f.status != "A" || added >= maxGitUntrackedPreviewFiles {
			continue
		}
		if b.Len() >= maxGitSuggestDiffBytes {
			return
		}
		full := filepath.Join(dir, filepath.FromSlash(f.path))
		info, err := os.Stat(full)
		if err != nil || info.IsDir() || info.Size() == 0 {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil || bytes.IndexByte(data[:min(len(data), 512)], 0) >= 0 {
			continue
		}
		preview := truncateUTF8(string(data), min(maxGitUntrackedPreviewBytes, maxGitSuggestDiffBytes-b.Len()))
		fmt.Fprintf(b, "\nNew file %s:\n%s\n", f.path, preview)
		added++
	}
}

// validateGitSuggestBase rejects base refs that could be interpreted as git
// options or contain control characters.
func validateGitSuggestBase(base string) error {
	if base == "" {
		return nil
	}
	if strings.HasPrefix(base, "-") {
		return fmt.Errorf("invalid base ref %q: must not start with '-'", base)
	}
	if strings.ContainsAny(base, "\x00\n\r") {
		return fmt.Errorf("invalid base ref %q: contains control characters", base)
	}
	return nil
}

func branchRange(ctx context.Context, dir, base string) string {
	if base != "" && validateGitSuggestBase(base) == nil {
		if _, err := runGit(ctx, dir, "rev-parse", "--verify", "--end-of-options", base); err == nil {
			return base + "..HEAD"
		}
	}
	if _, err := runGit(ctx, dir, "rev-parse", "--verify", "HEAD~1"); err == nil {
		return "HEAD~1..HEAD"
	}
	return ""
}

func diffRange(base string) string {
	if base != "" && validateGitSuggestBase(base) == nil {
		return base + "...HEAD"
	}
	return "HEAD~1..HEAD"
}

// --- deterministic fallback ---------------------------------------------

func suggestCommitDeterministic(ctx context.Context, dir, base string) string {
	status, err := runGit(ctx, dir, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none")
	if err == nil && status != "" {
		return formatCommitFromFiles(parsePorcelainFiles(status))
	}
	// Clean tree: look at commits since base (e.g. squash merge).
	if r := branchRange(ctx, dir, base); r != "" {
		if subjects, err := runGit(ctx, dir, "log", "--max-count=10", "--format=%s", r); err == nil && subjects != "" {
			lines := nonEmptyLines(subjects)
			if len(lines) == 1 {
				return truncateRunes(lines[0], maxCommitSubjectRunes)
			}
		}
		if ns, err := runGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--name-status", diffRange(base)); err == nil && ns != "" {
			if msg := formatCommitFromFiles(parseNameStatusFiles(ns)); msg != "" {
				return msg
			}
		}
	}
	if last, err := runGit(ctx, dir, "log", "-1", "--format=%s"); err == nil && last != "" {
		return truncateRunes(last, maxCommitSubjectRunes)
	}
	return "chore: update files"
}

func suggestPRDeterministic(ctx context.Context, dir, base string) (string, string) {
	var commits []string
	if r := branchRange(ctx, dir, base); r != "" {
		if out, err := runGit(ctx, dir, "log", "--max-count=20", "--format=%s", r); err == nil {
			commits = nonEmptyLines(out)
		}
	}
	title := ""
	if len(commits) == 1 {
		title = truncateRunes(commits[0], maxCommitSubjectRunes)
	} else if base != "" && validateGitSuggestBase(base) == nil {
		if ns, err := runGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--name-status", diffRange(base)); err == nil && ns != "" {
			title = formatCommitFromFiles(parseNameStatusFiles(ns))
		}
	}
	if title == "" && len(commits) > 0 {
		title = truncateRunes(commits[0], maxCommitSubjectRunes)
	}
	if title == "" {
		if last, err := runGit(ctx, dir, "log", "-1", "--format=%s"); err == nil && last != "" {
			title = truncateRunes(last, maxCommitSubjectRunes)
		} else {
			title = "Update branch"
		}
	}
	var body strings.Builder
	if len(commits) > 0 {
		body.WriteString("## Changes\n")
		for _, c := range commits {
			fmt.Fprintf(&body, "- %s\n", c)
		}
	}
	return title, strings.TrimSpace(body.String())
}

func parsePorcelainFiles(out string) []gitChangedFile {
	var files []gitChangedFile
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 4 {
			continue
		}
		xy := line[:2]
		p := strings.TrimSpace(line[3:])
		if idx := strings.Index(p, " -> "); idx >= 0 {
			p = strings.TrimSpace(p[idx+4:])
		}
		p = strings.Trim(p, `"`)
		if p == "" {
			continue
		}
		st := "M"
		switch {
		case xy == "??" || strings.Contains(xy, "A"):
			st = "A"
		case strings.Contains(xy, "R"):
			st = "R"
		case strings.Contains(xy, "D"):
			st = "D"
		}
		files = append(files, gitChangedFile{status: st, path: filepath.ToSlash(p)})
	}
	return files
}

func parseNameStatusFiles(out string) []gitChangedFile {
	var files []gitChangedFile
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < 2 {
			continue
		}
		code := fields[0]
		p := fields[len(fields)-1]
		st := "M"
		switch {
		case strings.HasPrefix(code, "A"):
			st = "A"
		case strings.HasPrefix(code, "D"):
			st = "D"
		case strings.HasPrefix(code, "R"):
			st = "R"
		}
		files = append(files, gitChangedFile{status: st, path: filepath.ToSlash(p)})
	}
	return files
}

func formatCommitFromFiles(files []gitChangedFile) string {
	if len(files) == 0 {
		return "chore: update files"
	}
	commitType := inferCommitType(files)
	scope := inferCommitScope(files)
	verb := inferCommitVerb(files)
	summary := verb + " " + formatFileList(files)

	prefix := commitType + ": "
	if scope != "" {
		prefix = commitType + "(" + scope + "): "
	}
	return truncateRunes(prefix+summary, maxCommitSubjectRunes)
}

func inferCommitType(files []gitChangedFile) string {
	allDocs, allTests, allConfig, allAdded := true, true, true, true
	for _, f := range files {
		if !isDocPath(f.path) {
			allDocs = false
		}
		if !isTestPath(f.path) {
			allTests = false
		}
		if !isConfigPath(f.path) {
			allConfig = false
		}
		if f.status != "A" {
			allAdded = false
		}
	}
	switch {
	case allDocs:
		return "docs"
	case allTests:
		return "test"
	case allConfig:
		return "chore"
	case allAdded:
		return "feat"
	default:
		return "chore"
	}
}

func inferCommitVerb(files []gitChangedFile) string {
	allA, allD, allR := true, true, true
	for _, f := range files {
		if f.status != "A" {
			allA = false
		}
		if f.status != "D" {
			allD = false
		}
		if f.status != "R" {
			allR = false
		}
	}
	switch {
	case allA:
		return "add"
	case allD:
		return "remove"
	case allR:
		return "rename"
	default:
		return "update"
	}
}

func inferCommitScope(files []gitChangedFile) string {
	var common []string
	for i, f := range files {
		dir := path.Dir(f.path)
		if dir == "." || dir == "/" {
			return ""
		}
		parts := strings.Split(dir, "/")
		if i == 0 {
			common = parts
			continue
		}
		n := 0
		for n < len(common) && n < len(parts) && common[n] == parts[n] {
			n++
		}
		common = common[:n]
		if len(common) == 0 {
			return ""
		}
	}
	if len(common) == 0 {
		return ""
	}
	scope := common[0]
	if isGenericRootDir(scope) && len(common) > 1 {
		scope = common[1]
	}
	scope = sanitizeScope(scope)
	if len(scope) > 20 {
		return ""
	}
	return scope
}

func isGenericRootDir(dir string) bool {
	switch strings.ToLower(dir) {
	case "internal", "pkg", "cmd", "src", "lib", "app", "packages", "apps":
		return true
	}
	return false
}

func sanitizeScope(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func formatFileList(files []gitChangedFile) string {
	names := make([]string, 0, len(files))
	seen := map[string]bool{}
	for _, f := range files {
		name := path.Base(f.path)
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	switch len(names) {
	case 0:
		return "files"
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	default:
		return fmt.Sprintf("%s, %s and %d more files", names[0], names[1], len(names)-2)
	}
}

func isDocPath(p string) bool {
	low := strings.ToLower(p)
	base := path.Base(low)
	if strings.HasPrefix(low, "docs/") || strings.HasPrefix(base, "readme") || strings.HasPrefix(base, "changelog") || base == "license" {
		return true
	}
	switch path.Ext(low) {
	case ".md", ".mdx", ".rst", ".txt":
		return true
	}
	return false
}

func isTestPath(p string) bool {
	low := strings.ToLower(p)
	base := path.Base(low)
	if strings.Contains(low, "/tests/") || strings.Contains(low, "/__tests__/") || strings.HasPrefix(low, "tests/") || strings.HasPrefix(low, "e2e/") {
		return true
	}
	return strings.HasSuffix(base, "_test.go") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.")
}

func isConfigPath(p string) bool {
	low := strings.ToLower(p)
	base := path.Base(low)
	if strings.HasPrefix(low, ".github/") {
		return true
	}
	switch base {
	case "makefile", "dockerfile", "go.mod", "go.sum", "package.json", "package-lock.json", "pnpm-lock.yaml", "yarn.lock", "cargo.toml", "cargo.lock":
		return true
	}
	switch path.Ext(low) {
	case ".yml", ".yaml", ".toml", ".ini", ".cfg":
		return true
	}
	return false
}

// --- output sanitization ------------------------------------------------

func cleanCommitOutput(raw string) string {
	text := stripCodeFence(strings.TrimSpace(raw))
	text = strings.Trim(text, `"'`+"`")
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	var cleaned []string
	for _, line := range lines {
		l := strings.TrimRight(line, " \t\r")
		if len(cleaned) == 0 && strings.TrimSpace(l) == "" {
			continue
		}
		cleaned = append(cleaned, l)
	}
	if len(cleaned) == 0 {
		return ""
	}
	cleaned[0] = strings.TrimSuffix(strings.TrimSpace(cleaned[0]), ".")
	return strings.TrimSpace(strings.Join(cleaned, "\n"))
}

func parsePROutput(raw string) (string, string) {
	text := stripCodeFence(strings.TrimSpace(raw))
	if text == "" {
		return "", ""
	}
	var title string
	var bodyLines []string
	inBody := false
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inBody && strings.HasPrefix(strings.ToUpper(trimmed), "TITLE:") {
			title = strings.TrimSpace(trimmed[len("TITLE:"):])
			title = strings.Trim(title, `"'`+"`")
			continue
		}
		if !inBody && strings.HasPrefix(strings.ToUpper(trimmed), "BODY:") {
			inBody = true
			rest := strings.TrimSpace(trimmed[len("BODY:"):])
			if rest != "" {
				bodyLines = append(bodyLines, rest)
			}
			continue
		}
		if inBody {
			bodyLines = append(bodyLines, strings.TrimRight(line, "\r"))
		}
	}
	if title == "" && !inBody {
		// Fallback if model returned plain lines without markers.
		lines := nonEmptyLines(text)
		if len(lines) > 0 {
			title = strings.TrimLeft(lines[0], "# ")
			if len(lines) > 1 {
				bodyLines = lines[1:]
			}
		}
	}
	return truncateRunes(strings.TrimSpace(title), maxCommitSubjectRunes), strings.TrimSpace(strings.Join(bodyLines, "\n"))
}

func stripCodeFence(s string) string {
	if !strings.HasPrefix(s, "```") {
		return s
	}
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[idx+1:]
	}
	if end := strings.LastIndex(s, "```"); end >= 0 {
		s = s[:end]
	}
	return strings.TrimSpace(s)
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:max-1])) + "…"
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
