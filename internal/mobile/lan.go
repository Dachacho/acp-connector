package mobile

import "net"

// LANInfo describes whether a usable private LAN address was detected.
type LANInfo struct {
	Available bool   `json:"available"`
	IP        string `json:"ip,omitempty"`
}

// DetectLANIP returns the best private IPv4 LAN address, or an empty string
// when no suitable interface is available.
func DetectLANIP() string {
	return detectLANIP(net.Interfaces, func(iface net.Interface) ([]net.Addr, error) {
		return iface.Addrs()
	})
}

func detectLANIP(listInterfaces func() ([]net.Interface, error), interfaceAddrs func(net.Interface) ([]net.Addr, error)) string {
	ifaces, err := listInterfaces()
	if err != nil {
		return ""
	}

	bestIP := ""
	bestScore := -1
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := interfaceAddrs(iface)
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ip := addrIP(addr)
			if ip == nil || !isPrivateLANIPv4(ip) {
				continue
			}
			score := lanIPScore(iface.Name, ip)
			if score > bestScore {
				bestScore = score
				bestIP = ip.To4().String()
			}
		}
	}
	return bestIP
}

func addrIP(addr net.Addr) net.IP {
	switch a := addr.(type) {
	case *net.IPNet:
		return a.IP
	case *net.IPAddr:
		return a.IP
	default:
		return nil
	}
}

// isPrivateLANIPv4 accepts RFC1918 private IPv4 addresses. Tailscale CGNAT
// (100.64.0.0/10), link-local (169.254.0.0/16), loopback and public addresses
// are rejected.
func isPrivateLANIPv4(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	if v4.IsLoopback() {
		return false
	}
	// Explicitly skip CGNAT and link-local ranges even though they are outside
	// the RFC1918 checks below.
	if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		return false
	}
	if v4[0] == 169 && v4[1] == 254 {
		return false
	}
	switch {
	case v4[0] == 10:
		return true
	case v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31:
		return true
	case v4[0] == 192 && v4[1] == 168:
		return true
	default:
		return false
	}
}

func lanIPScore(ifaceName string, ip net.IP) int {
	score := 0
	v4 := ip.To4()
	if v4 != nil && v4[0] == 192 && v4[1] == 168 {
		score += 2
	}
	if ifaceName == "en0" {
		score += 2
	}
	return score
}
