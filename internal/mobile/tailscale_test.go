package mobile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMobileHelperProcess is invoked as a child process by tests that need a
// real executable to probe or supervise.
func TestMobileHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MOBILE_HELPER") != "1" {
		return
	}
	sep := -1
	for i, arg := range os.Args {
		if arg == "--" {
			sep = i
			break
		}
	}
	if sep == -1 || sep+1 >= len(os.Args) {
		os.Exit(2)
	}
	switch os.Args[sep+1] {
	case "status-ok":
		fmt.Print(`{"BackendState":"Running","Self":{"UserID":1,"DNSName":"box.tailnet.ts.net."},"User":{"1":{"LoginName":"owner@example.com"}}}`)
		os.Exit(0)
	case "status-stopped":
		fmt.Print(`{"BackendState":"Stopped","Self":{"DNSName":"box.tailnet.ts.net."}}`)
		os.Exit(0)
	case "status-nodns":
		fmt.Print(`{"BackendState":"Running","Self":{"DNSName":""}}`)
		os.Exit(0)
	case "status-bad":
		fmt.Print("not-json")
		os.Exit(0)
	case "status-fail":
		fmt.Fprintln(os.Stderr, "tailscale daemon unavailable")
		os.Exit(1)
	case "serve-long":
		fmt.Println("Available within your tailnet:")
		serveWaitForInterrupt()
	case "serve-silent":
		serveWaitForInterrupt()
	case "serve-ready-url":
		fmt.Println("Serving at https://box.tailnet.ts.net")
		serveWaitForInterrupt()
	case "serve-consent":
		// The manager interrupts as soon as it reads the link, so the
		// handler must be installed before the link is printed.
		serveWaitForInterrupt("To enable Serve, visit: https://login.tailscale.com/f/serve?node=node123")
	case "serve-ready-then-exit":
		fmt.Println("Available within your tailnet:")
		_, _ = io.Copy(io.Discard, os.Stdin)
		fmt.Fprintln(os.Stderr, "serve bind failed")
		os.Exit(1)
	case "serve-exit":
		fmt.Fprintln(os.Stderr, "serve bind failed")
		os.Exit(1)
	}
	os.Exit(2)
}

func serveWaitForInterrupt(lines ...string) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	for _, line := range lines {
		fmt.Println(line)
	}
	if os.Getenv("MOBILE_HELPER_READY") == "1" {
		f := os.NewFile(3, "ready")
		if f != nil {
			_, _ = f.Write([]byte{1})
			_ = f.Close()
		}
	}
	<-sig
	if path := os.Getenv("MOBILE_HELPER_MARKER"); path != "" {
		_ = os.WriteFile(path, []byte("interrupt"), 0600)
	}
	os.Exit(0)
}

func mobileHelperCommand(ctx context.Context, mode string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMobileHelperProcess$", "--", mode)
	cmd.Env = append(os.Environ(), "GO_WANT_MOBILE_HELPER=1")
	return cmd
}

func TestFindTailscaleBinary(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "tailscale")
	if err := os.WriteFile(file, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	missing := func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }

	t.Run("path lookup wins", func(t *testing.T) {
		got, ok := findTailscaleBinary(
			func(string) (string, error) { return file, nil },
			func(string) (os.FileInfo, error) { t.Fatal("stat should not be called"); return nil, nil },
		)
		if !ok || got != file {
			t.Fatalf("findTailscaleBinary = (%q, %v), want (%q, true)", got, ok, file)
		}
	})

	t.Run("app bundle fallback", func(t *testing.T) {
		var statPath string
		got, ok := findTailscaleBinary(
			func(string) (string, error) { return "", os.ErrNotExist },
			func(path string) (os.FileInfo, error) {
				statPath = path
				return os.Stat(file)
			},
		)
		if !ok || got != tailscaleAppBinary {
			t.Fatalf("findTailscaleBinary = (%q, %v), want (%q, true)", got, ok, tailscaleAppBinary)
		}
		if statPath != tailscaleAppBinary {
			t.Fatalf("stat path = %q, want %q", statPath, tailscaleAppBinary)
		}
	})

	t.Run("directory is not a binary", func(t *testing.T) {
		got, ok := findTailscaleBinary(
			func(string) (string, error) { return "", os.ErrNotExist },
			func(string) (os.FileInfo, error) { return os.Stat(dir) },
		)
		if ok || got != "" {
			t.Fatalf("findTailscaleBinary = (%q, %v), want (\"\", false)", got, ok)
		}
	})

	t.Run("missing", func(t *testing.T) {
		got, ok := findTailscaleBinary(
			func(string) (string, error) { return "", os.ErrNotExist },
			missing,
		)
		if ok || got != "" {
			t.Fatalf("findTailscaleBinary = (%q, %v), want (\"\", false)", got, ok)
		}
	})
}

func TestParseTailscaleStatus(t *testing.T) {
	tests := []struct {
		name        string
		data        string
		wantRunning bool
		wantDNS     string
		wantOwner   string
		wantErr     bool
	}{
		{
			name:        "running trims trailing dot and extracts owner",
			data:        `{"BackendState":"Running","Self":{"UserID":1,"DNSName":"box.tailnet.ts.net."},"User":{"1":{"LoginName":"owner@example.com"},"2":{"LoginName":"other@example.com"}}}`,
			wantRunning: true,
			wantDNS:     "box.tailnet.ts.net",
			wantOwner:   "owner@example.com",
		},
		{
			name:        "owner with numeric key from Self UserID",
			data:        `{"BackendState":"Running","Self":{"UserID":4242,"DNSName":"box.tailnet.ts.net."},"User":{"4242":{"LoginName":"  boss@example.com  "}}}`,
			wantRunning: true,
			wantDNS:     "box.tailnet.ts.net",
			wantOwner:   "boss@example.com",
		},
		{
			name:        "missing User map leaves owner empty",
			data:        `{"BackendState":"Running","Self":{"UserID":1,"DNSName":"box.tailnet.ts.net."}}`,
			wantRunning: true,
			wantDNS:     "box.tailnet.ts.net",
			wantOwner:   "",
		},
		{
			name:        "missing owner entry leaves owner empty",
			data:        `{"BackendState":"Running","Self":{"UserID":1,"DNSName":"box.tailnet.ts.net."},"User":{"2":{"LoginName":"other@example.com"}}}`,
			wantRunning: true,
			wantDNS:     "box.tailnet.ts.net",
			wantOwner:   "",
		},
		{
			name:        "stopped",
			data:        `{"BackendState":"Stopped","Self":{"DNSName":"box.tailnet.ts.net."}}`,
			wantRunning: false,
			wantDNS:     "box.tailnet.ts.net",
		},
		{
			name:    "invalid json",
			data:    `{`,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			running, dns, owner, err := parseTailscaleStatus([]byte(tc.data))
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if running != tc.wantRunning || dns != tc.wantDNS || owner != tc.wantOwner {
				t.Fatalf("got (running=%v, dns=%q, owner=%q), want (%v, %q, %q)",
					running, dns, owner, tc.wantRunning, tc.wantDNS, tc.wantOwner)
			}
		})
	}
}

func TestTailscaleServeArgs(t *testing.T) {
	got := tailscaleServeArgs("7337")
	want := []string{"serve", "--https=443", "http://127.0.0.1:7337"}
	if len(got) != len(want) {
		t.Fatalf("args = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("args = %v, want %v", got, want)
		}
	}
	for _, arg := range got {
		if arg == "--bg" {
			t.Fatalf("args must not include --bg: %v", got)
		}
	}
}

func TestProbeTailscaleSuccess(t *testing.T) {
	var gotName string
	var gotArgs []string
	var remaining time.Duration
	var hasDeadline bool

	cfg := Config{
		LookPath: func(name string) (string, error) {
			if name != "tailscale" {
				t.Fatalf("LookPath(%q), want tailscale", name)
			}
			return "/fake/tailscale", nil
		},
		CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			gotName = name
			gotArgs = append([]string(nil), args...)
			deadline, ok := ctx.Deadline()
			hasDeadline = ok
			if ok {
				remaining = time.Until(deadline)
			}
			return mobileHelperCommand(ctx, "status-ok")
		},
	}
	m := NewManager(cfg)
	info := m.probeTailscale(context.Background())

	if !info.Installed || !info.Running || info.DNSName != "box.tailnet.ts.net" ||
		info.OwnerLogin != "owner@example.com" || info.Error != "" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if gotName != "/fake/tailscale" {
		t.Fatalf("command name = %q, want /fake/tailscale", gotName)
	}
	if strings.Join(gotArgs, " ") != "status --json" {
		t.Fatalf("command args = %v, want [status --json]", gotArgs)
	}
	if !hasDeadline || remaining < 2*time.Second || remaining > tailscaleTimeout+200*time.Millisecond {
		t.Fatalf("probe deadline remaining = %v (hasDeadline=%v), want about %v", remaining, hasDeadline, tailscaleTimeout)
	}
}

func TestProbeTailscaleErrors(t *testing.T) {
	tests := []struct {
		name      string
		cfg       Config
		ctx       func() (context.Context, context.CancelFunc)
		wantError string
		wantInst  bool
		wantRun   bool
		wantDNS   string
	}{
		{
			name: "not installed",
			cfg: Config{
				LookPath: func(string) (string, error) { return "", os.ErrNotExist },
				Stat:     func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			},
			wantError: "not installed",
			wantInst:  false,
		},
		{
			name: "status stopped",
			cfg: Config{
				LookPath: func(string) (string, error) { return "/fake/tailscale", nil },
				CommandContext: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
					return mobileHelperCommand(ctx, "status-stopped")
				},
			},
			wantInst: true,
			wantRun:  false,
			wantDNS:  "box.tailnet.ts.net",
		},
		{
			name: "invalid json",
			cfg: Config{
				LookPath: func(string) (string, error) { return "/fake/tailscale", nil },
				CommandContext: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
					return mobileHelperCommand(ctx, "status-bad")
				},
			},
			wantError: "parse tailscale status",
			wantInst:  true,
		},
		{
			name: "command fails with stderr",
			cfg: Config{
				LookPath: func(string) (string, error) { return "/fake/tailscale", nil },
				CommandContext: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
					return mobileHelperCommand(ctx, "status-fail")
				},
			},
			wantError: "tailscale daemon unavailable",
			wantInst:  true,
		},
		{
			name: "canceled context",
			cfg: Config{
				LookPath: func(string) (string, error) { return "/fake/tailscale", nil },
				CommandContext: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
					return mobileHelperCommand(ctx, "status-ok")
				},
			},
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, func() {}
			},
			wantError: "context canceled",
			wantInst:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.ctx != nil {
				var cancel context.CancelFunc
				ctx, cancel = tc.ctx()
				defer cancel()
			}
			m := NewManager(tc.cfg)
			info := m.probeTailscale(ctx)
			if info.Installed != tc.wantInst || info.Running != tc.wantRun || info.DNSName != tc.wantDNS {
				t.Fatalf("info = %+v, want installed=%v running=%v dns=%q", info, tc.wantInst, tc.wantRun, tc.wantDNS)
			}
			if tc.wantError != "" && !strings.Contains(info.Error, tc.wantError) {
				t.Fatalf("error = %q, want contains %q", info.Error, tc.wantError)
			}
			if tc.wantError == "" && info.Error != "" {
				t.Fatalf("unexpected error: %q", info.Error)
			}
		})
	}

	t.Run("errors.As exit error sanity", func(t *testing.T) {
		// Keep errors import used if table changes; verifies ExitError shape.
		cmd := mobileHelperCommand(context.Background(), "status-fail")
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("expected *exec.ExitError, got %v", err)
		}
	})
}

func TestCappedBuffer(t *testing.T) {
	b := newCappedBuffer(5)
	n, err := b.Write([]byte("hello world"))
	if err != nil || n != 11 {
		t.Fatalf("Write = (%d, %v), want (11, nil)", n, err)
	}
	if got := b.String(); got != "hello" {
		t.Fatalf("String() = %q, want hello", got)
	}
	select {
	case <-b.Written():
	default:
		t.Fatal("Write did not signal Written()")
	}
	_, _ = b.Write([]byte("!"))
	if got := b.String(); got != "hello" {
		t.Fatalf("String() after cap = %q, want hello", got)
	}
	select {
	case <-b.Written():
	default:
		t.Fatal("Write at cap did not signal Written()")
	}
	select {
	case <-b.Written():
		t.Fatal("spurious second notification")
	default:
	}
}

func TestFindTailscaleConsentURL(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want string
	}{
		{
			name: "plain url",
			out:  "To enable Serve, visit: https://login.tailscale.com/f/serve?node=abc123\n",
			want: "https://login.tailscale.com/f/serve?node=abc123",
		},
		{
			name: "url with trailing punctuation and ansi",
			out:  "\x1b[1mEnable at https://login.tailscale.com/f/serve?node=xyz.\x1b[0m",
			want: "https://login.tailscale.com/f/serve?node=xyz",
		},
		{
			name: "no consent url",
			out:  "Available within your tailnet:\nhttps://box.tailnet.ts.net",
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := findTailscaleConsentURL(tc.out); got != tc.want {
				t.Fatalf("findTailscaleConsentURL(%q) = %q, want %q", tc.out, got, tc.want)
			}
		})
	}
}

func TestTailscaleDisableStopsShellWrapperGrandchild(t *testing.T) {
	// Mirrors macOS /usr/local/bin/tailscale, which is a /bin/sh wrapper without
	// `exec`: the shell forks the real binary as a grandchild inheriting stdout
	// and stderr. Signaling only the wrapper PID leaves the grandchild running
	// and blocks cmd.Wait() forever on the open pipe.
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readyR.Close()

	marker := filepath.Join(t.TempDir(), "grandchild-interrupt")
	wrapper := filepath.Join(t.TempDir(), "tailscale-wrapper.sh")
	script := fmt.Sprintf("#!/bin/sh\n%q -test.run=^TestMobileHelperProcess$ -- serve-long\n", os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	m := NewManager(Config{
		ListenAddr:  "127.0.0.1:7337",
		DetectLANIP: func() string { return "" },
		LookPath:    func(string) (string, error) { return wrapper, nil },
		CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if len(args) > 0 && args[0] == "status" {
				return mobileHelperCommand(ctx, "status-ok")
			}
			cmd := exec.CommandContext(ctx, "/bin/sh", wrapper)
			cmd.Env = append(os.Environ(),
				"GO_WANT_MOBILE_HELPER=1",
				"MOBILE_HELPER_READY=1",
				"MOBILE_HELPER_MARKER="+marker,
			)
			cmd.ExtraFiles = []*os.File{readyW}
			return cmd
		},
	})

	st, err := m.Enable(context.Background(), ModeTailscale)
	if err != nil {
		t.Fatalf("Enable(tailscale) error: %v", err)
	}
	_ = readyW.Close()
	if !st.Enabled || st.Mode != ModeTailscale {
		t.Fatalf("unexpected enabled status: %+v", st)
	}

	// Wait deterministically until the grandchild has installed its SIGINT handler.
	readyDone := make(chan error, 1)
	go func() {
		var b [1]byte
		_, rerr := readyR.Read(b[:])
		readyDone <- rerr
	}()
	select {
	case rerr := <-readyDone:
		if rerr != nil {
			t.Fatalf("ready pipe read: %v", rerr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for wrapper grandchild readiness")
	}

	// Disable must deliver SIGINT to the process group and return promptly.
	disabledDone := make(chan Status, 1)
	go func() {
		disabledDone <- m.Disable()
	}()
	select {
	case st = <-disabledDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Disable() hung waiting on wrapper grandchild")
	}
	if st.Enabled || st.Mode != ModeOff {
		t.Fatalf("after Disable: %+v", st)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "interrupt" {
		t.Fatalf("grandchild did not receive SIGINT: data=%q err=%v", string(data), err)
	}
}
