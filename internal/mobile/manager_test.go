package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func fakeLookPath(string) (string, error) { return "/fake/tailscale", nil }

func statusOKCommand(ctx context.Context, _ string, _ ...string) *exec.Cmd {
	return mobileHelperCommand(ctx, "status-ok")
}

func waitReadFull(t *testing.T, r io.Reader, buf []byte) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(r, buf)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("read helper readiness: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for helper readiness")
	}
}

func waitChannel(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for callback")
		return nil
	}
}

func TestManagerStatusProbes(t *testing.T) {
	m := NewManager(Config{
		LookPath:       fakeLookPath,
		CommandContext: statusOKCommand,
		DetectLANIP:    func() string { return "192.168.5.6" },
	})
	st := m.Status(context.Background())
	if st.Enabled || st.Mode != ModeOff || st.URL != "" || st.Error != "" {
		t.Fatalf("unexpected inactive status: %+v", st)
	}
	if !st.Tailscale.Installed || !st.Tailscale.Running || st.Tailscale.DNSName != "box.tailnet.ts.net" ||
		st.Tailscale.OwnerLogin != "owner@example.com" || st.Tailscale.Error != "" {
		t.Fatalf("unexpected tailscale info: %+v", st.Tailscale)
	}
	if !st.LAN.Available || st.LAN.IP != "192.168.5.6" {
		t.Fatalf("unexpected LAN info: %+v", st.LAN)
	}
	if m.Enabled() || m.ActiveTailscaleHost() != "" || m.ActiveTailscaleOwner() != "" {
		t.Fatalf("manager should be inactive")
	}
}

func TestManagerStatusJSONTags(t *testing.T) {
	st := Status{
		Enabled: true,
		Mode:    ModeLAN,
		URL:     "http://192.168.1.2:7337",
		Tailscale: TailscaleInfo{
			Installed: true,
			Running:   true,
			DNSName:   "box.tailnet.ts.net",
		},
		LAN: LANInfo{Available: true, IP: "192.168.1.2"},
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"enabled", "mode", "url", "tailscale", "lan"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("missing json key %q in %s", key, data)
		}
	}
	if _, ok := raw["error"]; ok {
		t.Errorf("error should be omitted when empty: %s", data)
	}
	ts := raw["tailscale"].(map[string]any)
	if _, ok := ts["dnsName"]; !ok {
		t.Errorf("missing tailscale.dnsName in %s", data)
	}
	lan := raw["lan"].(map[string]any)
	if _, ok := lan["ip"]; !ok {
		t.Errorf("missing lan.ip in %s", data)
	}
}

func TestManagerEnableTailscaleAndDisable(t *testing.T) {
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readyR.Close()
	marker := filepath.Join(t.TempDir(), "interrupt")

	var gotServeArgs []string
	cfg := Config{
		ListenAddr: "127.0.0.1:7337",
		LookPath:   fakeLookPath,
		CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if len(args) > 0 && args[0] == "status" {
				return mobileHelperCommand(ctx, "status-ok")
			}
			gotServeArgs = append([]string(nil), args...)
			cmd := mobileHelperCommand(ctx, "serve-long")
			cmd.ExtraFiles = []*os.File{readyW}
			cmd.Env = append(cmd.Env, "MOBILE_HELPER_READY=1", "MOBILE_HELPER_MARKER="+marker)
			return cmd
		},
	}
	m := NewManager(cfg)
	st, err := m.Enable(context.Background(), ModeTailscale)
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if !st.Enabled || st.Mode != ModeTailscale || st.URL != "https://box.tailnet.ts.net" || st.Error != "" {
		t.Fatalf("unexpected enabled status: %+v", st)
	}
	if got := strings.Join(gotServeArgs, " "); got != "serve --https=443 http://127.0.0.1:7337" {
		t.Fatalf("serve args = %q", got)
	}
	if !m.Enabled() || m.ActiveTailscaleHost() != "box.tailnet.ts.net" || m.ActiveTailscaleOwner() != "owner@example.com" {
		t.Fatalf("Enabled=%v ActiveTailscaleHost=%q ActiveTailscaleOwner=%q",
			m.Enabled(), m.ActiveTailscaleHost(), m.ActiveTailscaleOwner())
	}

	_ = readyW.Close()
	waitReadFull(t, readyR, make([]byte, 1))

	st = m.Disable()
	if st.Enabled || st.Mode != ModeOff || st.URL != "" || st.Error != "" {
		t.Fatalf("unexpected disabled status: %+v", st)
	}
	if m.Enabled() || m.ActiveTailscaleHost() != "" || m.ActiveTailscaleOwner() != "" {
		t.Fatalf("manager still active after Disable")
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("serve child did not receive SIGINT: %v", err)
	}
	if string(data) != "interrupt" {
		t.Fatalf("marker = %q, want interrupt", data)
	}
	m.Close()
}

func TestManagerTailscaleUnexpectedExit(t *testing.T) {
	exitR, exitW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer exitR.Close()
	defer exitW.Close()

	exitCh := make(chan error, 1)
	cfg := Config{
		ListenAddr: "127.0.0.1:7337",
		LookPath:   fakeLookPath,
		CommandContext: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			if len(args) > 0 && args[0] == "status" {
				return mobileHelperCommand(ctx, "status-ok")
			}
			cmd := mobileHelperCommand(ctx, "serve-ready-then-exit")
			cmd.Stdin = exitR
			return cmd
		},
		OnServeExit: func(err error) { exitCh <- err },
	}
	m := NewManager(cfg)
	st, err := m.Enable(context.Background(), ModeTailscale)
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if !st.Enabled {
		t.Fatalf("expected initial enabled status: %+v", st)
	}
	if m.ActiveTailscaleOwner() != "owner@example.com" {
		t.Fatalf("ActiveTailscaleOwner = %q", m.ActiveTailscaleOwner())
	}
	if err := exitW.Close(); err != nil {
		t.Fatal(err)
	}

	waitErr := waitChannel(t, exitCh)
	if waitErr == nil {
		t.Fatal("expected unexpected exit to report an error")
	}

	st = m.Status(context.Background())
	if st.Enabled || st.Mode != ModeOff || st.URL != "" {
		t.Fatalf("unexpected status after exit: %+v", st)
	}
	if !strings.Contains(st.Error, "tailscale serve exited unexpectedly") || !strings.Contains(st.Error, "serve bind failed") {
		t.Fatalf("status error = %q", st.Error)
	}
	if m.Enabled() || m.ActiveTailscaleHost() != "" || m.ActiveTailscaleOwner() != "" {
		t.Fatalf("manager should be disabled after child exit")
	}
}

func TestManagerTailscaleEnableErrors(t *testing.T) {
	tests := []struct {
		name    string
		listen  string
		cfg     Config
		wantErr string
	}{
		{
			name:   "not installed",
			listen: "127.0.0.1:7337",
			cfg: Config{
				LookPath: func(string) (string, error) { return "", os.ErrNotExist },
				Stat:     func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			},
			wantErr: "not installed",
		},
		{
			name:   "not running",
			listen: "127.0.0.1:7337",
			cfg: Config{
				LookPath: fakeLookPath,
				CommandContext: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
					return mobileHelperCommand(ctx, "status-stopped")
				},
			},
			wantErr: "not running",
		},
		{
			name:   "missing dns name",
			listen: "127.0.0.1:7337",
			cfg: Config{
				LookPath: fakeLookPath,
				CommandContext: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
					return mobileHelperCommand(ctx, "status-nodns")
				},
			},
			wantErr: "DNS name",
		},
		{
			name:   "status failure",
			listen: "127.0.0.1:7337",
			cfg: Config{
				LookPath: fakeLookPath,
				CommandContext: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
					return mobileHelperCommand(ctx, "status-fail")
				},
			},
			wantErr: "tailscale daemon unavailable",
		},
		{
			name:   "missing listen address",
			listen: "",
			cfg: Config{
				LookPath:       fakeLookPath,
				CommandContext: statusOKCommand,
			},
			wantErr: "listen address",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.ListenAddr = tc.listen
			if tc.cfg.DetectLANIP == nil {
				tc.cfg.DetectLANIP = func() string { return "192.168.1.10" }
			}
			m := NewManager(tc.cfg)
			st, err := m.Enable(context.Background(), ModeTailscale)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Enable error = %v, want contains %q", err, tc.wantErr)
			}
			if st.Enabled || st.Mode != ModeOff || st.URL != "" || !strings.Contains(st.Error, tc.wantErr) {
				t.Fatalf("unexpected failure status: %+v", st)
			}
			if m.Enabled() || m.ActiveTailscaleHost() != "" {
				t.Fatalf("manager should remain disabled")
			}
		})
	}
}

func TestManagerTailscaleServeConsentLink(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "interrupt")
	m := NewManager(Config{
		ListenAddr: "127.0.0.1:7337",
		LookPath:   fakeLookPath,
		CommandContext: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			if len(args) > 0 && args[0] == "status" {
				return mobileHelperCommand(ctx, "status-ok")
			}
			cmd := mobileHelperCommand(ctx, "serve-consent")
			cmd.Env = append(cmd.Env, "MOBILE_HELPER_MARKER="+marker)
			return cmd
		},
	})
	m.tailscaleReadyTimeout = 2 * time.Second

	st, err := m.Enable(context.Background(), ModeTailscale)
	if err == nil {
		t.Fatal("expected Enable to fail with consent link")
	}
	const wantLink = "https://login.tailscale.com/f/serve?node=node123"
	if !strings.Contains(err.Error(), "not enabled on your tailnet") || !strings.Contains(err.Error(), wantLink) {
		t.Fatalf("Enable error = %q, want consent link %q", err, wantLink)
	}
	if st.Enabled || st.Mode != ModeOff || st.URL != "" || !strings.Contains(st.Error, wantLink) {
		t.Fatalf("unexpected failure status: %+v", st)
	}
	if m.Enabled() || m.ActiveTailscaleHost() != "" || m.ActiveTailscaleOwner() != "" {
		t.Fatalf("manager should remain disabled")
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "interrupt" {
		t.Fatalf("consent helper was not stopped: data=%q err=%v", string(data), err)
	}
}

func TestManagerTailscaleServeExitsImmediately(t *testing.T) {
	exitCh := make(chan error, 1)
	m := NewManager(Config{
		ListenAddr: "127.0.0.1:7337",
		LookPath:   fakeLookPath,
		CommandContext: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			if len(args) > 0 && args[0] == "status" {
				return mobileHelperCommand(ctx, "status-ok")
			}
			return mobileHelperCommand(ctx, "serve-exit")
		},
		OnServeExit: func(err error) { exitCh <- err },
	})

	st, err := m.Enable(context.Background(), ModeTailscale)
	if err == nil {
		t.Fatal("expected Enable to fail when serve exits immediately")
	}
	if !strings.Contains(err.Error(), "tailscale serve exited") || !strings.Contains(err.Error(), "serve bind failed") {
		t.Fatalf("Enable error = %q", err)
	}
	if st.Enabled || st.Mode != ModeOff || st.URL != "" || !strings.Contains(st.Error, "tailscale serve exited") {
		t.Fatalf("unexpected failure status: %+v", st)
	}
	if m.Enabled() || m.ActiveTailscaleHost() != "" || m.ActiveTailscaleOwner() != "" {
		t.Fatalf("manager should remain disabled")
	}
	if len(exitCh) != 0 {
		t.Fatal("failed startup must not fire OnServeExit")
	}
}

func TestManagerTailscaleServeReadyOutput(t *testing.T) {
	tests := []struct {
		name     string
		serveArg string
	}{
		{name: "available message", serveArg: "serve-long"},
		{name: "explicit url", serveArg: "serve-ready-url"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(Config{
				ListenAddr: "127.0.0.1:7337",
				LookPath:   fakeLookPath,
				CommandContext: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
					if len(args) > 0 && args[0] == "status" {
						return mobileHelperCommand(ctx, "status-ok")
					}
					return mobileHelperCommand(ctx, tc.serveArg)
				},
			})
			st, err := m.Enable(context.Background(), ModeTailscale)
			if err != nil {
				t.Fatalf("Enable: %v", err)
			}
			if !st.Enabled || st.Mode != ModeTailscale || st.URL != "https://box.tailnet.ts.net" || st.Error != "" {
				t.Fatalf("unexpected enabled status: %+v", st)
			}
			if m.ActiveTailscaleHost() != "box.tailnet.ts.net" || m.ActiveTailscaleOwner() != "owner@example.com" {
				t.Fatalf("host=%q owner=%q", m.ActiveTailscaleHost(), m.ActiveTailscaleOwner())
			}
			st = m.Disable()
			if st.Enabled || st.Mode != ModeOff {
				t.Fatalf("unexpected disabled status: %+v", st)
			}
			m.Close()
		})
	}
}

func TestManagerTailscaleServeReadyTimeout(t *testing.T) {
	m := NewManager(Config{
		ListenAddr: "127.0.0.1:7337",
		LookPath:   fakeLookPath,
		CommandContext: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			if len(args) > 0 && args[0] == "status" {
				return mobileHelperCommand(ctx, "status-ok")
			}
			return mobileHelperCommand(ctx, "serve-silent")
		},
	})
	m.tailscaleReadyTimeout = 20 * time.Millisecond

	st, err := m.Enable(context.Background(), ModeTailscale)
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if !st.Enabled || st.Mode != ModeTailscale || st.URL != "https://box.tailnet.ts.net" {
		t.Fatalf("unexpected enabled status: %+v", st)
	}
	if m.ActiveTailscaleOwner() != "owner@example.com" {
		t.Fatalf("ActiveTailscaleOwner = %q", m.ActiveTailscaleOwner())
	}
	m.Close()
	if m.Enabled() || m.ActiveTailscaleHost() != "" || m.ActiveTailscaleOwner() != "" {
		t.Fatalf("manager still active after Close")
	}
}

func TestManagerLANWildcardReusesPrimaryPort(t *testing.T) {
	for _, listenAddr := range []string{"0.0.0.0:7337", "[::]:7337", ":7337"} {
		t.Run(listenAddr, func(t *testing.T) {
			listenCalled := false
			m := NewManager(Config{
				ListenAddr:  listenAddr,
				DetectLANIP: func() string { return "192.168.1.42" },
				Listen: func(string, string) (net.Listener, error) {
					listenCalled = true
					return nil, errors.New("should not listen")
				},
			})
			st, err := m.Enable(context.Background(), ModeLAN)
			if err != nil {
				t.Fatalf("Enable: %v", err)
			}
			if listenCalled {
				t.Fatal("wildcard ListenAddr must not open a second listener")
			}
			if !st.Enabled || st.Mode != ModeLAN || st.URL != "http://192.168.1.42:7337" {
				t.Fatalf("unexpected status: %+v", st)
			}
			if !st.LAN.Available || st.LAN.IP != "192.168.1.42" {
				t.Fatalf("unexpected LAN info: %+v", st.LAN)
			}
			if !m.Enabled() || m.ActiveTailscaleHost() != "" {
				t.Fatalf("unexpected manager state")
			}
			st = m.Disable()
			if st.Enabled || st.Mode != ModeOff || st.URL != "" || m.Enabled() {
				t.Fatalf("unexpected disabled status: %+v", st)
			}
		})
	}
}

func TestManagerLANOnDemandServer(t *testing.T) {
	m := NewManager(Config{
		ListenAddr:  "127.0.0.1:0",
		DetectLANIP: func() string { return "127.0.0.1" },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("lan-ok"))
		}),
	})
	st, err := m.Enable(context.Background(), ModeLAN)
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if !st.Enabled || st.Mode != ModeLAN || !strings.HasPrefix(st.URL, "http://127.0.0.1:") {
		t.Fatalf("unexpected status: %+v", st)
	}
	u, err := url.Parse(st.URL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Port() == "" || u.Port() == "0" {
		t.Fatalf("bound port missing: %q", st.URL)
	}

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(st.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "lan-ok" {
		t.Fatalf("GET = %d %q, want 200 lan-ok", resp.StatusCode, body)
	}

	st = m.Disable()
	if st.Enabled || st.Mode != ModeOff || st.URL != "" || m.Enabled() {
		t.Fatalf("unexpected disabled status: %+v", st)
	}
	conn, err := net.DialTimeout("tcp", u.Host, time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("LAN listener still accepting after Disable")
	}
}

type trackingListener struct {
	net.Listener
	closed chan struct{}
	once   sync.Once
}

func (l *trackingListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

func TestManagerLANFallsBackWhenPortBusy(t *testing.T) {
	var mu sync.Mutex
	var attempts []string
	var bound *trackingListener

	m := NewManager(Config{
		ListenAddr:  "127.0.0.1:7337",
		DetectLANIP: func() string { return "192.168.1.42" },
		Listen: func(network, address string) (net.Listener, error) {
			mu.Lock()
			attempts = append(attempts, address)
			mu.Unlock()
			if address == "192.168.1.42:7337" {
				return nil, errors.New("address already in use")
			}
			if address != "192.168.1.42:0" {
				return nil, errors.New("unexpected address")
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			bound = &trackingListener{Listener: ln, closed: make(chan struct{})}
			return bound, nil
		},
	})
	st, err := m.Enable(context.Background(), ModeLAN)
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if !strings.HasPrefix(st.URL, "http://192.168.1.42:") {
		t.Fatalf("unexpected URL: %q", st.URL)
	}
	u, err := url.Parse(st.URL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Port() == "" || u.Port() == "7337" || u.Port() == "0" {
		t.Fatalf("expected dynamic bound port, got %q", u.Port())
	}
	mu.Lock()
	gotAttempts := append([]string(nil), attempts...)
	mu.Unlock()
	if strings.Join(gotAttempts, ",") != "192.168.1.42:7337,192.168.1.42:0" {
		t.Fatalf("listen attempts = %v", gotAttempts)
	}
	if bound == nil {
		t.Fatal("fallback listener was not created")
	}

	_ = m.Disable()
	select {
	case <-bound.closed:
	default:
		t.Fatal("fallback listener was not closed by Disable")
	}
}

func TestManagerLANErrors(t *testing.T) {
	t.Run("no LAN IP", func(t *testing.T) {
		m := NewManager(Config{
			ListenAddr:  "0.0.0.0:7337",
			DetectLANIP: func() string { return "" },
		})
		st, err := m.Enable(context.Background(), ModeLAN)
		if err == nil || !strings.Contains(err.Error(), "LAN IP") {
			t.Fatalf("Enable error = %v", err)
		}
		if st.Enabled || st.Mode != ModeOff || st.URL != "" || st.Error == "" {
			t.Fatalf("unexpected status: %+v", st)
		}
	})

	t.Run("invalid listen address", func(t *testing.T) {
		m := NewManager(Config{
			ListenAddr:  "not-an-address",
			DetectLANIP: func() string { return "192.168.1.42" },
		})
		st, err := m.Enable(context.Background(), ModeLAN)
		if err == nil || !strings.Contains(err.Error(), "listen address") {
			t.Fatalf("Enable error = %v", err)
		}
		if st.Enabled || st.Mode != ModeOff {
			t.Fatalf("unexpected status: %+v", st)
		}
	})

	t.Run("listen failures", func(t *testing.T) {
		m := NewManager(Config{
			ListenAddr:  "127.0.0.1:7337",
			DetectLANIP: func() string { return "192.168.1.42" },
			Listen: func(string, string) (net.Listener, error) {
				return nil, errors.New("cannot bind")
			},
		})
		st, err := m.Enable(context.Background(), ModeLAN)
		if err == nil || !strings.Contains(err.Error(), "cannot bind") {
			t.Fatalf("Enable error = %v", err)
		}
		if st.Enabled || st.Error == "" {
			t.Fatalf("unexpected status: %+v", st)
		}
	})
}

func TestManagerEnableSwitchesModes(t *testing.T) {
	t.Run("tailscale to lan stops serve", func(t *testing.T) {
		readyR, readyW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer readyR.Close()
		marker := filepath.Join(t.TempDir(), "interrupt")

		m := NewManager(Config{
			ListenAddr:  "0.0.0.0:7337",
			LookPath:    fakeLookPath,
			DetectLANIP: func() string { return "192.168.1.42" },
			CommandContext: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				if len(args) > 0 && args[0] == "status" {
					return mobileHelperCommand(ctx, "status-ok")
				}
				cmd := mobileHelperCommand(ctx, "serve-long")
				cmd.ExtraFiles = []*os.File{readyW}
				cmd.Env = append(cmd.Env, "MOBILE_HELPER_READY=1", "MOBILE_HELPER_MARKER="+marker)
				return cmd
			},
		})
		if _, err := m.Enable(context.Background(), ModeTailscale); err != nil {
			t.Fatalf("Enable tailscale: %v", err)
		}
		_ = readyW.Close()
		waitReadFull(t, readyR, make([]byte, 1))

		st, err := m.Enable(context.Background(), ModeLAN)
		if err != nil {
			t.Fatalf("Enable lan: %v", err)
		}
		if st.Mode != ModeLAN || st.URL != "http://192.168.1.42:7337" {
			t.Fatalf("unexpected status after switch: %+v", st)
		}
		if m.ActiveTailscaleHost() != "" {
			t.Fatalf("tailscale host still active: %q", m.ActiveTailscaleHost())
		}
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != "interrupt" {
			t.Fatalf("tailscale serve not stopped by switch: data=%q err=%v", data, err)
		}
		m.Close()
	})

	t.Run("lan to tailscale closes lan listener", func(t *testing.T) {
		readyR, readyW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer readyR.Close()

		var bound *trackingListener
		m := NewManager(Config{
			ListenAddr:  "127.0.0.1:7337",
			LookPath:    fakeLookPath,
			DetectLANIP: func() string { return "127.0.0.1" },
			Listen: func(_ string, _ string) (net.Listener, error) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					return nil, err
				}
				bound = &trackingListener{Listener: ln, closed: make(chan struct{})}
				return bound, nil
			},
			CommandContext: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				if len(args) > 0 && args[0] == "status" {
					return mobileHelperCommand(ctx, "status-ok")
				}
				cmd := mobileHelperCommand(ctx, "serve-long")
				cmd.ExtraFiles = []*os.File{readyW}
				cmd.Env = append(cmd.Env, "MOBILE_HELPER_READY=1")
				return cmd
			},
		})
		if _, err := m.Enable(context.Background(), ModeLAN); err != nil {
			t.Fatalf("Enable lan: %v", err)
		}
		if bound == nil {
			t.Fatal("LAN listener was not created")
		}

		st, err := m.Enable(context.Background(), ModeTailscale)
		if err != nil {
			t.Fatalf("Enable tailscale: %v", err)
		}
		if st.Mode != ModeTailscale || st.URL != "https://box.tailnet.ts.net" {
			t.Fatalf("unexpected status after switch: %+v", st)
		}
		select {
		case <-bound.closed:
		default:
			t.Fatal("LAN listener not closed by switch")
		}
		_ = readyW.Close()
		waitReadFull(t, readyR, make([]byte, 1))
		m.Close()
	})
}

func TestManagerEnableOffAndUnknownMode(t *testing.T) {
	m := NewManager(Config{
		ListenAddr:  "0.0.0.0:7337",
		DetectLANIP: func() string { return "192.168.1.42" },
	})
	if _, err := m.Enable(context.Background(), ModeLAN); err != nil {
		t.Fatalf("Enable lan: %v", err)
	}
	st, err := m.Enable(context.Background(), ModeOff)
	if err != nil {
		t.Fatalf("Enable off: %v", err)
	}
	if st.Enabled || st.Mode != ModeOff || st.URL != "" {
		t.Fatalf("unexpected status after ModeOff: %+v", st)
	}

	st, err = m.Enable(context.Background(), "bogus")
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("Enable bogus error = %v", err)
	}
	if st.Enabled || st.Mode != ModeOff || st.Error == "" {
		t.Fatalf("unexpected status after bogus mode: %+v", st)
	}
	m.Close()
	m.Close()
}
