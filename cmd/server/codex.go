package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const bundledCodex = "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"

func codexBinary() string {
	return selectCodex(os.Getenv("CODEX_BIN"), "codex", bundledCodex)
}

// The CLI version affects which models the subscription catalog exposes.
func selectCodex(override, name, bundle string) string {
	if override = strings.TrimSpace(override); override != "" {
		path, err := exec.LookPath(override)
		if err != nil {
			return ""
		}
		return path
	}
	path, pathErr := exec.LookPath(name)
	app, appErr := exec.LookPath(bundle)
	if pathErr != nil {
		if appErr != nil {
			return ""
		}
		return app
	}
	if appErr != nil || path == app {
		return path
	}
	if slices.Compare(codexVersion(app), codexVersion(path)) > 0 {
		return app
	}
	return path
}

func codexVersion(binary string) []int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "--version").Output()
	if err != nil {
		return nil
	}
	var major, minor, patch int
	if _, err := fmt.Sscanf(string(out), "codex-cli %d.%d.%d", &major, &minor, &patch); err != nil {
		return nil
	}
	return []int{major, minor, patch}
}
