package main

import (
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
)

// Claude sessions live on disk, so the daemon must not clear saved claude
// session ids at startup (main.go clears only non-persistent providers);
// session/load resumes them with Claude's native context.
func TestClaudeProviderKeepsSessionsAcrossRestart(t *testing.T) {
	p := newClaudeProvider("/nonexistent/claude-agent-acp", time.Minute)
	defer p.Close()
	if !provider.CapabilitiesOf(p).PersistentSessions {
		t.Fatal("claude provider must report PersistentSessions before its first spawn")
	}
	if p.Name() != "claude" {
		t.Fatalf("name = %q", p.Name())
	}
}
