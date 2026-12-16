package provider

import (
	"slices"
	"testing"
)

func TestSanitizedEnvStripsConnectorSecrets(t *testing.T) {
	env := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/Users/tester",
		"ACP_CONNECTOR_TOKEN=bearer-secret",
		"RAMEN_TOKEN=ramen-secret",
		"OPENCODE_PASSWORD=basic-secret",
		"OPENCODE_PASSWORD_HINT=keep-me",
		"ACP_CONNECTOR_TOKEN_FILE=/keep/me",
		"XOPENCODE_PASSWORD=keep-me-too",
		"GEMINI_API_KEY=agent-key",
		"PWD=/tmp",
	}

	got := sanitizedEnv(env)

	want := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/Users/tester",
		"OPENCODE_PASSWORD_HINT=keep-me",
		"ACP_CONNECTOR_TOKEN_FILE=/keep/me",
		"XOPENCODE_PASSWORD=keep-me-too",
		"GEMINI_API_KEY=agent-key",
		"PWD=/tmp",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("sanitizedEnv = %v, want %v", got, want)
	}
	// The input slice must not be modified in place.
	if env[2] != "ACP_CONNECTOR_TOKEN=bearer-secret" {
		t.Fatalf("sanitizedEnv mutated its input: %q", env[2])
	}
}

func TestSanitizedEnvHandlesEmptyAndEntriesWithoutValues(t *testing.T) {
	if got := sanitizedEnv(nil); len(got) != 0 {
		t.Fatalf("sanitizedEnv(nil) = %v, want empty", got)
	}
	got := sanitizedEnv([]string{"OPENCODE_PASSWORD", "EMPTY="})
	if !slices.Equal(got, []string{"EMPTY="}) {
		t.Fatalf("sanitizedEnv = %v, want [EMPTY=]", got)
	}
}
