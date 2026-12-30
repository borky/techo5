//go:build !dot && !panel

package video

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/lib/netguard"
)

func TestAudioFallbackArgsAreMinimalAndBounded(t *testing.T) {
	pa := audioPipeArgs()
	for _, want := range []string{"-threads", "1", "-protocol_whitelist", "pipe", "-vn", "-sn", "-dn", "-f", "s16le", "pipe:3"} {
		if !slices.Contains(pa, want) {
			t.Errorf("audioPipeArgs missing %q: %v", want, pa)
		}
	}
	if slices.Contains(pa, "-re") {
		t.Errorf("audioPipeArgs should not pass -re: %v", pa)
	}

	ha := audioHLSArgs("https://radio.example/live.m3u8", false, "")
	for _, want := range []string{"-threads", "1", "-user_agent", "-live_start_index", "-3", "-vn", "-sn", "-dn", "-f", "s16le", "pipe:3"} {
		if !slices.Contains(ha, want) {
			t.Errorf("audioHLSArgs missing %q: %v", want, ha)
		}
	}

	_, argv := wrapAudio("/usr/local/bin/techo5-ffmpeg", pa)
	if len(argv) < 2 || !strings.Contains(argv[1], "ulimit -v 196608") || !strings.Contains(argv[1], "oom_score_adj") {
		t.Errorf("wrapAudio missing tight memory limit for techo5-ffmpeg: %v", argv)
	}
	_, sysArgv := wrapAudio("/usr/bin/ffmpeg", pa)
	if len(sysArgv) < 2 || !strings.Contains(sysArgv[1], "ulimit -v 655360") {
		t.Errorf("wrapAudio missing distro ffmpeg virtual limit: %v", sysArgv)
	}
}

func TestFenceAllowsAndClearsOnlyGuardProxyPort(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	closeGuard()
	t.Cleanup(closeGuard)

	wasCred, wasFence, wasIPT, wasNoOwner := decoderCred, fence, iptables, noOwner
	t.Cleanup(func() {
		decoderCred, fence, iptables, noOwner = wasCred, wasFence, wasIPT, wasNoOwner
		clearFenceProxyPort()
	})

	decoderCred = func() (*syscall.Credential, error) { return &syscall.Credential{Uid: 1234, Gid: 1234}, nil }
	fence = func(uint32) error { return nil }
	noOwner = nil
	fenceMu.Lock()
	fenceProxyPort, proxyChainCleaned = 0, false
	fenceMu.Unlock()

	var linked, appended, flushed [][]string
	iptables = func(tool string, args ...string) error {
		if len(args) >= 2 && args[0] == "-C" {
			return fmt.Errorf("not present yet")
		}
		if len(args) >= 2 && args[0] == "-I" {
			linked = append(linked, append([]string{tool}, args...))
		}
		if len(args) >= 2 && args[0] == "-A" {
			appended = append(appended, append([]string{tool}, args...))
		}
		if len(args) >= 2 && args[0] == "-F" {
			flushed = append(flushed, append([]string{tool}, args...))
		}
		return nil
	}

	release := holdAudioGuard()
	proxy, err := audioNetGuard(context.Background(), false, false)
	if err != nil {
		release()
		t.Fatalf("audioNetGuard(internet): %v", err)
	}
	if !strings.HasPrefix(proxy, "http://public:") {
		release()
		t.Fatalf("internet HLS did not get public proxy: %q", proxy)
	}
	if len(linked) != 1 || !slices.Contains(linked[0], fenceProxyChain) {
		release()
		t.Fatalf("expected jump to %s at rule 1, got %v", fenceProxyChain, linked)
	}
	if len(appended) != 1 || !slices.Contains(appended[0], "ACCEPT") || !slices.Contains(appended[0], "127.0.0.1/32") {
		release()
		t.Fatalf("expected narrow loopback proxy port ACCEPT rule in %s, got %v", fenceProxyChain, appended)
	}
	if len(flushed) != 1 || !slices.Contains(flushed[0], fenceProxyChain) {
		release()
		t.Fatalf("expected flush of %s before appending rule, got %v", fenceProxyChain, flushed)
	}
	release()
	if len(flushed) != 2 {
		t.Fatalf("expected second flush of %s on guard close, got %v", fenceProxyChain, flushed)
	}
}

type panickingReader struct{}

func (panickingReader) Read([]byte) (int, error) { panic("hostile reader boom") }

func TestDecodePipeRecoversPanicAndCleanlyExits(t *testing.T) {
	ffPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("system ffmpeg not installed on test host")
	}
	wasPath, wasCred := ffmpegPath, decoderCred
	ffmpegPath = ffPath
	decoderCred = func() (*syscall.Credential, error) { return nil, nil }
	t.Cleanup(func() { ffmpegPath, decoderCred = wasPath, wasCred })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rc, err := audioFallback{}.DecodePipe(ctx, panickingReader{}, "audio/aac")
	if err != nil {
		t.Fatalf("DecodePipe: %v", err)
	}
	_, _ = io.ReadAll(rc)
	_ = rc.Close()
}

func TestAudioFallbackRealFFmpegPipeAACAndHLS(t *testing.T) {
	ffPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("system ffmpeg not installed on test host")
	}
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	// Ensure Video feature is OFF: audio radio fallback must still work.
	if err := config.Set().Video().On(false); err != nil {
		t.Fatal(err)
	}

	wasPath, wasCred := ffmpegPath, decoderCred
	ffmpegPath = ffPath
	decoderCred = func() (*syscall.Credential, error) { return nil, nil }
	t.Cleanup(func() { ffmpegPath, decoderCred = wasPath, wasCred })

	// 1. Generate a 1-second ADTS AAC stream and decode via DecodePipe (zero network).
	aacOut, err := exec.Command(ffPath, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:a", "aac", "-f", "adts", "pipe:1").Output()
	if err != nil || len(aacOut) == 0 {
		t.Skipf("host ffmpeg could not generate ADTS AAC: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rc, err := audioFallback{}.DecodePipe(ctx, bytes.NewReader(aacOut), "audio/aac")
	if err != nil {
		t.Fatalf("DecodePipe: %v", err)
	}
	pcm, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("reading piped AAC PCM: %v", err)
	}
	if len(pcm) < 32*1024 {
		t.Fatalf("decoded only %d bytes of PCM from 1s AAC", len(pcm))
	}

	// 2. Generate a local HLS (.m3u8 + .ts) stream and decode via DecodeHLS with Video.On == false.
	dir := t.TempDir()
	playlist := filepath.Join(dir, "live.m3u8")
	if out, err := exec.Command(ffPath, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-c:a", "aac", "-f", "hls", "-hls_time", "1", playlist).CombinedOutput(); err != nil {
		t.Skipf("host ffmpeg could not generate HLS: %v (%s)", err, string(out))
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	hrc, err := audioFallback{}.DecodeHLS(ctx, srv.URL+"/live.m3u8", true, false)
	if err != nil {
		t.Fatalf("DecodeHLS: %v", err)
	}
	hpcm, err := io.ReadAll(hrc)
	_ = hrc.Close()
	if err != nil {
		t.Fatalf("reading HLS PCM: %v", err)
	}
	if len(hpcm) < 32*1024 {
		t.Fatalf("decoded only %d bytes of PCM from 2s HLS", len(hpcm))
	}

	// 3. Internet HLS (allowHome=false) must route through publicGuardProxy and refuse LAN/loopback
	// even when a master playlist pivots to a variant pointing at a local/LAN server.
	var lanHits atomic.Int32
	lan := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lanHits.Add(1)
		http.Error(w, "should not be reached", http.StatusOK)
	}))
	defer lan.Close()

	// Point publicIPAllowed at default (which refuses 127.0.0.1 / RFC1918) and confirm ffmpeg
	// cannot reach lan even through DecodeHLS(allowHome=false).
	wasPub := publicIPAllowed
	t.Cleanup(func() { publicIPAllowed = wasPub })
	// Sanity-check default publicIPAllowed rejects RFC1918 and loopback.
	if publicIPAllowed(net.ParseIP("192.168.1.1")) || publicIPAllowed(net.ParseIP("127.0.0.1")) {
		t.Fatal("publicIPAllowed permitted private or loopback IP")
	}
	if !publicIPAllowed(net.ParseIP("203.0.113.7")) {
		t.Fatal("publicIPAllowed refused public IP")
	}

	irc, err := audioFallback{}.DecodeHLS(ctx, lan.URL+"/admin?reboot=1", false, false)
	if err != nil {
		t.Fatalf("DecodeHLS(allowHome=false): %v", err)
	}
	_, _ = io.ReadAll(irc)
	_ = irc.Close()
	if lanHits.Load() != 0 {
		t.Fatalf("internet HLS reached local/LAN server %d times!", lanHits.Load())
	}

	guardMu.Lock()
	runs := audioRuns
	guardMu.Unlock()
	if runs != 0 {
		t.Errorf("audioRuns = %d after Close, want 0", runs)
	}
}

func TestPublicIPAllowedRefusesOnLinkIPv6(t *testing.T) {
	wasPrefixes := netguard.LocalPrefixes
	wasRefused := netguard.Refused
	t.Cleanup(func() {
		netguard.LocalPrefixes = wasPrefixes
		netguard.Refused = wasRefused
	})

	netguard.Refused = func(ip net.IP) bool { return ip == nil || ip.IsLoopback() }
	netguard.LocalPrefixes = func() []netip.Prefix {
		return []netip.Prefix{netip.MustParsePrefix("2a02:db8:1::/64")}
	}

	if publicIPAllowed(net.ParseIP("2a02:db8:1::5")) {
		t.Fatal("publicIPAllowed accepted on-link global IPv6 LAN address")
	}
	if !publicIPAllowed(net.ParseIP("2606:4700::1")) {
		t.Fatal("publicIPAllowed rejected off-link public IPv6 address")
	}
	if publicIPAllowed(net.ParseIP("192.168.1.5")) {
		t.Fatal("publicIPAllowed accepted RFC1918 IPv4 address")
	}
}

// A kernel that refuses the decoder user its own out-of-memory score (e.g. Smart Clock 4.4) must
// not stop the audio fallback wrapper: wrapAudio ignores the child write failure without stderr
// noise, and preferKill sets /proc/<pid>/oom_score_adj from the parent.
func TestAudioFallbackStartsWithoutItsOwnOOMScore(t *testing.T) {
	savedPath, savedCred, savedOOM := ffmpegPath, decoderCred, oomSelf
	t.Cleanup(func() { ffmpegPath, decoderCred, oomSelf = savedPath, savedCred, savedOOM })

	dir := t.TempDir()
	fake := filepath.Join(dir, "fake-ffmpeg")
	script := "#!/bin/sh\ni=0\nwhile [ $i -lt 50 ] && [ \"$(cat /proc/self/oom_score_adj)\" != \"1000\" ]; do sleep 0.1; i=$((i+1)); done\ncat /proc/self/oom_score_adj >&3\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ffmpegPath = fake
	oomSelf = filepath.Join(dir, "missing", "oom_score_adj")
	decoderCred = func() (*syscall.Credential, error) { return nil, nil }

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rc, err := audioFallback{}.DecodePipe(ctx, bytes.NewReader(nil), "")
	if err != nil {
		t.Fatalf("DecodePipe: %v", err)
	}
	out, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil {
		t.Fatalf("ReadAll: %v", readErr)
	}
	if got := strings.TrimSpace(string(out)); got != "1000" {
		t.Errorf("oom_score_adj = %q, want \"1000\"", got)
	}
	if as, ok := rc.(*audioStream); ok {
		if se := strings.TrimSpace(as.d.stderr.all()); se != "" {
			t.Errorf("unexpected stderr: %q", se)
		}
	}
}
