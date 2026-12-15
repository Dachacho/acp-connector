package mobile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	tailscaleAppBinary   = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
	tailscaleTimeout     = 3 * time.Second
	tailscaleStopTimeout = 3 * time.Second
	maxServeOutputBytes  = 4096
)

// TailscaleInfo describes the local Tailscale installation and daemon state.
type TailscaleInfo struct {
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	DNSName   string `json:"dnsName,omitempty"`
	Error     string `json:"error,omitempty"`
}

type tailscaleStatusResponse struct {
	BackendState string `json:"BackendState"`
	Self         struct {
		DNSName string `json:"DNSName"`
	} `json:"Self"`
}

// parseTailscaleStatus extracts the backend state and DNS name from the JSON
// emitted by `tailscale status --json`.
func parseTailscaleStatus(data []byte) (running bool, dnsName string, err error) {
	var resp tailscaleStatusResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return false, "", fmt.Errorf("parse tailscale status: %w", err)
	}
	dnsName = strings.TrimRight(strings.TrimSpace(resp.Self.DNSName), ".")
	return resp.BackendState == "Running", dnsName, nil
}

func findTailscaleBinary(lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) (string, bool) {
	if path, err := lookPath("tailscale"); err == nil && path != "" {
		return path, true
	}
	if info, err := stat(tailscaleAppBinary); err == nil && !info.IsDir() {
		return tailscaleAppBinary, true
	}
	return "", false
}

func tailscaleServeArgs(port string) []string {
	return []string{"serve", "--https=443", "http://127.0.0.1:" + port}
}

// cappedBuffer is a concurrency-safe writer that retains at most max bytes.
// It is shared by a child process's stdout and stderr.
type cappedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newCappedBuffer(max int) *cappedBuffer {
	return &cappedBuffer{max: max}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf) < b.max {
		remain := b.max - len(b.buf)
		if len(p) > remain {
			p = p[:remain]
		}
		b.buf = append(b.buf, p...)
	}
	return n, nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(bytes.Clone(b.buf))
}

type serveProcess struct {
	cmd      *exec.Cmd
	done     chan struct{}
	output   *cappedBuffer
	stopping atomic.Bool
}

// probeTailscale locates the Tailscale binary and runs `tailscale status --json`
// with a bounded timeout.
func (m *Manager) probeTailscale(ctx context.Context) TailscaleInfo {
	bin, ok := findTailscaleBinary(m.lookPath, m.stat)
	if !ok {
		return TailscaleInfo{Installed: false, Error: "tailscale is not installed"}
	}

	probeCtx, cancel := context.WithTimeout(ctx, tailscaleTimeout)
	defer cancel()

	cmd := m.commandContext(probeCtx, bin, "status", "--json")
	out, err := cmd.Output()
	if err != nil {
		msg := err.Error()
		if probeCtx.Err() != nil {
			msg = probeCtx.Err().Error()
		} else {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
					msg = stderr
				}
			}
		}
		return TailscaleInfo{Installed: true, Error: "tailscale status: " + msg}
	}

	running, dnsName, err := parseTailscaleStatus(out)
	if err != nil {
		return TailscaleInfo{Installed: true, Error: err.Error()}
	}
	return TailscaleInfo{
		Installed: true,
		Running:   running,
		DNSName:   dnsName,
	}
}

func (m *Manager) startTailscaleServe(bin, port string) (*serveProcess, error) {
	cmd := m.commandContext(context.Background(), bin, tailscaleServeArgs(port)...)
	out := newCappedBuffer(maxServeOutputBytes)
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start tailscale serve: %w", err)
	}
	return &serveProcess{
		cmd:    cmd,
		done:   make(chan struct{}),
		output: out,
	}, nil
}

func (s *serveProcess) watch(m *Manager) {
	go func() {
		err := s.cmd.Wait()
		close(s.done)
		m.handleServeExit(s, err)
	}()
}

func (s *serveProcess) stop() {
	s.stopping.Store(true)
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(os.Interrupt)
	}
	timer := time.NewTimer(tailscaleStopTimeout)
	defer timer.Stop()
	select {
	case <-s.done:
		return
	case <-timer.C:
	}
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	<-s.done
}

func (m *Manager) handleServeExit(s *serveProcess, err error) {
	m.mu.Lock()
	active := m.ts == s && !s.stopping.Load()
	if active {
		m.ts = nil
		m.enabled = false
		m.mode = ModeOff
		m.url = ""
		m.tailscaleHost = ""
		msg := "tailscale serve exited unexpectedly"
		if err != nil {
			msg += ": " + err.Error()
		}
		if out := strings.TrimSpace(s.output.String()); out != "" {
			msg += ": " + out
		}
		m.lastErr = msg
	}
	m.mu.Unlock()
	if active {
		m.logf("mobile: %s", m.errorValue())
		if m.onServeExit != nil {
			m.onServeExit(err)
		}
	}
}

func (m *Manager) errorValue() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastErr
}
