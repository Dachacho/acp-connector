package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

var errNoProcess = errors.New("acp: process not started")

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
	// Serialize with ensureStarted/spawnLocked: the killed child's
	// --app-data-dir must be fully released before a new process may reuse it.
	o.startMu.Lock()
	defer o.startMu.Unlock()

	o.mu.Lock()
	if o.closed || o.activeTurns > 0 || o.transport == nil {
		o.idleTimer = nil
		o.mu.Unlock()
		return
	}
	transport := o.transport
	o.transport = nil
	o.initialized = false
	o.sessions = make(map[string]*acpSession)
	o.modelCache = nil
	// Forget the current process handle so its readLoop's exit is not treated
	// as an unexpected death (OnReap already fired below).
	o.procDone = nil
	o.transportGen++
	o.idleTimer = nil
	o.mu.Unlock()

	killTransport(transport)
	if o.cfg.OnReap != nil {
		o.cfg.OnReap()
	}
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
	if o.transport == nil {
		if err := o.spawnLocked(); err != nil {
			o.mu.Unlock()
			return err
		}
	}
	o.mu.Unlock()

	var result json.RawMessage
	if err := o.call(ctx, "initialize", initializeParams(), &result); err != nil {
		return fmt.Errorf("acp: initialize: %w", err)
	}

	o.mu.Lock()
	closed := o.closed
	if !closed {
		o.initialized = true
	}
	o.mu.Unlock()
	if closed {
		return errProviderClosed
	}
	return nil
}

// spawnLocked starts the child process, a dedicated process watcher, and the
// reader goroutine. The caller must hold o.mu.
func (o *ACPProvider) spawnLocked() error {
	if o.closed {
		return errProviderClosed
	}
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
	o.transport = transport
	o.initialized = false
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
			select {
			case <-readDone:
			case <-time.After(acpReadDrainWait):
				// A descendant that inherited stdout can keep the pipe open.
				// Do not let that hang shutdown forever.
			}
			exited()
		}()
	}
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
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return home
	}
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "acp-connector", "acp")
}

func defaultACPCommandFactory(cfg ACPConfig) func() (*ACPTransport, error) {
	return func() (*ACPTransport, error) {
		binary := cfg.Binary
		if binary == "" {
			binary = DetectACPBinary()
		}
		if binary == "" {
			return nil, errors.New("acp: no antigravity binary found (set ACPConfig.Binary)")
		}
		appData := cfg.AppDataDir
		if appData == "" {
			appData = defaultACPAppDataDir
		}
		if filepath.IsAbs(appData) {
			return nil, fmt.Errorf("acp: --app-data-dir must be relative, got %q", appData)
		}
		workDir := cfg.WorkDir
		if workDir == "" {
			workDir = defaultACPWorkDir()
		}
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return nil, fmt.Errorf("acp: create work dir: %w", err)
		}

		args := append([]string{}, cfg.Args...)
		args = append(args, "--app-data-dir", appData)

		cmd := exec.Command(binary, args...)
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
				select {
				case <-waitDone:
					killErr = waitErr
				case <-time.After(2 * time.Second):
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
