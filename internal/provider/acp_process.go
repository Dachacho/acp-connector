package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

var errNoProcess = errors.New("acp: process not started")

// acpInitializeResult is the subset of the initialize response needed to
// negotiate optional agent features. ACP agents duplicate capability fields in
// camelCase and snake_case (docs/PROTOCOL.md §2.3); accept either.
type acpInitializeResult struct {
	AgentCapabilities      acpAgentCapabilities `json:"agentCapabilities"`
	AgentCapabilitiesSnake acpAgentCapabilities `json:"agent_capabilities"`
}

type acpAgentCapabilities struct {
	LoadSession              *bool                  `json:"loadSession"`
	LoadSessionSnake         *bool                  `json:"load_session"`
	PromptCapabilities       acpPromptCapabilities  `json:"promptCapabilities"`
	PromptCapabilitiesSnake  acpPromptCapabilities  `json:"prompt_capabilities"`
	MCPCapabilities          acpMCPCapabilities     `json:"mcpCapabilities"`
	MCPCapabilitiesSnake     acpMCPCapabilities     `json:"mcp_capabilities"`
	SessionCapabilities      acpSessionCapabilities `json:"sessionCapabilities"`
	SessionCapabilitiesSnake acpSessionCapabilities `json:"session_capabilities"`
}

type acpSessionCapabilities struct {
	Close json.RawMessage `json:"close"`
}

type acpPromptCapabilities struct {
	Image *bool `json:"image"`
}

type acpMCPCapabilities struct {
	HTTP *bool `json:"http"`
}

func firstBool(values ...*bool) *bool {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

func (a acpAgentCapabilities) applyTo(caps *Capabilities) {
	if v := firstBool(a.MCPCapabilities.HTTP, a.MCPCapabilitiesSnake.HTTP); v != nil {
		caps.SupportsMCP = *v
	}
	if v := firstBool(a.PromptCapabilities.Image, a.PromptCapabilitiesSnake.Image); v != nil {
		caps.SupportsImages = *v
	}
	if v := firstBool(a.LoadSession, a.LoadSessionSnake); v != nil {
		caps.SupportsSessionLoad = *v
	}
}

func (r acpInitializeResult) applyCapabilities(base Capabilities) Capabilities {
	caps := base
	// Snake_case fills any omitted fields; camelCase wins when both exist.
	r.AgentCapabilitiesSnake.applyTo(&caps)
	r.AgentCapabilities.applyTo(&caps)
	// camelCase wins at both nesting levels; the first spelling present decides.
	for _, closeRaw := range []json.RawMessage{
		r.AgentCapabilities.SessionCapabilities.Close,
		r.AgentCapabilities.SessionCapabilitiesSnake.Close,
		r.AgentCapabilitiesSnake.SessionCapabilities.Close,
		r.AgentCapabilitiesSnake.SessionCapabilitiesSnake.Close,
	} {
		if len(closeRaw) > 0 {
			caps.SupportsSessionClose = string(closeRaw) != "null" && string(closeRaw) != "false"
			break
		}
	}
	return caps
}

func (o *ACPProvider) beginTurn() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return errProviderClosed
	}
	o.activeTurns++
	if o.idleTimer != nil {
		o.idleTimer.Stop()
		o.idleTimer = nil
	}
	return nil
}

func (o *ACPProvider) endTurn() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.activeTurns > 0 {
		o.activeTurns--
	}
	if o.activeTurns == 0 && !o.closed && o.transport != nil && o.cfg.IdleTimeout > 0 {
		if o.idleTimer != nil {
			o.idleTimer.Stop()
		}
		o.idleTimer = time.AfterFunc(o.cfg.IdleTimeout, o.reap)
	}
}

func (o *ACPProvider) reap() {
	// Serialize with ensureStarted: the killed child's --app-data-dir must be
	// fully released before a new process may reuse it.
	o.startMu.Lock()
	o.mu.Lock()
	if o.closed || o.activeTurns > 0 || o.transport == nil {
		o.idleTimer = nil
		o.mu.Unlock()
		o.startMu.Unlock()
		return
	}
	transport := o.transport
	o.transport = nil
	o.initialized = false
	o.caps = o.baseCaps()
	dead := sessionKeys(o.sessions)
	o.sessions = make(map[string]string)
	o.sessionCost = make(map[string]float64)
	o.stopSessionTimersLocked()
	o.modelCache = nil
	// Forget the current process handle so its readLoop's exit is not treated
	// as an unexpected death (OnReap already fired below).
	o.procDone = nil
	o.transportGen++
	o.idleTimer = nil
	onReap := o.cfg.OnReap
	o.mu.Unlock()

	killTransport(transport)
	o.startMu.Unlock()
	if onReap != nil {
		onReap(dead)
	}
}

func sessionKeys(sessions map[string]string) []string {
	ids := make([]string, 0, len(sessions))
	for id := range sessions {
		ids = append(ids, id)
	}
	return ids
}

func (o *ACPProvider) ensureStarted(ctx context.Context) error {
	o.startMu.Lock()
	defer o.startMu.Unlock()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return errProviderClosed
	}
	if o.transport != nil && o.initialized {
		o.mu.Unlock()
		return nil
	}
	needSpawn := o.transport == nil
	o.mu.Unlock()

	if needSpawn {
		// spawnLocked releases o.mu around CommandFactory so a slow
		// subprocess launch never blocks other provider operations.
		if err := o.spawnLocked(); err != nil {
			return err
		}
	}

	var result json.RawMessage
	if err := o.call(ctx, "initialize", initializeParams(), &result); err != nil {
		return fmt.Errorf("acp: initialize: %w", err)
	}

	caps := o.baseCaps()
	if len(result) > 0 {
		var parsed acpInitializeResult
		if err := json.Unmarshal(result, &parsed); err == nil {
			caps = parsed.applyCapabilities(caps)
		}
	}

	o.mu.Lock()
	closed := o.closed
	if !closed {
		o.initialized = true
		o.caps = caps
	}
	o.mu.Unlock()
	if closed {
		return errProviderClosed
	}
	return nil
}

// spawnLocked starts the child process, a dedicated process watcher, and the
// reader goroutine. The caller must hold o.startMu (which serializes startup
// with reap); o.mu is acquired internally and released across CommandFactory
// so a slow subprocess spawn cannot stall unrelated provider operations.
func (o *ACPProvider) spawnLocked() error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return errProviderClosed
	}
	o.mu.Unlock()

	transport, err := o.cfg.CommandFactory()
	if err != nil {
		return fmt.Errorf("acp: start process: %w", err)
	}
	if transport == nil || transport.Stdin == nil || transport.Stdout == nil {
		if transport != nil {
			killTransport(transport)
		}
		return errors.New("acp: command factory returned an invalid transport")
	}

	done := make(chan struct{})
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		killTransport(transport)
		return errProviderClosed
	}
	o.transport = transport
	o.initialized = false
	o.caps = o.baseCaps()
	o.procDone = done
	o.transportGen++
	gen := o.transportGen

	var exitOnce sync.Once
	exited := func() {
		exitOnce.Do(func() { o.transportExited(done, gen) })
	}

	// The watcher may not clear pending requests until the reader has drained
	// the final record: the process can exit immediately after writing the
	// prompt response, and clearing first would turn a successful turn into
	// "process exited".
	readDone := make(chan struct{})
	o.wg.Add(1)
	go o.readLoop(transport, func() {
		close(readDone)
		exited()
	})
	if transport.Wait != nil {
		// Wait() runs in its own goroutine for the whole process lifetime, so a
		// crashed child is always reaped (no <defunct>) even when the reader
		// stops first.
		o.wg.Add(1)
		go func() {
			defer o.wg.Done()
			_ = transport.Wait()
			drainTimer := time.NewTimer(acpReadDrainWait)
			defer drainTimer.Stop()
			select {
			case <-readDone:
			case <-drainTimer.C:
				// A descendant that inherited stdout can keep the pipe open.
				// Do not let that hang shutdown forever.
			}
			exited()
		}()
	}
	o.mu.Unlock()
	return nil
}

func killTransport(t *ACPTransport) {
	if t == nil {
		return
	}
	if t.Stdin != nil {
		_ = t.Stdin.Close()
	}
	// Closing the read end unblocks a reader whose child (or a descendant that
	// inherited stdout) refuses to exit. It is only called on shutdown/reap or
	// after the reader has already stopped, so it cannot truncate a live turn.
	if t.Stdout != nil {
		_ = t.Stdout.Close()
	}
	if t.Kill != nil {
		_ = t.Kill()
	}
}

func defaultACPWorkDir() string {
	// Home keeps the relative --gemini-dir default (`.gemini`) and the agent's
	// app data stable no matter where the daemon was launched from. Falling
	// back to the user cache keeps a missing HOME from failing the spawn.
	if home := acpHomeDir(); home != "" {
		return home
	}
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		// TMPDIR is shared across users, so the fallback name carries the uid
		// to keep another local user from pre-creating the directory.
		return filepath.Join(os.TempDir(), fmt.Sprintf("ramen-%d", os.Getuid()))
	}
	return filepath.Join(base, "ramen", "acp")
}

// acpHomeDir returns the user's home directory, or "" when it is unset.
func acpHomeDir() string {
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return home
	}
	return ""
}

// ensurePrivateWorkDir creates dir for a non-home fallback workdir and makes
// sure it is a real directory owned by this user, then restricts it to 0700.
// A symlink or a directory owned by someone else at a predictable path is an
// error, never something to chmod or run an agent inside.
func ensurePrivateWorkDir(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return fmt.Errorf("acp: create work dir parent: %w", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("acp: create work dir: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("acp: stat work dir: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("acp: work dir %s is not a real directory", dir)
	}
	// Re-open without following links and act on the descriptor so the
	// ownership check and chmod cannot be redirected by a swapped path.
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("acp: open work dir %s: %w", dir, err)
	}
	defer func() { _ = syscall.Close(fd) }()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("acp: stat work dir %s: %w", dir, err)
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("acp: work dir %s is owned by uid %d, not %d", dir, st.Uid, os.Getuid())
	}
	if err := syscall.Fchmod(fd, 0o700); err != nil {
		return fmt.Errorf("acp: chmod work dir %s: %w", dir, err)
	}
	return nil
}

func defaultACPCommandFactory(cfg ACPConfig) func() (*ACPTransport, error) {
	var binaryMu sync.Mutex
	var cachedBinary string
	return func() (*ACPTransport, error) {
		binary := cfg.Binary
		if binary == "" {
			// Cache only a non-empty resolved path so installing the binary
			// later does not require restarting the daemon.
			binaryMu.Lock()
			binary = cachedBinary
			if binary == "" {
				if found := cfg.DetectBinary(); found != "" {
					cachedBinary = found
					binary = found
				}
			}
			binaryMu.Unlock()
		}
		if binary == "" {
			if cfg.InstallHint != "" {
				return nil, errors.New(cfg.InstallHint)
			}
			return nil, fmt.Errorf("%s: no agent binary found (set ACPConfig.Binary)", cfg.Name)
		}
		appData := cfg.AppDataDir
		if appData == "" {
			appData = defaultACPAppDataDir
		}
		if !cfg.NoAppDataDir && filepath.IsAbs(appData) {
			return nil, fmt.Errorf("acp: --app-data-dir must be relative, got %q", appData)
		}
		workDir := cfg.WorkDir
		if workDir == "" {
			workDir = defaultACPWorkDir()
		}
		if workDir == acpHomeDir() {
			// $HOME keeps its existing permissions; only fallback dirs are private.
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				return nil, fmt.Errorf("acp: create work dir: %w", err)
			}
		} else if err := ensurePrivateWorkDir(workDir); err != nil {
			return nil, err
		}

		args := append([]string{}, cfg.Args...)
		if !cfg.NoAppDataDir {
			args = append(args, "--app-data-dir", appData)
		}

		cmd := exec.Command(binary, args...)
		// Node-based agents (claude-agent-acp) use `#!/usr/bin/env node`; a
		// launchd or GUI start may lack the nvm/Homebrew bin dir on PATH, and
		// node is installed next to its global npm bins.
		// An explicit Env keeps the daemon's inherited PWD, so restate it
		// (exec dedups to the last value).
		cmd.Env = append(prependPath(sanitizedEnv(os.Environ()), filepath.Dir(binary)), "PWD="+workDir)
		// Run in a stable directory so --app-data-dir never lands in whatever
		// CWD the daemon was launched from (launchd, a test runner, /).
		cmd.Dir = workDir
		// Own process group: killing the child also reaches any workers it
		// spawned (--process-per-session).
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

		// Use explicit os.Pipe files rather than StdinPipe/StdoutPipe. cmd.Wait
		// closes the parent ends of the latter, and waiting concurrently with
		// the reader (which the process watcher must do) can truncate the final
		// NDJSON record. With explicit pipes the child's exit is the only thing
		// that closes the write end, so the reader drains every byte first.
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("acp: stdin pipe: %w", err)
		}
		stdoutR, stdoutW, err := os.Pipe()
		if err != nil {
			_ = stdinR.Close()
			_ = stdinW.Close()
			return nil, fmt.Errorf("acp: stdout pipe: %w", err)
		}
		cmd.Stdin = stdinR
		cmd.Stdout = stdoutW
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			_ = stdinR.Close()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			return nil, fmt.Errorf("acp: start %s: %w", binary, err)
		}
		// The child owns its duplicated ends now.
		_ = stdinR.Close()
		_ = stdoutW.Close()

		// Reap the process once, for its whole lifetime: a crash must never
		// leave a <defunct> child behind. Kill waits on this instead of calling
		// Wait a second time.
		waitDone := make(chan struct{})
		var waitErr error
		go func() {
			waitErr = cmd.Wait()
			close(waitDone)
		}()

		var killOne sync.Once
		kill := func() error {
			var killErr error
			killOne.Do(func() {
				_ = stdinW.Close()
				select {
				case <-waitDone:
					// Already exited and reaped; do not signal a pid that may
					// have been reused.
					killErr = waitErr
					return
				default:
				}
				if cmd.Process == nil {
					return
				}
				pid := cmd.Process.Pid
				_ = syscall.Kill(-pid, syscall.SIGTERM)
				termTimer := time.NewTimer(2 * time.Second)
				defer termTimer.Stop()
				select {
				case <-waitDone:
					killErr = waitErr
				case <-termTimer.C:
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					<-waitDone
					killErr = waitErr
				}
			})
			return killErr
		}

		return &ACPTransport{
			Stdin:  stdinW,
			Stdout: stdoutR,
			Kill:   kill,
			Wait: func() error {
				<-waitDone
				return waitErr
			},
		}, nil
	}
}

// prependPath returns env with dir first on PATH unless it is already listed.
func prependPath(env []string, dir string) []string {
	if dir == "" || dir == "." {
		return env
	}
	out := make([]string, 0, len(env)+1)
	found := false
	for _, kv := range env {
		value, ok := strings.CutPrefix(kv, "PATH=")
		if !ok {
			out = append(out, kv)
			continue
		}
		found = true
		if slices.Contains(filepath.SplitList(value), dir) {
			out = append(out, kv)
		} else {
			out = append(out, "PATH="+dir+string(os.PathListSeparator)+value)
		}
	}
	if !found {
		out = append(out, "PATH="+dir)
	}
	return out
}
