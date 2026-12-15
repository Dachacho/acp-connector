package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	// slashInstructionsMaxBytes bounds the instructions expanded into a prompt
	// so a large SKILL.md cannot blow the provider's context window.
	slashInstructionsMaxBytes = 12 * 1024
	// commandReadMaxBytes bounds how much of a command or skill markdown file
	// is read during discovery. Only the frontmatter and nearby body matter.
	commandReadMaxBytes = 64 * 1024
)

// nativeUICommands are handled entirely by the web UI and never reach a
// provider.
func nativeUICommands() []provider.CommandInfo {
	return []provider.CommandInfo{
		{Name: "resolve", Description: "Mark current thread resolved", Kind: "native", Source: "ui"},
		{Name: "reopen", Description: "Reopen current thread", Kind: "native", Source: "ui"},
		{Name: "new", Description: "Create a new thread", Kind: "native", Source: "ui"},
		{Name: "usage", Description: "Open usage and limits panel", Kind: "native", Source: "ui"},
	}
}

// fallbackACPCommands are the agent commands every Antigravity ACP build is
// expected to accept even before it advertises available_commands_update.
func fallbackACPCommands() []provider.CommandInfo {
	return []provider.CommandInfo{
		{Name: "goal", Description: "Run autonomously until the goal is completely finished", Kind: "acp", Source: "acp"},
		{Name: "plan", Description: "Plan step-by-step before executing", Kind: "acp", Source: "acp"},
		{Name: "compact", Description: "Compact or summarize conversation context", Kind: "acp", Source: "acp"},
		{Name: "grill-me", Description: "Align on a plan through interactive questions", Kind: "acp", Source: "acp"},
		{Name: "boost", Description: "Deep thinking and rigorous verification mode", Kind: "acp", Source: "acp"},
	}
}

// discoverCommands merges every command source in precedence order: the UI's
// native commands, whatever ACP advertises, the ACP fallbacks, then project and
// user commands, and finally project and user skills. Earlier entries win on a
// case-insensitive name collision.
func (s *Server) discoverCommands(cwd string) []provider.CommandInfo {
	groups := [][]provider.CommandInfo{nativeUICommands()}
	if acp := s.providers[store.ProviderACP]; acp != nil {
		if lister, ok := acp.(interface{ Commands() []provider.CommandInfo }); ok {
			groups = append(groups, normalizeACPCommands(lister.Commands()))
		}
	}
	if claude := s.providers[store.ProviderClaude]; claude != nil {
		if lister, ok := claude.(interface{ Commands() []provider.CommandInfo }); ok {
			commands := lister.Commands()
			for i := range commands {
				commands[i].Kind, commands[i].Source = store.ProviderClaude, store.ProviderClaude
			}
			groups = append(groups, commands)
		}
	}
	groups = append(groups,
		fallbackACPCommands(),
		projectCommands(cwd),
		userCommands(),
		projectSkills(cwd),
		userSkills(),
	)
	return mergeCommands(groups...)
}

func normalizeACPCommands(commands []provider.CommandInfo) []provider.CommandInfo {
	out := make([]provider.CommandInfo, 0, len(commands))
	for _, command := range commands {
		if command.Kind == "" {
			command.Kind = "acp"
		}
		if command.Source == "" {
			command.Source = "acp"
		}
		out = append(out, command)
	}
	return out
}

// mergeCommands deduplicates by lowercase name. The first source wins, which
// is how native and project commands override their user-level counterparts.
func mergeCommands(groups ...[]provider.CommandInfo) []provider.CommandInfo {
	merged := make([]provider.CommandInfo, 0, 32)
	seen := make(map[string]bool)
	for _, group := range groups {
		for _, command := range group {
			name := strings.TrimPrefix(strings.TrimSpace(command.Name), "/")
			if name == "" {
				continue
			}
			key := strings.ToLower(name)
			if seen[key] {
				continue
			}
			seen[key] = true
			command.Name = name
			merged = append(merged, command)
		}
	}
	return merged
}

// --- filesystem discovery ------------------------------------------------

func projectCommands(cwd string) []provider.CommandInfo {
	if strings.TrimSpace(cwd) == "" {
		return nil
	}
	return scanCommandDir(filepath.Join(cwd, ".opencode", "commands"), "project")
}

func userCommands() []provider.CommandInfo {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return scanCommandDir(filepath.Join(home, ".opencode", "commands"), "user")
}

func projectSkills(cwd string) []provider.CommandInfo {
	if strings.TrimSpace(cwd) == "" {
		return nil
	}
	var out []provider.CommandInfo
	for _, root := range []string{
		filepath.Join(cwd, ".opencode", "skills"),
		filepath.Join(cwd, ".agents", "skills"),
	} {
		out = append(out, scanSkillRoot(root, "project")...)
	}
	return out
}

func userSkills() []provider.CommandInfo {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	var out []provider.CommandInfo
	for _, root := range []string{
		filepath.Join(home, ".opencode", "skills"),
		filepath.Join(home, ".gemini", ".acp-appdata", "builtin", "skills"),
	} {
		out = append(out, scanSkillRoot(root, "user")...)
	}
	return out
}

func scanCommandDir(dir, source string) []provider.CommandInfo {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	commands := make([]provider.CommandInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		filename := entry.Name()
		if !strings.EqualFold(filepath.Ext(filename), ".md") {
			continue
		}
		name := strings.TrimSuffix(filename, filepath.Ext(filename))
		if name == "" {
			continue
		}
		path := filepath.Join(dir, filename)
		data, err := readRegularFileLimited(path, commandReadMaxBytes)
		if err != nil {
			continue
		}
		doc := parseSlashDoc(string(data))
		commands = append(commands, provider.CommandInfo{
			Name:        name,
			Description: strings.TrimSpace(doc.fields["description"]),
			Kind:        "command",
			Source:      source,
			Path:        path,
		})
	}
	return commands
}

func scanSkillRoot(root, source string) []provider.CommandInfo {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	skills := make([]provider.CommandInfo, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirName := entry.Name()
		path := filepath.Join(root, dirName, "SKILL.md")
		data, err := readRegularFileLimited(path, commandReadMaxBytes)
		if err != nil {
			continue
		}
		doc := parseSlashDoc(string(data))
		name := strings.TrimSpace(doc.fields["name"])
		if name == "" {
			name = dirName
		}
		if name == "" {
			continue
		}
		skills = append(skills, provider.CommandInfo{
			Name:        name,
			Description: strings.TrimSpace(doc.fields["description"]),
			Kind:        "skill",
			Source:      source,
			Path:        path,
		})
	}
	return skills
}

// readRegularFileLimited reads at most limit bytes from path, ignoring any
// remainder: callers only need the head of a command or skill file. It rejects
// anything that is not a regular file: a FIFO, device, or socket would block
// the read (or produce endless data) and must never stall discovery. The open
// uses O_NONBLOCK so even a FIFO swapped in after a stat cannot hang the
// daemon; non-regular files are rejected from the stat on the open fd.
func readRegularFileLimited(path string, limit int64) ([]byte, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("read %s: invalid limit %d", path, limit)
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("read %s: not a regular file", path)
	}
	return io.ReadAll(io.LimitReader(file, limit))
}

// --- markdown frontmatter ------------------------------------------------

// slashDoc is a markdown file's optional YAML frontmatter plus its body.
type slashDoc struct {
	fields map[string]string
	body   string
}

// parseSlashDoc splits a leading `--- ... ---` block from the body. It only
// understands flat `key: value` frontmatter, which is all commands and skills
// use. Files without frontmatter keep their full content as the body.
func parseSlashDoc(content string) slashDoc {
	doc := slashDoc{fields: make(map[string]string), body: content}
	text := strings.TrimPrefix(content, "\ufeff")
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || frontmatterDelimiter(lines[0]) != "---" {
		return doc
	}

	end := -1
	for i := 1; i < len(lines); i++ {
		switch frontmatterDelimiter(lines[i]) {
		case "---", "...":
			end = i
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return doc
	}

	for _, line := range lines[1:end] {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Indented lines belong to nested YAML structures we do not use.
		if line[0] == ' ' || line[0] == '\t' {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" {
			continue
		}
		doc.fields[key] = yamlScalar(value)
	}
	doc.body = strings.TrimLeft(strings.Join(lines[end+1:], "\n"), "\r\n")
	return doc
}

// frontmatterDelimiter reports whether a line is a frontmatter fence.
func frontmatterDelimiter(line string) string {
	return strings.TrimSpace(strings.TrimRight(line, "\r"))
}

// yamlScalar strips surrounding quotes from a value.
func yamlScalar(value string) string {
	scalar := strings.TrimSpace(value)
	if len(scalar) >= 2 {
		first, last := scalar[0], scalar[len(scalar)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			inner := scalar[1 : len(scalar)-1]
			if first == '"' {
				inner = strings.ReplaceAll(inner, `\"`, `"`)
			} else {
				inner = strings.ReplaceAll(inner, `''`, `'`)
			}
			return inner
		}
	}
	return scalar
}

// --- slash prompt expansion ----------------------------------------------

// expandSlashPrompt replaces a leading /command or /skill token with that
// file's instructions. Native and ACP commands (/goal, /plan, ...) are passed
// through untouched so the provider can interpret them itself.
func expandSlashPrompt(cwd, content string) string {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "/") || len(trimmed) < 2 {
		return content
	}
	token := trimmed[1:]
	end := strings.IndexFunc(token, unicode.IsSpace)
	name := token
	rest := ""
	if end >= 0 {
		name = token[:end]
		rest = strings.TrimSpace(token[end:])
	}
	if name == "" {
		return content
	}

	command, rawBody, ok := findExpandableSlashFile(cwd, name)
	if !ok {
		return content
	}
	body := strings.TrimSpace(rawBody)
	if body == "" {
		return content
	}
	body = capBytes(body, slashInstructionsMaxBytes)

	// Without trailing text, keep the user's original words after the
	// instructions so the intent is never dropped.
	userText := rest
	if userText == "" {
		userText = content
	}

	var builder strings.Builder
	builder.WriteString(`<skill_instructions name="`)
	builder.WriteString(escapeAttr(command.Name))
	builder.WriteString("\">\n")
	builder.WriteString(body)
	builder.WriteString("\n</skill_instructions>\n\n")
	builder.WriteString(userText)
	return builder.String()
}

// findExpandableSlashFile resolves the winning local command or skill for name
// and returns its parsed body from the same read used to identify it, so the
// matched markdown file is never opened twice. Native and fallback ACP commands
// shadow local files just like expandableCommands does; callers leave those
// unexpanded.
func findExpandableSlashFile(cwd, name string) (provider.CommandInfo, string, bool) {
	if _, ok := matchSlashCommand(nativeUICommands(), name); ok {
		return provider.CommandInfo{}, "", false
	}
	if _, ok := matchSlashCommand(fallbackACPCommands(), name); ok {
		return provider.CommandInfo{}, "", false
	}
	if strings.TrimSpace(cwd) != "" {
		if command, body, ok := findSlashCommandInDir(filepath.Join(cwd, ".opencode", "commands"), "project", name); ok {
			return command, body, true
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if command, body, ok := findSlashCommandInDir(filepath.Join(home, ".opencode", "commands"), "user", name); ok {
			return command, body, true
		}
	}
	if strings.TrimSpace(cwd) != "" {
		for _, root := range []string{
			filepath.Join(cwd, ".opencode", "skills"),
			filepath.Join(cwd, ".agents", "skills"),
		} {
			if command, body, ok := findSlashSkillInRoot(root, "project", name); ok {
				return command, body, true
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, root := range []string{
			filepath.Join(home, ".opencode", "skills"),
			filepath.Join(home, ".gemini", ".acp-appdata", "builtin", "skills"),
		} {
			if command, body, ok := findSlashSkillInRoot(root, "user", name); ok {
				return command, body, true
			}
		}
	}
	return provider.CommandInfo{}, "", false
}

func findSlashCommandInDir(dir, source, name string) (provider.CommandInfo, string, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return provider.CommandInfo{}, "", false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		filename := entry.Name()
		if !strings.EqualFold(filepath.Ext(filename), ".md") {
			continue
		}
		commandName := strings.TrimSuffix(filename, filepath.Ext(filename))
		if commandName == "" || !strings.EqualFold(commandName, name) {
			continue
		}
		path := filepath.Join(dir, filename)
		data, err := readRegularFileLimited(path, commandReadMaxBytes)
		if err != nil {
			continue
		}
		doc := parseSlashDoc(string(data))
		return provider.CommandInfo{
			Name:   commandName,
			Kind:   "command",
			Source: source,
			Path:   path,
		}, slashExpansionBody(data, doc), true
	}
	return provider.CommandInfo{}, "", false
}

// slashExpansionBody preserves the historical expansion budget: only the
// first slashInstructionsMaxBytes of the file contribute to the expanded body.
func slashExpansionBody(data []byte, doc slashDoc) string {
	if len(data) <= slashInstructionsMaxBytes {
		return doc.body
	}
	return parseSlashDoc(capBytes(string(data), slashInstructionsMaxBytes)).body
}

func findSlashSkillInRoot(root, source, name string) (provider.CommandInfo, string, bool) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return provider.CommandInfo{}, "", false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirName := entry.Name()
		path := filepath.Join(root, dirName, "SKILL.md")
		data, err := readRegularFileLimited(path, commandReadMaxBytes)
		if err != nil {
			continue
		}
		doc := parseSlashDoc(string(data))
		skillName := strings.TrimSpace(doc.fields["name"])
		if skillName == "" {
			skillName = dirName
		}
		if skillName == "" || !strings.EqualFold(skillName, name) {
			continue
		}
		return provider.CommandInfo{
			Name:   skillName,
			Kind:   "skill",
			Source: source,
			Path:   path,
		}, slashExpansionBody(data, doc), true
	}
	return provider.CommandInfo{}, "", false
}

// matchSlashCommand returns the winning command for name, keeping discovery
// precedence. The caller decides whether that winner is expandable.
func matchSlashCommand(commands []provider.CommandInfo, name string) (provider.CommandInfo, bool) {
	for _, command := range commands {
		if strings.EqualFold(command.Name, name) {
			return command, true
		}
	}
	return provider.CommandInfo{}, false
}

// capBytes trims text to at most limit bytes without splitting a UTF-8 rune.
func capBytes(text string, limit int) string {
	if limit <= 0 || len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

var attributeEscaper = strings.NewReplacer(
	"&", "&amp;",
	`"`, "&quot;",
	"<", "&lt;",
	">", "&gt;",
)

func escapeAttr(value string) string {
	return attributeEscaper.Replace(value)
}

// --- handler -------------------------------------------------------------

func (s *Server) handleCommands(w http.ResponseWriter, r *http.Request) {
	cwd := strings.TrimSpace(r.URL.Query().Get("cwd"))
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	writeJSON(w, http.StatusOK, map[string]any{"commands": s.discoverCommands(cwd)})
}
