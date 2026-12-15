package provider

import (
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// ClaudeACPBinaries are the executable names of the Claude Code ACP adapter,
// newest first: @agentclientprotocol/claude-agent-acp and its deprecated
// @zed-industries/claude-code-acp predecessor.
var ClaudeACPBinaries = []string{"claude-agent-acp", "claude-code-acp"}

// DetectClaudeACPBinary finds the Claude Code ACP adapter on PATH, then in
// the usual global npm bin directories (nvm, Homebrew, ~/.npm-global) that a
// launchd or GUI start does not put on PATH. It returns "" when none exists.
func DetectClaudeACPBinary() string {
	for _, name := range ClaudeACPBinaries {
		if path, err := exec.LookPath(name); err == nil && path != "" {
			return path
		}
	}
	home, _ := os.UserHomeDir()
	var dirs []string
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".volta", "bin"),
			filepath.Join(home, ".bun", "bin"),
		)
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	for _, name := range ClaudeACPBinaries {
		for _, dir := range dirs {
			if isExecutable(filepath.Join(dir, name)) {
				return filepath.Join(dir, name)
			}
		}
		if home != "" {
			if best := newestExecutable(filepath.Join(home, ".nvm", "versions", "node", "*", "bin", name)); best != "" {
				return best
			}
		}
	}
	return ""
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

func newestExecutable(pattern string) string {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return ""
	}
	var best string
	var bestMod time.Time
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			continue
		}
		if best == "" || info.ModTime().After(bestMod) {
			best, bestMod = match, info.ModTime()
		}
	}
	return best
}
