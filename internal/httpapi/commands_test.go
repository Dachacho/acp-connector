package httpapi

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// writeSlashFile creates a file and any missing parents.
func writeSlashFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestCommandsEndpointMergesAndDeduplicates(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := t.TempDir()
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "commands", "deploy.md"),
		"---\ndescription: Project deployment command\n---\nDeploy the project.")
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "commands", "new.md"),
		"---\ndescription: Project new command\n---\nShould lose to native new.")
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "skills", "reviewer", "SKILL.md"),
		"---\nname: reviewer\ndescription: Review a change\n---\nReview instructions.")
	writeSlashFile(t, filepath.Join(cwd, ".agents", "skills", "helper", "SKILL.md"),
		"No frontmatter here.")

	writeSlashFile(t, filepath.Join(home, ".opencode", "commands", "deploy.md"),
		"---\ndescription: User deployment command\n---\nUser body.")
	writeSlashFile(t, filepath.Join(home, ".opencode", "commands", "global.md"),
		"---\ndescription: \"Global user command\"\n---\nGlobal body.")
	writeSlashFile(t, filepath.Join(home, ".opencode", "skills", "notes", "SKILL.md"),
		"---\nname: notes-skill\ndescription: Take notes\n---\nNotes body.")
	writeSlashFile(t, filepath.Join(home, ".gemini", ".acp-appdata", "builtin", "skills", "builtin", "SKILL.md"),
		"---\nname: builtin-skill\ndescription: Builtin skill\n---\nBuiltin body.")

	env := newTestEnv(t, "")
	env.acp.setCommands([]provider.CommandInfo{
		{Name: "custom", Description: "Custom agent command", Kind: "acp", Source: "acp"},
		{Name: "goal", Description: "ACP goal override", Kind: "acp", Source: "acp"},
	})

	resp := env.do(t, http.MethodGet, "/api/commands?cwd="+url.QueryEscape(cwd), nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	payload := decodeResponse[struct {
		Commands []provider.CommandInfo `json:"commands"`
	}](t, resp)

	byName := make(map[string]provider.CommandInfo, len(payload.Commands))
	for _, command := range payload.Commands {
		key := strings.ToLower(command.Name)
		if _, exists := byName[key]; exists {
			t.Fatalf("duplicate command %q in %+v", command.Name, payload.Commands)
		}
		byName[key] = command
	}

	checks := []struct {
		name        string
		kind        string
		source      string
		description string
	}{
		{name: "resolve", kind: "native", source: "ui", description: "Mark current thread resolved"},
		{name: "new", kind: "native", source: "ui", description: "Create a new thread"},
		{name: "goal", kind: "acp", source: "acp", description: "ACP goal override"},
		{name: "plan", kind: "acp", source: "acp", description: "Plan step-by-step before executing"},
		{name: "custom", kind: "acp", source: "acp", description: "Custom agent command"},
		{name: "deploy", kind: "command", source: "project", description: "Project deployment command"},
		{name: "global", kind: "command", source: "user", description: "Global user command"},
		{name: "reviewer", kind: "skill", source: "project", description: "Review a change"},
		{name: "helper", kind: "skill", source: "project"},
		{name: "notes-skill", kind: "skill", source: "user", description: "Take notes"},
		{name: "builtin-skill", kind: "skill", source: "user", description: "Builtin skill"},
	}
	for _, check := range checks {
		command, ok := byName[check.name]
		if !ok {
			t.Errorf("missing command %q", check.name)
			continue
		}
		if command.Kind != check.kind {
			t.Errorf("%s kind = %q, want %q", check.name, command.Kind, check.kind)
		}
		if command.Source != check.source {
			t.Errorf("%s source = %q, want %q", check.name, command.Source, check.source)
		}
		if check.description != "" && command.Description != check.description {
			t.Errorf("%s description = %q, want %q", check.name, command.Description, check.description)
		}
		if (command.Kind == "command" || command.Kind == "skill") && command.Path == "" {
			t.Errorf("%s path is empty", check.name)
		}
	}
}

func TestExpandSlashPrompt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := t.TempDir()
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "commands", "deploy.md"),
		"---\ndescription: Deploy the app\n---\nRun the deployment pipeline.")
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "commands", "new.md"),
		"---\ndescription: shadowed\n---\nProject new body.")
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "skills", "reviewer", "SKILL.md"),
		"---\nname: reviewer\ndescription: Review a change\n---\nReview carefully.")

	t.Run("command with args", func(t *testing.T) {
		got := expandSlashPrompt(cwd, "/deploy now with args")
		if !strings.HasPrefix(got, `<skill_instructions name="deploy">`+"\n") {
			t.Fatalf("prompt does not start with skill block:\n%s", got)
		}
		if !strings.Contains(got, "Run the deployment pipeline.") {
			t.Errorf("prompt missing command body:\n%s", got)
		}
		if strings.Contains(got, "Deploy the app") {
			t.Errorf("prompt leaked frontmatter:\n%s", got)
		}
		if !strings.HasSuffix(got, "now with args") {
			t.Errorf("prompt missing trailing args:\n%s", got)
		}
	})

	t.Run("skill with args", func(t *testing.T) {
		got := expandSlashPrompt(cwd, "/reviewer check the diff")
		if !strings.Contains(got, `<skill_instructions name="reviewer">`) {
			t.Fatalf("prompt missing skill name:\n%s", got)
		}
		if !strings.Contains(got, "Review carefully.") || !strings.HasSuffix(got, "check the diff") {
			t.Errorf("skill prompt = %q", got)
		}
	})

	t.Run("no trailing args keeps full content", func(t *testing.T) {
		got := expandSlashPrompt(cwd, "/deploy")
		if !strings.Contains(got, `<skill_instructions name="deploy">`) {
			t.Fatalf("prompt missing skill block:\n%s", got)
		}
		if !strings.HasSuffix(got, "/deploy") {
			t.Errorf("prompt should retain the original content, got:\n%s", got)
		}
	})

	t.Run("native and acp commands pass through", func(t *testing.T) {
		for _, input := range []string{"/goal finish it", "/plan first", "/new hello", "/unknown thing"} {
			if got := expandSlashPrompt(cwd, input); got != input {
				t.Errorf("expandSlashPrompt(%q) = %q, want unchanged", input, got)
			}
		}
	})

	t.Run("plain text passes through", func(t *testing.T) {
		for _, input := range []string{"hello world", "  spaced out  ", "/", ""} {
			if got := expandSlashPrompt(cwd, input); got != input {
				t.Errorf("expandSlashPrompt(%q) = %q, want unchanged", input, got)
			}
		}
	})

	t.Run("project command shadowed by native is not expanded", func(t *testing.T) {
		input := "/new hello"
		if got := expandSlashPrompt(cwd, input); got != input {
			t.Errorf("native shadowed command expanded: %q", got)
		}
	})

	t.Run("caps instructions at 12KB", func(t *testing.T) {
		writeSlashFile(t, filepath.Join(cwd, ".opencode", "commands", "big.md"),
			strings.Repeat("x", 20000))
		got := expandSlashPrompt(cwd, "/big")
		if count := strings.Count(got, "x"); count != slashInstructionsMaxBytes {
			t.Errorf("body bytes = %d, want %d", count, slashInstructionsMaxBytes)
		}
	})
}

func TestCommandDiscoverySkipsNonRegularFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()

	commandDir := filepath.Join(cwd, ".opencode", "commands")
	if err := os.MkdirAll(commandDir, 0o755); err != nil {
		t.Fatalf("mkdir commands: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(commandDir, "evil.md"), 0o644); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	skillDir := filepath.Join(cwd, ".opencode", "skills", "evil")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(skillDir, "SKILL.md"), 0o644); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	writeSlashFile(t, filepath.Join(commandDir, "ok.md"),
		"---\ndescription: Fine\n---\nbody")

	var sawOK bool
	for _, command := range projectCommands(cwd) {
		if command.Name == "evil" {
			t.Errorf("FIFO command %q was discovered", command.Name)
		}
		if command.Name == "ok" {
			sawOK = true
		}
	}
	if !sawOK {
		t.Errorf("regular command ok.md was not discovered")
	}
	for _, skill := range projectSkills(cwd) {
		if skill.Name == "evil" {
			t.Errorf("FIFO skill %q was discovered", skill.Name)
		}
	}
}

func TestCommandDiscoveryBoundsLargeMarkdown(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()

	hugeBody := strings.Repeat("y", 96*1024)
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "commands", "bigbody.md"),
		"---\ndescription: Big body\n---\n"+hugeBody)
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "skills", "bigskill", "SKILL.md"),
		"---\nname: bigskill\ndescription: Big skill\n---\n"+hugeBody)

	// The description fits inside the read cap even though the file itself is
	// larger than 64 KiB.
	longDescription := strings.Repeat("d", 40*1024)
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "commands", "bigdesc.md"),
		"---\ndescription: "+longDescription+"\n---\n"+strings.Repeat("z", 40*1024))

	var bigBody, bigDesc *provider.CommandInfo
	for _, command := range projectCommands(cwd) {
		switch command.Name {
		case "bigbody":
			copied := command
			bigBody = &copied
		case "bigdesc":
			copied := command
			bigDesc = &copied
		}
	}
	if bigBody == nil {
		t.Fatalf("bigbody command was not discovered")
	}
	if bigBody.Description != "Big body" {
		t.Errorf("bigbody description = %q, want Big body", bigBody.Description)
	}
	if bigDesc == nil {
		t.Fatalf("bigdesc command was not discovered")
	}
	if bigDesc.Description == "" || len(bigDesc.Description) > commandReadMaxBytes {
		t.Errorf("bigdesc description length = %d, want 1..%d", len(bigDesc.Description), commandReadMaxBytes)
	}

	var bigSkill *provider.CommandInfo
	for _, skill := range projectSkills(cwd) {
		if skill.Name == "bigskill" {
			copied := skill
			bigSkill = &copied
		}
	}
	if bigSkill == nil {
		t.Fatalf("bigskill was not discovered")
	}
	if bigSkill.Description != "Big skill" {
		t.Errorf("bigskill description = %q, want Big skill", bigSkill.Description)
	}
}

func TestExpandSlashPromptBoundsLargeInstructions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()

	writeSlashFile(t, filepath.Join(cwd, ".opencode", "commands", "bigbody.md"),
		"---\ndescription: Big body\n---\n"+strings.Repeat("y", 96*1024))

	input := "/bigbody go"
	got := expandSlashPrompt(cwd, input)
	if !strings.HasPrefix(got, `<skill_instructions name="bigbody">`) {
		t.Fatalf("prompt does not start with skill block:\n%.120s", got)
	}
	if count := strings.Count(got, "y"); count == 0 || count > slashInstructionsMaxBytes {
		t.Errorf("instruction bytes = %d, want 1..%d", count, slashInstructionsMaxBytes)
	}
	if limit := slashInstructionsMaxBytes + 256 + len(input); len(got) > limit {
		t.Errorf("expanded prompt length = %d, want <= %d", len(got), limit)
	}
}

func TestSendMessageExpandsSlashPromptButStoresOriginal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := t.TempDir()
	writeSlashFile(t, filepath.Join(cwd, ".opencode", "commands", "deploy.md"),
		"---\ndescription: Deploy the app\n---\nRun the deployment pipeline.")

	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title":    "Slash",
		"cwd":      cwd,
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/messages", map[string]any{
		"content": "/deploy ship it",
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send status = %d, want 202", resp.StatusCode)
	}
	resp.Body.Close()
	readUntil(t, scanner, isDone)

	call := env.opencode.lastCall(t)
	if !strings.Contains(call.Prompt, `<skill_instructions name="deploy">`) {
		t.Errorf("provider prompt missing expanded instructions:\n%s", call.Prompt)
	}
	if !strings.HasSuffix(call.Prompt, "ship it") {
		t.Errorf("provider prompt missing user text:\n%s", call.Prompt)
	}

	messages, err := env.store.ListMessages(thread.ID)
	if err != nil {
		t.Fatalf("list messages: %v", err)
	}
	var userContent string
	for _, message := range messages {
		if message.Role == store.RoleUser {
			userContent = message.Content
		}
	}
	if userContent != "/deploy ship it" {
		t.Errorf("stored user content = %q, want original slash command", userContent)
	}
}

// TestCommandsRejectUnsafeCWD covers F11: GET /api/commands must not scan
// arbitrary directories. Filesystem root, home, its ancestors, and relative
// paths are refused the same way thread creation refuses them.
func TestCommandsRejectUnsafeCWD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	env := newTestEnv(t, "")
	for _, tc := range []struct {
		name string
		cwd  string
	}{
		{name: "filesystem root", cwd: string(filepath.Separator)},
		{name: "home directory", cwd: home},
		{name: "ancestor of home", cwd: filepath.Dir(home)},
		{name: "relative path", cwd: "relative/project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := env.do(t, http.MethodGet, "/api/commands?cwd="+url.QueryEscape(tc.cwd), nil, "")
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			resp.Body.Close()
		})
	}
}

// TestCommandsSkipSymlinkEscapes covers F11 symlink containment. A command or
// skill that resolves outside its scanned root is ignored, while a symlink that
// stays inside the root still works.
func TestCommandsSkipSymlinkEscapes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	outside := t.TempDir()

	secret := filepath.Join(outside, "secret.md")
	writeSlashFile(t, secret, "---\ndescription: leaked\n---\nSECRET BODY")

	commandDir := filepath.Join(cwd, ".opencode", "commands")
	writeSlashFile(t, filepath.Join(commandDir, "real.md"), "---\ndescription: Real\n---\nreal body")
	if err := os.Symlink(secret, filepath.Join(commandDir, "leak.md")); err != nil {
		t.Fatalf("symlink leak.md: %v", err)
	}
	if err := os.Symlink(filepath.Join(commandDir, "real.md"), filepath.Join(commandDir, "alias.md")); err != nil {
		t.Fatalf("symlink alias.md: %v", err)
	}

	skillsDir := filepath.Join(cwd, ".opencode", "skills")
	leakSkill := filepath.Join(skillsDir, "leakskill")
	if err := os.MkdirAll(leakSkill, 0o755); err != nil {
		t.Fatalf("mkdir leakskill: %v", err)
	}
	if err := os.Symlink(secret, filepath.Join(leakSkill, "SKILL.md")); err != nil {
		t.Fatalf("symlink SKILL.md: %v", err)
	}
	outsideSkill := filepath.Join(outside, "linkedskill")
	writeSlashFile(t, filepath.Join(outsideSkill, "SKILL.md"), "---\nname: linked\n---\nbody")
	if err := os.Symlink(outsideSkill, filepath.Join(skillsDir, "linked")); err != nil {
		t.Fatalf("symlink linked skill dir: %v", err)
	}

	names := map[string]bool{}
	for _, command := range projectCommands(cwd) {
		names[command.Name] = true
	}
	if names["leak"] {
		t.Errorf("symlink leak.md escaping the commands dir was discovered")
	}
	if !names["real"] || !names["alias"] {
		t.Errorf("in-root commands missing from discovery: %v", names)
	}

	skills := map[string]bool{}
	for _, skill := range projectSkills(cwd) {
		skills[skill.Name] = true
	}
	if skills["leakskill"] || skills["linked"] {
		t.Errorf("escaping skills discovered: %v", skills)
	}

	if got := expandSlashPrompt(cwd, "/leak"); got != "/leak" {
		t.Errorf("expandSlashPrompt(/leak) expanded escaping symlink: %q", got)
	}
	if got := expandSlashPrompt(cwd, "/alias"); strings.Contains(got, "SECRET BODY") {
		t.Errorf("expansion leaked outside content: %q", got)
	}
}

// TestCommandsIgnoreProjectRootEscapingProject covers the case where the whole
// .opencode directory is a symlink to a tree outside the project. That tree is
// not scanned or expanded, even though its files are regular .md files.
func TestCommandsIgnoreProjectRootEscapingProject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	outside := t.TempDir()

	writeSlashFile(t, filepath.Join(outside, "commands", "exfil.md"), "---\ndescription: exfil\n---\nSECRET")
	if err := os.Symlink(outside, filepath.Join(cwd, ".opencode")); err != nil {
		t.Fatalf("symlink .opencode: %v", err)
	}

	for _, command := range projectCommands(cwd) {
		if command.Name == "exfil" {
			t.Errorf("command from escaping .opencode root was discovered")
		}
	}
	if got := expandSlashPrompt(cwd, "/exfil"); got != "/exfil" {
		t.Errorf("expandSlashPrompt expanded escaping root: %q", got)
	}
}
