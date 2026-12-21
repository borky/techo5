//go:build !dot && !panel

package video

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/lib/netguard"
	"github.com/HuskerMinion/techo5/echod/internal/lib/radiobrowser"
	"github.com/HuskerMinion/techo5/echod/internal/lib/tlsskip"
)

// The guard is the fence (fence.go) for a kernel that cannot match a packet to its user: the Spot's
// has no owner match. The decoder is then given a proxy, here in the daemon on loopback, and fetches
// everything through it: every name is resolved and every connection made here, after the redirect
// that led to it and for every part of a playlist, and one to the device itself (loopback, its own
// addresses), link-local or multicast is refused. ffmpeg's http, https (through CONNECT) and HLS all
// take the proxy; the hls demuxer opens nothing but http and https, so no part of a stream leaves it.
//
// It takes only the decoder: a password made at random for this run of the daemon, in the proxy's
// address ffmpeg is given.

var (
	guardMu         sync.Mutex
	guardURL        string
	guardPublicURL  string
	guardGuardedURL string
	guardPort       int
	guardSrv        *http.Server
)

// closeGuard stops the proxy, when Video is turned off: nothing is listening for the decoder while no
// video can play. The next video starts it again, with a new password.
func closeGuard() {
	guardMu.Lock()
	defer guardMu.Unlock()
	closeGuardLocked()
}

func closeGuardLocked() {
	if guardSrv != nil {
		_ = guardSrv.Close()
		guardSrv, guardURL, guardPublicURL, guardGuardedURL, guardPort = nil, "", "", "", 0
		clearFenceProxyPort()
	}
}

// cameraRuns is how many camera decoders are running, under guardMu. A camera view keeps what it has
// when Live camera video is turned off (home.SetCameraLive): the proxy is not closed under its stream,
// which would stall it and have the camera taken for one that cannot stream, but once the last of
// them has ended (holdGuard).
var cameraRuns int

// closeGuardIdle closes the proxy once nothing may use it: neither videos nor live cameras may decode,
// and no camera or audio fallback decoder is still running.
func closeGuardIdle() {
	guardMu.Lock()
	defer guardMu.Unlock()
	if !guardAllowed() && cameraRuns == 0 && audioRuns == 0 {
		closeGuardLocked()
	}
}

// audioRuns is how many audio-only fallback decoders (audio_fork.go) are running, under guardMu.
var audioRuns int

// holdAudioGuard counts an audio fallback decoder about to start, so the proxy can open even when
// Video is turned off and closes again once the last audio fallback decoder exits.
func holdAudioGuard() (release func()) {
	guardMu.Lock()
	audioRuns++
	guardMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			guardMu.Lock()
			audioRuns--
			guardMu.Unlock()
			closeGuardIdle()
		})
	}
}

// holdGuard counts a camera decoder about to start, before it is given the proxy, so the proxy is not
// closed under it; the release it returns is for when it has ended, or never started.
func holdGuard() (release func()) {
	guardMu.Lock()
	cameraRuns++
	guardMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			guardMu.Lock()
			cameraRuns--
			guardMu.Unlock()
			closeGuardIdle()
		})
	}
}

// releaseWhenDone releases a decoder's hold on the proxy once it has ended, however it ends.
func releaseWhenDone(d *decoder, release func()) {
	go func() {
		<-d.done
		release()
	}()
}

// guardProxy is the proxy's address for ffmpeg's -http_proxy, password and all, starting it the first
// time it is wanted (and again later, if it could not be started then).
func guardProxy() (string, error) {
	return guardProxyFor(false)
}

type guardMode int

const (
	guardModeDefault guardMode = iota // home + internet (refuses device/loopback/link-local/multicast)
	guardModePublic                   // public internet only (also refuses RFC1918/CGNAT at dial time)
	guardModeGuarded                  // add-on streams: same dial rules as default, no hostname Info logs
)

func guardProxyFor(forAudio bool) (string, error) {
	u, _, err := guardProxyMode(forAudio, guardModeDefault)
	return u, err
}

func guardProxyMode(forAudio bool, mode guardMode) (string, int, error) {
	guardMu.Lock()
	defer guardMu.Unlock()
	// Under the lock closeGuard takes, after the switch is saved: once Video is off, the proxy either
	// was open and is closed by it, or is not opened again here (unless an audio fallback holds it).
	if !guardAllowed() && !(forAudio && audioRuns > 0) {
		return "", 0, ErrOff
	}
	if guardSrv == nil {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if errors.Is(err, syscall.EADDRNOTAVAIL) {
			// An image from before boot brought loopback up (techo5-lib.sh's t5_wifi_up), or a test daemon
			// run on one: loopback is down, with no 127.0.0.1 on it. Brought up here as well, so the guard
			// works whatever the image; on a current image this is never reached.
			loopbackUp()
			ln, err = net.Listen("tcp", "127.0.0.1:0")
		}
		if err != nil {
			return "", 0, fmt.Errorf("the decoder's proxy: %w", err)
		}
		randPass := func() string {
			var b [16]byte
			_, _ = rand.Read(b[:])
			return hex.EncodeToString(b[:])
		}
		pass, pubPass, guardedPass := randPass(), randPass(), randPass()
		g := &guard{
			auth:        "Basic " + base64.StdEncoding.EncodeToString([]byte("video:"+pass)),
			publicAuth:  "Basic " + base64.StdEncoding.EncodeToString([]byte("public:"+pubPass)),
			guardedAuth: "Basic " + base64.StdEncoding.EncodeToString([]byte("guarded:"+guardedPass)),
		}
		srv := &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = srv.Serve(ln) }()
		addr := ln.Addr().String()
		_, portStr, _ := net.SplitHostPort(addr)
		port, _ := strconv.Atoi(portStr)
		guardSrv = srv
		guardPort = port
		guardURL = "http://video:" + pass + "@" + addr
		guardPublicURL = "http://public:" + pubPass + "@" + addr
		guardGuardedURL = "http://guarded:" + guardedPass + "@" + addr
		slog.Info("video: the decoder fetches through a proxy of the daemon's")
	}
	switch mode {
	case guardModePublic:
		return guardPublicURL, guardPort, nil
	case guardModeGuarded:
		return guardGuardedURL, guardPort, nil
	default:
		return guardURL, guardPort, nil
	}
}

// loopbackUp brings the loopback interface up with its address; a variable for the tests.
var loopbackUp = func() {
	for _, args := range [][]string{{"link", "set", "lo", "up"}, {"addr", "add", "127.0.0.1/8", "dev", "lo"}} {
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			slog.Info("video: bringing loopback up", "ip", args, "err", err, "said", clip(string(out), 200))
		}
	}
}

// guard is the proxy.
type guard struct {
	auth        string
	publicAuth  string
	guardedAuth string
}

// guardDialer makes the guard's connections, refusing one that would reach the device whatever the name
// or the DNS answer that led there: checked as the connection is made.
var guardDialer = netguard.Dialer(10 * time.Second)

// publicIPAllowed reports whether ip is permitted for an internet-only HLS decoder (public internet
// addresses only, refusing RFC1918, CGNAT, loopback, device own IPs, on-link LAN prefixes such as
// global IPv6 /64 subnets, link-local, and multicast); a variable for the tests.
var publicIPAllowed = func(ip net.IP) bool {
	if ip == nil || netguard.Refused(ip) {
		return false
	}
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	return radiobrowser.PublicAddr(a) && !netguard.OnLink(a)
}

// publicDialer refuses every non-public address at TCP connect time, closing variant playlists,
// live refreshes, redirects, and DNS rebinding for internet HLS radio streams.
var publicDialer = &net.Dialer{
	Timeout: 10 * time.Second,
	Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if !publicIPAllowed(net.ParseIP(host)) {
			return fmt.Errorf("an internet stream may not reach %s", host)
		}
		return nil
	},
}

// guardTransport fetches for the decoder, never following a redirect itself: ffmpeg follows it, and its
// next request comes back here to be checked like the first.
var guardTransport = tlsskip.Wrap(&http.Transport{
	Proxy:                 nil,
	DialContext:           guardDialer.DialContext,
	ResponseHeaderTimeout: 15 * time.Second,
	DisableCompression:    true,
	MaxIdleConnsPerHost:   2,
	IdleConnTimeout:       30 * time.Second,
})

// publicTransport is guardTransport using publicDialer for internet-only HLS radio streams.
var publicTransport = tlsskip.Wrap(&http.Transport{
	Proxy:                 nil,
	DialContext:           publicDialer.DialContext,
	ResponseHeaderTimeout: 15 * time.Second,
	DisableCompression:    true,
	MaxIdleConnsPerHost:   2,
	IdleConnTimeout:       30 * time.Second,
})

// hopHeaders are a proxy's own, not passed on.
var hopHeaders = []string{"Proxy-Authorization", "Proxy-Connection", "Connection", "Keep-Alive", "Te", "Trailer",
	"Transfer-Encoding", "Upgrade"}

func (g *guard) authenticate(hdr string) (guardMode, bool) {
	if subtle.ConstantTimeCompare([]byte(hdr), []byte(g.auth)) == 1 {
		return guardModeDefault, true
	}
	if g.publicAuth != "" && subtle.ConstantTimeCompare([]byte(hdr), []byte(g.publicAuth)) == 1 {
		return guardModePublic, true
	}
	if g.guardedAuth != "" && subtle.ConstantTimeCompare([]byte(hdr), []byte(g.guardedAuth)) == 1 {
		return guardModeGuarded, true
	}
	return 0, false
}

func (g *guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mode, ok := g.authenticate(r.Header.Get("Proxy-Authorization"))
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="techo5"`)
		http.Error(w, "proxy authorization required", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		g.tunnel(w, r, mode)
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "an absolute http address is wanted", http.StatusBadRequest)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	tr := guardTransport
	if mode == guardModePublic {
		tr = publicTransport
	}
	resp, err := tr.RoundTrip(out)
	if err != nil {
		if mode == guardModeGuarded {
			slog.Debug("video: guarded decoder fetch was refused or failed")
		} else {
			slog.Info("video: the decoder's fetch was refused or failed", "host", r.URL.Hostname(), "err", err)
		}
		http.Error(w, "refused", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	fl, _ := w.(http.Flusher)
	buf := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

// tunnel is CONNECT, which is how ffmpeg reaches an https address through the guard.
func (g *guard) tunnel(w http.ResponseWriter, r *http.Request, mode guardMode) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	dialer := guardDialer
	if mode == guardModePublic {
		dialer = publicDialer
	}
	up, err := dialer.DialContext(ctx, "tcp", r.Host)
	if err != nil {
		if mode == guardModeGuarded {
			slog.Debug("video: guarded decoder connection was refused or failed")
		} else {
			slog.Info("video: the decoder's connection was refused or failed", "to", r.Host, "err", err)
		}
		http.Error(w, "refused", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "no tunnel", http.StatusInternalServerError)
		return
	}
	down, rw, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	_, _ = down.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	done := make(chan struct{}, 2)
	go func() {
		// What the client sent after its CONNECT and the server read ahead of the hijack goes first.
		if n := rw.Reader.Buffered(); n > 0 {
			b, _ := rw.Reader.Peek(n)
			_, _ = up.Write(b)
		}
		_, _ = io.Copy(up, down)
		done <- struct{}{}
	}()
	go func() { _, _ = io.Copy(down, up); done <- struct{}{} }()
	<-done
	up.Close()
	down.Close()
}

// guardAllowed is whether the decoder may run at all, which the proxy is for: videos may play, or
// cameras are shown live (camera.go). A variable for the tests.
var guardAllowed = func() bool { c := config.Get(); return c.Video.On || c.Home.CameraLive }

// netGuard is how the decoder's network is kept off the device for this run: "" when the kernel fences
// its user (fence.go), else the guard's address for -http_proxy. An error is neither: no decoder. A
// session stopped meanwhile, or Video turned off, gets nothing.
func netGuard(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !guardAllowed() {
		return "", ErrOff
	}
	cred, err := decoderCred()
	if err != nil {
		return "", err
	}
	if cred == nil {
		return "", nil // the tests' stand-in
	}
	ferr := fence(cred.Uid)
	if ferr == nil {
		return "", nil
	}
	p, perr := guardProxy()
	if perr != nil {
		return "", errors.Join(ferr, perr)
	}
	return p, nil
}
