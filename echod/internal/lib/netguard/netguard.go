// Package netguard keeps a connection the daemon makes for somebody else's address off the device
// itself: loopback, its own addresses, link-local and multicast. The rule is applied to the address
// actually dialed, so it holds whatever the name was, whatever DNS answered and after any redirect.
package netguard

import (
	"fmt"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

// Refused is whether a connection to ip is refused; a variable for the tests. An address that does not
// parse is refused too.
var Refused = func(ip net.IP) bool {
	return ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || OwnIP(ip)
}

// OwnIP is whether ip is one of the device's own addresses, read at each connection; not knowing them,
// every address is taken for its own.
var OwnIP = func(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// LocalPrefixes returns the device's own on-link interface prefixes (including global IPv6 LAN
// subnets); a variable for tests and panel builds.
var LocalPrefixes = interfacePrefixes

var (
	ifacePrefixesMu    sync.Mutex
	ifacePrefixesAt    time.Time
	ifacePrefixesCache []netip.Prefix
)

func interfacePrefixes() []netip.Prefix {
	ifacePrefixesMu.Lock()
	defer ifacePrefixesMu.Unlock()
	if time.Since(ifacePrefixesAt) < 30*time.Second {
		return ifacePrefixesCache
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ifacePrefixesCache
	}
	var out []netip.Prefix
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet == nil {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipNet.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		ones, bits := ipNet.Mask.Size()
		if ones <= 0 || ones > bits {
			continue
		}
		if (ip.Is4() && ones < 8) || (ip.Is6() && ones < 16) {
			continue
		}
		if p, err := ip.Prefix(ones); err == nil {
			out = append(out, p)
		}
	}
	ifacePrefixesCache = out
	ifacePrefixesAt = time.Now()
	return out
}

// OnLink reports whether a falls inside one of the device's own on-link interface prefixes (such
// as a home router's global IPv6 /64 prefix).
func OnLink(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() {
		return false
	}
	for _, p := range LocalPrefixes() {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Dialer makes connections that are refused, as they are made, when Refused says so for the address
// dialed. Control runs after the name is resolved, once per address tried.
func Dialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout: timeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if Refused(net.ParseIP(host)) {
				return fmt.Errorf("the device may not reach %s", host)
			}
			return nil
		},
	}
}
