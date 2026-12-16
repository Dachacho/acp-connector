package mobile

import (
	"errors"
	"net"
	"net/http"
	"testing"
)

func TestIsPrivateLANIPv4(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{"10.0.0.1", true},
		{"10.255.255.254", true},
		{"172.16.0.1", true},
		{"172.31.255.254", true},
		{"172.32.0.1", false},
		{"172.15.255.255", false},
		{"192.168.0.1", true},
		{"192.168.255.254", true},
		{"192.169.0.1", false},
		{"100.64.0.1", false},
		{"100.127.255.254", false},
		{"100.128.0.1", false},
		{"169.254.1.1", false},
		{"127.0.0.1", false},
		{"8.8.8.8", false},
		{"::1", false},
		{"fd00::1", false},
	}
	for _, tc := range tests {
		ip := net.ParseIP(tc.ip)
		if got := isPrivateLANIPv4(ip); got != tc.want {
			t.Errorf("isPrivateLANIPv4(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
	if isPrivateLANIPv4(nil) {
		t.Error("isPrivateLANIPv4(nil) = true, want false")
	}
}

func ipNetAddr(t *testing.T, cidr string) net.Addr {
	t.Helper()
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	ipnet.IP = ip
	return ipnet
}

func TestDetectLANIPSelection(t *testing.T) {
	tests := []struct {
		name    string
		ifaces  []net.Interface
		addrs   map[string][]net.Addr
		fail    map[string]bool
		listErr error
		want    string
	}{
		{
			name: "skips unusable and prefers en0 192.168",
			ifaces: []net.Interface{
				{Name: "lo0", Flags: net.FlagUp | net.FlagLoopback},
				{Name: "utun3", Flags: net.FlagUp},
				{Name: "bridge0", Flags: net.FlagUp},
				{Name: "en2", Flags: 0},
				{Name: "en1", Flags: net.FlagUp},
				{Name: "en0", Flags: net.FlagUp},
				{Name: "en4", Flags: net.FlagUp},
			},
			addrs: map[string][]net.Addr{
				"lo0":     {ipNetAddr(t, "127.0.0.1/8")},
				"utun3":   {ipNetAddr(t, "100.101.102.103/32")},
				"bridge0": {ipNetAddr(t, "169.254.10.2/16")},
				"en2":     {ipNetAddr(t, "192.168.2.2/24")},
				"en1":     {ipNetAddr(t, "10.1.2.3/8")},
				"en0":     {ipNetAddr(t, "192.168.1.20/24"), ipNetAddr(t, "fd00::5/64")},
				"en4":     {ipNetAddr(t, "172.20.1.5/16")},
			},
			want: "192.168.1.20",
		},
		{
			name: "prefers en0 among plain private addresses",
			ifaces: []net.Interface{
				{Name: "en1", Flags: net.FlagUp},
				{Name: "en0", Flags: net.FlagUp},
			},
			addrs: map[string][]net.Addr{
				"en1": {ipNetAddr(t, "10.0.0.6/8")},
				"en0": {ipNetAddr(t, "10.0.0.5/8")},
			},
			want: "10.0.0.5",
		},
		{
			name: "accepts ip addr form and skips erroring interface",
			ifaces: []net.Interface{
				{Name: "en1", Flags: net.FlagUp},
				{Name: "en0", Flags: net.FlagUp},
			},
			addrs: map[string][]net.Addr{
				"en0": {&net.IPAddr{IP: net.ParseIP("192.168.7.9")}},
			},
			fail: map[string]bool{"en1": true},
			want: "192.168.7.9",
		},
		{
			name: "no usable address",
			ifaces: []net.Interface{
				{Name: "en0", Flags: net.FlagUp},
			},
			addrs: map[string][]net.Addr{
				"en0": {ipNetAddr(t, "8.8.8.8/32"), ipNetAddr(t, "169.254.1.2/16"), ipNetAddr(t, "100.64.1.2/10")},
			},
			want: "",
		},
		{
			name:    "interface listing error",
			listErr: errors.New("boom"),
			want:    "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := detectLANIP(
				func() ([]net.Interface, error) { return tc.ifaces, tc.listErr },
				func(iface net.Interface) ([]net.Addr, error) {
					if tc.fail[iface.Name] {
						return nil, errors.New("addrs failed")
					}
					return tc.addrs[iface.Name], nil
				},
			)
			if got != tc.want {
				t.Fatalf("detectLANIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLANHTTPServerBoundsSlowClients(t *testing.T) {
	srv := newLANHTTPServer(http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 || srv.MaxHeaderBytes <= 0 {
		t.Fatalf("LAN server limits = header %v read %v idle %v maxHeader %d, want all set",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout, srv.MaxHeaderBytes)
	}
	if srv.WriteTimeout != 0 {
		t.Fatalf("LAN WriteTimeout = %v, want 0 so SSE streams stay open", srv.WriteTimeout)
	}
}
