package main

import (
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// newClaudeProvider runs Claude Code through its ACP adapter
// (claude-agent-acp, docs/PROTOCOL.md §4). It reuses the generic ACP client:
// the adapter takes no subcommand and no --app-data-dir. Its out-of-band quota
// probe reads Claude Code's stored OAuth login and Anthropic's usage endpoint,
// so limits and plan show up before the first turn and after a restart.
func newClaudeProvider(bin string, idle time.Duration) *provider.ACPProvider {
	return provider.NewACP(provider.ACPConfig{
		Name:         store.ProviderClaude,
		Binary:       bin,
		Args:         []string{},
		NoAppDataDir: true,
		// Full access, like Antigravity: Claude's default "auto" mode lets
		// its own classifier refuse actions the connector never sees.
		SessionMode: envOr("CLAUDE_ACP_MODE", "bypassPermissions"),
		AuthHint:    "Sign in once with `claude-agent-acp --cli auth login --claudeai` (or --console), then retry.",
		IdleTimeout: idle,
		// Each open Claude session is its own ~150 MB Claude Code process:
		// close idle ones and reload them (session/load) on the next turn.
		SessionIdleTimeout: 3 * time.Minute,
		QuotaProbe:         provider.ClaudeQuotaProbe(),
		// Claude keeps sessions on disk: saved ids stay valid across the
		// adapter's idle reap and daemon restarts and resume with
		// session/load; a failed load falls back to the history handoff.
		PersistentSessions: true,
	})
}
