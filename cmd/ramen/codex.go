package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"
)

const bundledCodex = "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"

func codexBinary() string {
	// The ChatGPT app's bundled CLI only exists on macOS. Elsewhere (say, a
	// Linux VM that mounts the Mac's /Applications) it would not run.
	bundle := ""
	if runtime.GOOS == "darwin" {
		bundle = bundledCodex
	}
	return selectCodex(os.Getenv("CODEX_BIN"), "codex", bundle)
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

// codexVersionTimeout bounds `codex --version`. A cold Node start on a busy
// machine can take seconds; timing out silently picks the older binary.
const codexVersionTimeout = 5 * time.Second

func codexVersion(binary string) []int {
	ctx, cancel := context.WithTimeout(context.Background(), codexVersionTimeout)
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
