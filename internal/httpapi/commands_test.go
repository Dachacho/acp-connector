package httpapi

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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
