package media

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/netguard"
	"github.com/HuskerMinion/techo5/echod/internal/lib/radiobrowser"
	"github.com/HuskerMinion/techo5/echod/internal/lib/tlsskip"
	"github.com/HuskerMinion/techo5/echod/internal/lib/useragent"
)

// streamClient fetches the streams the device plays itself. Two things differ from Go's default client.
//
// SHOUTcast v1 servers, still behind a good share of internet radio, answer "ICY 200 OK" where HTTP
// says "HTTP/1.0 200 OK", which Go refuses as a malformed response; the first bytes a connection reads
// are put right (icyConn).
//
// A station's address comes from wherever the station came from - Radio Browser, which anyone can add
// to, as well as the setup page - and a redirect takes the device wherever it says. A station on the
// internet may not send it to an address in the home instead: that would be the device making a request
// on a stranger's behalf to something on the network it sits on. A station that is on the home network
// to begin with, one typed on the setup page, can redirect within it.
//
// And every request names the device (useragent): some station networks give Go's own User-Agent a
// short clip and then nothing (#730). The transport sets it, so the requests redirects make carry it
// too.
var streamClient = &http.Client{
	Transport: useragent.Transport(tlsskip.Wrap(&http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           icyDial,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	})),
	CheckRedirect: streamCheckRedirect,
}

// publicStreamClient is streamClient with a dedicated transport and connection pool that refuses
// non-public / home-network peers on every dial, so public-only requests can never reuse an idle
// connection opened to a private or on-link peer.
var publicStreamClient = &http.Client{
	Transport: useragent.Transport(tlsskip.Wrap(&http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           publicIcyDial,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	})),
	CheckRedirect: streamCheckRedirect,
}

func streamCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	ctx := req.Context()
	g := peerGuardFrom(ctx)
	if g != nil {
		if p, _ := http.ProxyFromEnvironment(req); p != nil {
			g.markProxied()
		}
	}
	targetHome, _, targetResolved := classifyHost(ctx, req.URL.Hostname())
	var allViaHome bool
	if g != nil && g.hasPeerEvidence() {
		// When real (non-proxied) TCP peers answered every prior hop, trust the actual connected
		// peers: a dual-stack home server reached over its private IPv4 really served the redirect,
		// while a mixed-DNS or rebinding attacker on a public IP has hadPublic() == true.
		allViaHome = g.allPeersHome()
	} else {
		allViaHome = g == nil || !g.hadPublic()
		if allViaHome {
			for _, prev := range via {
				if !allInHomeContext(ctx, prev.URL.Hostname()) {
					allViaHome = false
					break
				}
			}
		}
	}
	if targetHome && !allViaHome {
		// Refuse redirecting into the home network if any prior hop connected to a public
		// address or had a hostname not strictly on the home network (blocks internet -> home,
		// home -> internet -> home, mixed-DNS records, and DNS rebinding).
		return errors.New("a station on the internet redirected to an address on the home network")
	}
	if g != nil && (!allViaHome || (targetResolved && !targetHome)) {
		// Once any hop leaves the home network (or resolves strictly outside home), enforce
		// public-only dialing on that hop and every subsequent redirect so it cannot dial a
		// private/rebound IP. Dual-stack or slow/unresolved home targets reached from a home hop
		// keep private dialing allowed; if the dialed peer turns out to be public, GotConn enables
		// public-only mode for all later hops.
		g.requirePublic()
	}
	return nil
}

// lookupHostIPs resolves host to IPs; a variable for tests.
var lookupHostIPs = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// addrInHome reports whether a is a non-public address (RFC1918, loopback, link-local, ULA, etc.)
// or falls inside one of the device's own on-link interface prefixes (e.g. a home router's global
// IPv6 /64 prefix).
func addrInHome(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() {
		return false
	}
	return !radiobrowser.PublicAddr(a) || netguard.OnLink(a)
}

func normalizeHost(host string) string {
	h := strings.TrimSpace(host)
	h = strings.TrimSuffix(h, ".")
	return strings.ToLower(h)
}

func isLocalHostName(h string) bool {
	return h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".localhost")
}

// classifyHost resolves host at most once (bounded by ctx, capped at 2s per DNS lookup) and reports:
//   - anyHome: at least one resolved address is on the home network / on-link
//   - allHome: every resolved address is on the home network / on-link
//   - resolved: classification succeeded (false on empty host, canceled ctx, or lookup error/empty)
func classifyHost(ctx context.Context, host string) (anyHome, allHome, resolved bool) {
	h := normalizeHost(host)
	if h == "" {
		return false, false, false
	}
	if isLocalHostName(h) {
		return true, true, true
	}
	if a, err := netip.ParseAddr(h); err == nil {
		home := addrInHome(a)
		return home, home, true
	}
	if ctx.Err() != nil {
		return false, false, false
	}
	lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addrs, err := lookupHostIPs(lctx, h)
	if err != nil || len(addrs) == 0 {
		return false, false, false
	}
	allHome = true
	for _, a := range addrs {
		if addrInHome(a) {
			anyHome = true
		} else {
			allHome = false
		}
	}
	return anyHome, allHome, true
}

// inHomeContext reports whether host resolves to ANY home/on-link address (bounded by ctx, capped
// at 2s per DNS lookup). Use this predicate when deciding whether to REFUSE a target from an
// internet station (so a hostname with mixed public + private DNS records is still blocked as a
// target).
func inHomeContext(ctx context.Context, host string) bool {
	anyHome, _, _ := classifyHost(ctx, host)
	return anyHome
}

// allInHomeContext reports whether host is strictly on the home network: a local name, a
// private/on-link literal IP, or a hostname whose resolved addresses are ALL home/on-link (lookup
// failure or empty result returns false). Use this predicate when GRANTING home trust for DNS-based
// checks (DecodeHLS allowHome and non-peer-verified redirect/playlist hops) so an attacker cannot
// publish a mixed public + private DNS record to gain LAN access.
func allInHomeContext(ctx context.Context, host string) bool {
	_, allHome, resolved := classifyHost(ctx, host)
	return resolved && allHome
}

type peerGuardKey struct{}

// peerGuard tracks the actual peer IP addresses dialed during an HTTP request (including redirects)
// via httptrace.GotConn and dynamically enforces public-only dialing once any hop leaves the home
// network, defeating DNS rebinding and pooled-connection reuse while still allowing dual-stack home
// servers reached over their private IP to redirect or serve playlists within the LAN.
type peerGuard struct {
	mu         sync.Mutex
	publicOnly bool
	sawHome    bool
	sawPublic  bool
	proxied    bool
}

func attachPeerGuard(ctx context.Context, publicOnly bool) (context.Context, *peerGuard) {
	g := &peerGuard{publicOnly: publicOnly}
	ctx = context.WithValue(ctx, peerGuardKey{}, g)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			g.recordConn(info.Conn)
		},
	})
	return ctx, g
}

func peerGuardFrom(ctx context.Context) *peerGuard {
	g, _ := ctx.Value(peerGuardKey{}).(*peerGuard)
	return g
}

func (g *peerGuard) recordConn(c net.Conn) {
	var addr net.Addr
	if c != nil {
		addr = c.RemoteAddr()
	}
	if remoteAddrIsPublic(addr) {
		g.mu.Lock()
		g.sawPublic = true
		g.publicOnly = true
		g.mu.Unlock()
		return
	}
	g.mu.Lock()
	block := g.publicOnly
	if !g.proxied {
		g.sawHome = true
	}
	g.mu.Unlock()
	if block && c != nil {
		// Refuse reused pooled connections to a home/on-link peer when publicOnly is active.
		_ = c.Close()
	}
}

func (g *peerGuard) markProxied() {
	g.mu.Lock()
	g.proxied = true
	g.sawHome = false
	g.mu.Unlock()
}

func (g *peerGuard) requirePublic() {
	g.mu.Lock()
	g.publicOnly = true
	g.mu.Unlock()
}

func (g *peerGuard) isPublicOnly() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.publicOnly
}

func (g *peerGuard) hadPublic() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sawPublic
}

func (g *peerGuard) hasPeerEvidence() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.proxied && (g.sawHome || g.sawPublic)
}

func (g *peerGuard) allPeersHome() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.proxied && g.sawHome && !g.sawPublic
}

func remoteAddrIsPublic(addr net.Addr) bool {
	if addr == nil {
		return true
	}
	var a netip.Addr
	if tc, ok := addr.(*net.TCPAddr); ok && tc != nil {
		if ip, ok := netip.AddrFromSlice(tc.IP); ok {
			a = ip.Unmap()
		}
	}
	if !a.IsValid() {
		host, _, err := net.SplitHostPort(addr.String())
		if err != nil {
			return true
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return true
		}
		a = ip.Unmap()
	}
	return !addrInHome(a)
}

func isPublicOnly(ctx context.Context) bool {
	if g := peerGuardFrom(ctx); g != nil && g.isPublicOnly() {
		return true
	}
	return false
}

// guardedClient is streamClient for an address a program on the device chose, an add-on's: no proxy,
// and a dialer that refuses, as it connects, the device itself, loopback and link-local (netguard),
// whatever the name resolved to and wherever a redirect led. An add-on reaching services on the
// device's loopback through its speaker would be the device fetching for it what it may not fetch
// itself. The rest of the home network stays reachable: that is where its media servers are.
var guardedClient = &http.Client{
	Transport: useragent.Transport(tlsskip.Wrap(&http.Transport{
		DialContext:           guardedDial,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          2,
		IdleConnTimeout:       30 * time.Second,
	})),
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return errors.New("a redirect to an address that is not http or https")
		}
		return nil
	},
}

func guardedDial(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := netguard.Dialer(15*time.Second).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return &icyConn{Conn: c}, nil
}

func icyDial(ctx context.Context, network, addr string) (net.Conn, error) {
	return icyDialWith(ctx, network, addr, isPublicOnly(ctx))
}

func publicIcyDial(ctx context.Context, network, addr string) (net.Conn, error) {
	return icyDialWith(ctx, network, addr, true)
}

func icyDialWith(ctx context.Context, network, addr string, publicOnly bool) (net.Conn, error) {
	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if publicOnly {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			a, err := netip.ParseAddr(host)
			if err != nil || addrInHome(a) || netguard.Refused(net.ParseIP(host)) {
				return fmt.Errorf("a station on the internet resolved to a non-public address")
			}
			return nil
		}
	}
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return &icyConn{Conn: c}, nil
}

// icyConn reads a connection, turning an "ICY " status line into "HTTP/1.0 ". Only the first bytes are
// looked at; everything after passes through untouched, TLS included (whose first bytes are never
// "ICY ").
type icyConn struct {
	net.Conn
	checked bool
	pending []byte
}

func (c *icyConn) Read(p []byte) (int, error) {
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		return n, nil
	}
	n, err := c.Conn.Read(p)
	if c.checked || n == 0 {
		return n, err
	}
	c.checked = true
	if n >= 4 && string(p[:4]) == "ICY " {
		fixed := append([]byte("HTTP/1.0 "), p[4:n]...)
		m := copy(p, fixed)
		c.pending = fixed[m:]
		return m, err
	}
	return n, err
}
