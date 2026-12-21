package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	neturl "net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/speaker"
	"github.com/HuskerMinion/techo5/echod/internal/lib/netguard"
)

func TestParseICYMeta(t *testing.T) {
	cases := []struct {
		in   []byte
		want StreamMeta
		ok   bool
	}{
		{[]byte("StreamTitle='Miles Davis - So What';StreamUrl='';\x00\x00"), StreamMeta{Title: "So What", Artist: "Miles Davis"}, true},
		{[]byte("StreamTitle='Guns N' Roses - Sweet Child O' Mine';"), StreamMeta{Title: "Sweet Child O' Mine", Artist: "Guns N' Roses"}, true},
		{[]byte("StreamTitle='Morning News Update';"), StreamMeta{Title: "Morning News Update"}, true},
		{[]byte("StreamTitle='';\x00\x00"), StreamMeta{}, true},
		{[]byte("StreamUrl='https://example.com';"), StreamMeta{}, false},
		{[]byte("StreamTitle='Bad\x00\x07\tArtist - Good\nTitle';"), StreamMeta{Title: "Good Title", Artist: "Bad Artist"}, true},
		// 120 invalid UTF-8 bytes before StreamTitle must never panic or drift offsets.
		{append(bytes.Repeat([]byte{0xff}, 120), []byte("StreamTitle='Artist - Song';")...), StreamMeta{Title: "Song", Artist: "Artist"}, true},
		// Latin-1 prefix before StreamTitle must not shift offsets.
		{[]byte("StreamUrl='\xe9\xe9';StreamTitle='Artist - Song';"), StreamMeta{Title: "Song", Artist: "Artist"}, true},
		// Windows-1252 / Latin-1 accented title.
		{[]byte("StreamTitle='Beyonc\xe9 - D\xe9j\xe0 Vu';"), StreamMeta{Title: "Déjà Vu", Artist: "Beyoncé"}, true},
	}
	for _, tc := range cases {
		got, ok := parseICYMeta(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseICYMeta(%x) = (%+v, %v), want (%+v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func FuzzParseICYMeta(f *testing.F) {
	f.Add([]byte("StreamTitle='Artist - Song';"))
	f.Add(append(bytes.Repeat([]byte{0xff}, 120), []byte("StreamTitle='x';")...))
	f.Add([]byte("StreamUrl='\xe9\xe9';StreamTitle='Beyonc\xe9 - D\xe9j\xe0 Vu';"))
	f.Add([]byte("STREAMTITLE='No Semicolon'"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = parseICYMeta(data)
	})
}

func icyFrame(meta string) []byte {
	if meta == "" {
		return []byte{0}
	}
	blocks := (len(meta) + 15) / 16
	out := make([]byte, 1+blocks*16)
	out[0] = byte(blocks)
	copy(out[1:], meta)
	return out
}

func TestICYReaderStripsMetadataAndRateLimits(t *testing.T) {
	if _, err := parseICYMetaInt("1"); err == nil {
		t.Fatal("parseICYMetaInt(1) should fail")
	}
	if _, err := parseICYMetaInt("255"); err == nil {
		t.Fatal("parseICYMetaInt(255) should fail")
	}
	if n, err := parseICYMetaInt("256"); err != nil || n != 256 {
		t.Fatalf("parseICYMetaInt(256) = (%d, %v), want (256, nil)", n, err)
	}

	var wire bytes.Buffer
	wire.WriteString("AAAA")
	wire.Write(icyFrame("StreamTitle='Band A - Song 1';"))
	wire.WriteString("BBBB")
	wire.Write(icyFrame("StreamTitle='Band B - Flood 1';"))
	wire.WriteString("CCCC")
	wire.Write(icyFrame("StreamTitle='Band C - Flood 2';"))
	wire.WriteString("DDDD")
	wire.Write(icyFrame("StreamTitle='Band D - Latest';"))
	wire.WriteString("EEEE")

	now := time.Unix(1000, 0)
	var got []StreamMeta
	r := newICYReader(&wire, 4, func(m StreamMeta) { got = append(got, m) })
	r.now = func() time.Time { return now }

	buf := make([]byte, 4)
	var audio bytes.Buffer
	for i := range 5 {
		if i == 4 {
			// Advance past icyMinEmit on the final read: latest coalesced title must be delivered.
			now = now.Add(2 * time.Second)
		}
		n, err := io.ReadFull(r, buf)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		audio.Write(buf[:n])
	}
	if audio.String() != "AAAABBBBCCCCDDDDEEEE" {
		t.Fatalf("audio = %q", audio.String())
	}
	want := []StreamMeta{
		{Artist: "Band A", Title: "Song 1"},
		{Artist: "Band D", Title: "Latest"},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("rate-limited metas = %+v, want %+v", got, want)
	}
}

func TestParsePlaylistsAndHLS(t *testing.T) {
	base, _ := neturl.Parse("https://radio.example/lists/station.pls")

	// PLS with out-of-order File2 / File1 and relative entry.
	pls := "[playlist]\nNumberOfEntries=3\nFile2=http://s2.example/live\nFile1=/stream.mp3\nFile3=file:///etc/passwd\n"
	urls, hls := parsePlaylist([]byte(pls), base)
	if hls {
		t.Fatal("PLS misclassified as HLS")
	}
	if len(urls) != 2 || urls[0] != "https://radio.example/stream.mp3" || urls[1] != "http://s2.example/live" {
		t.Fatalf("PLS urls = %v", urls)
	}

	// M3U stream playlist (non-HLS).
	m3u := "\xEF\xBB\xBF#EXTM3U\n#EXTINF:-1,Jazz FM\nhttps://s1.example/jazz.ogg\n"
	urls, hls = parsePlaylist([]byte(m3u), base)
	if hls || len(urls) != 1 || urls[0] != "https://s1.example/jazz.ogg" {
		t.Fatalf("M3U = (%v, hls=%v)", urls, hls)
	}

	// Unlabelled plain-URL playlist (empty or application/octet-stream Content-Type).
	if !looksLikePlaylist([]byte("https://s1.example/live.mp3\n"), "") {
		t.Error("unlabelled plain URL playlist was not recognized")
	}
	if !looksLikePlaylist([]byte("http://s1.example/live.mp3\n"), "application/octet-stream") {
		t.Error("octet-stream plain URL playlist was not recognized")
	}

	// XSPF playlist.
	xspf := `<?xml version="1.0" encoding="UTF-8"?><playlist version="1"><trackList><track><location>https://s1.example/x.opus</location></track></trackList></playlist>`
	urls, hls = parsePlaylist([]byte(xspf), base)
	if hls || len(urls) != 1 || urls[0] != "https://s1.example/x.opus" {
		t.Fatalf("XSPF = (%v, hls=%v)", urls, hls)
	}

	// HLS playlist must NOT be unwrapped as M3U.
	m3u8 := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg001.aac\n"
	urls, hls = parsePlaylist([]byte(m3u8), base)
	if !hls || len(urls) != 0 {
		t.Fatalf("HLS = (%v, hls=%v), want hls=true", urls, hls)
	}
}

func TestHLSPointsHomeDeduplicatesAndHonorsCancel(t *testing.T) {
	ctx := context.Background()
	base, _ := neturl.Parse("https://203.0.113.5/live/index.m3u8")
	if hlsPointsHome(ctx, []byte("#EXTM3U\n#EXT-X-VERSION:3\nseg1.ts\n"), base) {
		t.Error("public relative HLS flagged as home")
	}
	if !hlsPointsHome(ctx, []byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"http://192.168.1.1/key\"\nseg1.ts\n"), base) {
		t.Error("private EXT-X-KEY URI not flagged as home")
	}
	// Non-ASCII characters whose Unicode uppercasing changes byte length must not shift offsets or panic.
	if !hlsPointsHome(ctx, []byte("#EXTM3U\n#EXT-X-MEDIA:NAME=\"\u0587\u0587\u0587\u0587\u0587\",URI=\"http://192.168.1.1/sub.m3u8\"\n"), base) {
		t.Error("private EXT-X-MEDIA URI after multi-byte non-ASCII text not flagged as home")
	}
	if !hlsPointsHome(ctx, []byte("#EXTM3U\n#EXT-X-VERSION:3\nhttp://127.0.0.1:8080/seg.ts\n"), base) {
		t.Error("loopback segment URI not flagged as home")
	}

	// A canceled context must return immediately even on a large playlist of unresolvable hosts.
	var big bytes.Buffer
	big.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	for i := range 200 {
		fmt.Fprintf(&big, "http://host-%d.invalid/seg.ts\n", i)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_ = hlsPointsHome(cctx, big.Bytes(), base)
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("hlsPointsHome did not abort on canceled context (%s)", time.Since(start))
	}
}

func TestPlaylistRedactsTokensAndFallsBackPastHangingEntry(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	wasTimeout := playlistEntryTimeout
	playlistEntryTimeout = 150 * time.Millisecond
	t.Cleanup(func() { playlistEntryTimeout = wasTimeout })

	wav := wavStreamBytes(speaker.Rate / 2)
	var srvURL string
	hangRelease := make(chan struct{})
	t.Cleanup(func() { close(hangRelease) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/secret.m3u":
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n%s/denied?token=SUPERSECRET\n", srvURL)
		case "/denied":
			http.Error(w, "nope", http.StatusForbidden)
		case "/hang.pls":
			w.Header().Set("Content-Type", "audio/x-scpls")
			fmt.Fprintf(w, "[playlist]\nFile1=%s/hang\nFile2=%s/ok.wav\n", srvURL, srvURL)
		case "/hang":
			select {
			case <-r.Context().Done():
			case <-hangRelease:
			}
		case "/ok.wav":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		case "/large.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n")
			for i := range 2500 {
				fmt.Fprintf(w, "#EXTINF:6.0,\nsegment_%06d_with_a_long_path_name.aac\n", i)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	// 1. Nested playlist URL token must be redacted in returned error.
	_, err := openStream(context.Background(), streamClient, srv.URL+"/secret.m3u", false, false, nil, nil)
	if err == nil {
		t.Fatal("expected 403 error from /secret.m3u")
	}
	if strings.Contains(err.Error(), "SUPERSECRET") {
		t.Fatalf("error leaked playlist entry query token: %v", err)
	}

	// 2. Hanging File1 times out quickly and falls back to File2; File2 (the last entry) takes
	// longer than playlistEntryTimeout and must still succeed under the outer watchdog.
	opened, err := openStream(context.Background(), streamClient, srv.URL+"/hang.pls", false, false, nil, nil)
	if err != nil {
		t.Fatalf("fallback past hanging entry failed: %v", err)
	}
	defer opened.close()
	// Wait past playlistEntryTimeout to verify the live stream is NOT canceled after connecting.
	time.Sleep(250 * time.Millisecond)
	data, err := io.ReadAll(opened.body)
	if err != nil || len(data) != len(wav) {
		t.Fatalf("live stream after fallback read %d bytes (want %d), err=%v", len(data), len(wav), err)
	}

	// 3. Large (>64 KiB) HLS manifest is still detected as HLS.
	hlsOpened, err := openStream(context.Background(), streamClient, srv.URL+"/large.m3u8", false, false, nil, nil)
	if err != nil || !hlsOpened.hls {
		t.Fatalf("large HLS manifest: opened=%+v err=%v", hlsOpened, err)
	}
}

func TestPlaylistLastEntryUsesOuterBudgetAndRedirectTokenRedacted(t *testing.T) {
	wasTimeout := playlistEntryTimeout
	playlistEntryTimeout = 120 * time.Millisecond
	t.Cleanup(func() { playlistEntryTimeout = wasTimeout })

	wav := wavStreamBytes(speaker.Rate / 4)
	var srvURL string
	hangRelease := make(chan struct{})
	t.Cleanup(func() { close(hangRelease) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slowlast.pls":
			w.Header().Set("Content-Type", "audio/x-scpls")
			fmt.Fprintf(w, "[playlist]\nFile1=%s/hang\nFile2=%s/slowok.wav\n", srvURL, srvURL)
		case "/hang":
			select {
			case <-r.Context().Done():
			case <-hangRelease:
			}
		case "/slowok.wav":
			// Slower than playlistEntryTimeout, well within the outer context.
			time.Sleep(200 * time.Millisecond)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		case "/redir":
			http.Redirect(w, r, "http://127.0.0.1:1/target?token=REDIRECTSECRET", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	opened, err := openStream(context.Background(), streamClient, srv.URL+"/slowlast.pls", false, false, nil, nil)
	if err != nil {
		t.Fatalf("slow last playlist entry failed: %v", err)
	}
	opened.close()

	// Redirect target URL token in client.Do *url.Error must be redacted.
	_, err = openStream(context.Background(), streamClient, srv.URL+"/redir", false, false, nil, nil)
	if err == nil {
		t.Fatal("expected error from redirect to closed port")
	}
	if strings.Contains(err.Error(), "REDIRECTSECRET") {
		t.Fatalf("redirect error leaked token: %v", err)
	}
}

func TestCheckRedirectBlocksHomeToInternetToHome(t *testing.T) {
	r1, _ := http.NewRequest(http.MethodGet, "http://192.168.1.9/start", nil)
	r2, _ := http.NewRequest(http.MethodGet, "http://8.8.8.8/hop", nil)
	r3, _ := http.NewRequest(http.MethodGet, "http://192.168.1.1/admin", nil)
	err := streamClient.CheckRedirect(r3, []*http.Request{r1, r2})
	if err == nil || !strings.Contains(err.Error(), "home network") {
		t.Fatalf("home -> internet -> home redirect gave %v, want home-network refusal", err)
	}
}

func TestHomePlaylistCrossingToInternetCannotPivotBackToHome(t *testing.T) {
	// Home playlist -> internet playlist -> home address must be refused.
	// Use a custom RoundTripper so we can test public IP hostnames without leaving the machine.
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "http://192.168.1.50/home.m3u":
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"audio/x-mpegurl"}},
				Body:       io.NopCloser(strings.NewReader("#EXTM3U\nhttp://203.0.113.9/remote.m3u\n")),
				Request:    req,
			}, nil
		case "http://203.0.113.9/remote.m3u":
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"audio/x-mpegurl"}},
				Body:       io.NopCloser(strings.NewReader("#EXTM3U\nhttp://192.168.1.1/reboot\n")),
				Request:    req,
			}, nil
		case "http://192.168.1.1/reboot":
			t.Error("internet playlist hopped back into home network!")
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("oops")), Request: req}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		}
	})
	client := &http.Client{Transport: rt}
	_, err := openStream(context.Background(), client, "http://192.168.1.50/home.m3u", false, false, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "home network") {
		t.Fatalf("expected home-network refusal, got %v", err)
	}
}

func TestMixedDNSAndRebindingCannotGainHomeTrust(t *testing.T) {
	wasLookup := lookupHostIPs
	t.Cleanup(func() { lookupHostIPs = wasLookup })

	lookupHostIPs = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "radio.evil.example":
			// Mixed public + unused private DNS records: must be refused as a target from the
			// internet (inHomeContext=true) AND never granted home trust (allInHomeContext=false).
			return []netip.Addr{
				netip.MustParseAddr("203.0.113.5"),
				netip.MustParseAddr("10.255.255.1"),
			}, nil
		case "rebind.evil.example":
			// DNS answers strictly private during pre-checks, while the dialed connection actually
			// lands on a public peer IP (simulating DNS rebinding).
			return []netip.Addr{netip.MustParseAddr("192.168.1.9")}, nil
		case "home.lan":
			return []netip.Addr{netip.MustParseAddr("192.168.1.20")}, nil
		default:
			return nil, fmt.Errorf("unknown test host %q", host)
		}
	}

	ctx := context.Background()
	if !inHomeContext(ctx, "radio.evil.example") {
		t.Fatal("inHomeContext(mixed) = false, want true (must refuse as target)")
	}
	if allInHomeContext(ctx, "radio.evil.example") {
		t.Fatal("allInHomeContext(mixed) = true, want false (must not grant allowHome)")
	}
	if !allInHomeContext(ctx, "home.lan") {
		t.Fatal("allInHomeContext(all-private) = false, want true")
	}
	if allInHomeContext(ctx, "missing.example") {
		t.Fatal("allInHomeContext(lookup failure) = true, want false")
	}

	// Local HTTP server simulating the attacker's public origin.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lan.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\nhttp://192.168.1.1/reboot\n")
		case "/public.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\nhttps://203.0.113.5/seg1.ts\n")
		case "/redir":
			http.Redirect(w, r, "http://192.168.1.1/admin", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Wrap dialed connections so RemoteAddr reports the attacker's public IP 203.0.113.5:80.
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				c, err := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
				if err != nil {
					return nil, err
				}
				return spoofRemoteConn{Conn: c, remote: &net.TCPAddr{IP: net.ParseIP("203.0.113.5"), Port: 80}}, nil
			},
		},
		CheckRedirect: streamClient.CheckRedirect,
	}

	for _, host := range []string{"radio.evil.example", "rebind.evil.example"} {
		// 1. HLS manifest containing a LAN segment must be rejected.
		if _, err := openStream(ctx, client, "http://"+host+"/lan.m3u8", false, false, nil, nil); err == nil || !strings.Contains(err.Error(), "home network") {
			t.Errorf("%s /lan.m3u8: got %v, want home-network refusal", host, err)
		}
		// 2. Clean HLS manifest must still return allowHome=false so DecodeHLS uses publicGuardProxy.
		opened, err := openStream(ctx, client, "http://"+host+"/public.m3u8", false, false, nil, nil)
		if err != nil {
			t.Errorf("%s /public.m3u8: unexpected err %v", host, err)
		} else {
			if !opened.hls || opened.allowHome {
				t.Errorf("%s /public.m3u8: got hls=%v allowHome=%v, want hls=true allowHome=false", host, opened.hls, opened.allowHome)
			}
			opened.close()
		}
		// 3. HTTP redirect to a LAN address must be refused.
		if _, err := openStream(ctx, client, "http://"+host+"/redir", false, false, nil, nil); err == nil || !strings.Contains(err.Error(), "home network") {
			t.Errorf("%s /redir: got %v, want home-network refusal", host, err)
		}
	}
}

func TestDualStackHomeServerPlaysDirectlyViaRedirectAndPlaylist(t *testing.T) {
	wasLookup, wasPrefixes := lookupHostIPs, netguard.LocalPrefixes
	t.Cleanup(func() { lookupHostIPs, netguard.LocalPrefixes = wasLookup, wasPrefixes })

	netguard.LocalPrefixes = func() []netip.Prefix {
		return []netip.Prefix{netip.MustParsePrefix("2a02:db8:1::/64")}
	}
	lookupHostIPs = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "nas-onlink.lan":
			return []netip.Addr{
				netip.MustParseAddr("192.168.1.5"),
				netip.MustParseAddr("2a02:db8:1::5"), // inside device's on-link /64
			}, nil
		case "nas-offlink.lan":
			return []netip.Addr{
				netip.MustParseAddr("192.168.1.5"),
				netip.MustParseAddr("2a02:db8:99::5"), // global IPv6 outside device's prefix
			}, nil
		default:
			return nil, fmt.Errorf("unknown test host %q", host)
		}
	}

	ctx := context.Background()
	if !allInHomeContext(ctx, "nas-onlink.lan") {
		t.Fatal("nas-onlink.lan (private IPv4 + on-link IPv6) should satisfy allInHomeContext")
	}
	if remoteAddrIsPublic(&net.TCPAddr{IP: net.ParseIP("2a02:db8:1::5"), Port: 80}) {
		t.Fatal("on-link global IPv6 peer should not be treated as public")
	}
	if !inHomeContext(ctx, "nas-offlink.lan") || allInHomeContext(ctx, "nas-offlink.lan") {
		t.Fatal("nas-offlink.lan should satisfy inHomeContext but not allInHomeContext")
	}
	// Internet station redirecting to an on-link global IPv6 LAN host must still be refused.
	rExt, _ := http.NewRequest(http.MethodGet, "http://203.0.113.9/radio", nil)
	rOnLink, _ := http.NewRequest(http.MethodGet, "http://[2a02:db8:1::5]/admin", nil)
	if err := streamClient.CheckRedirect(rOnLink, []*http.Request{rExt}); err == nil {
		t.Fatal("internet -> on-link global IPv6 redirect was not refused")
	}

	wav := wavStreamBytes(speaker.Rate / 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/audio.wav":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		case "/redir-self":
			http.Redirect(w, r, "/audio.wav", http.StatusFound)
		case "/redir-ip":
			http.Redirect(w, r, "http://192.168.1.5/audio.wav", http.StatusFound)
		case "/self.m3u":
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\naudio.wav\n")
		case "/self.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\nseg1.ts\n")
		case "/redir-onlink":
			http.Redirect(w, r, "http://nas-onlink.lan/audio.wav", http.StatusFound)
		case "/redir-offlink":
			http.Redirect(w, r, "http://nas-offlink.lan/audio.wav", http.StatusFound)
		case "/list-onlink.m3u":
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\nhttp://nas-onlink.lan/audio.wav\n")
		case "/list-offlink.m3u":
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\nhttp://nas-offlink.lan/audio.wav\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Emulate icyDial's publicOnly enforcement on a private IPv4-only home server (192.168.1.5).
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				if isPublicOnly(ctx) {
					return nil, fmt.Errorf("a station on the internet resolved to a non-public address")
				}
				c, err := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
				if err != nil {
					return nil, err
				}
				return spoofRemoteConn{Conn: c, remote: &net.TCPAddr{IP: net.ParseIP("192.168.1.5"), Port: 80}}, nil
			},
		},
		CheckRedirect: streamClient.CheckRedirect,
	}

	// Direct audio, redirects (both from literal LAN IP and starting from the dual-stack host
	// itself), and playlists (both from literal LAN IP and starting from the dual-stack host).
	for _, u := range []string{
		"http://nas-onlink.lan/audio.wav",
		"http://192.168.1.9/redir-onlink",
		"http://192.168.1.9/list-onlink.m3u",
		"http://nas-offlink.lan/audio.wav",
		"http://nas-offlink.lan/redir-self",
		"http://nas-offlink.lan/redir-ip",
		"http://nas-offlink.lan/self.m3u",
		"http://192.168.1.9/redir-offlink",
		"http://192.168.1.9/list-offlink.m3u",
	} {
		opened, err := openStream(ctx, client, u, false, false, nil, nil)
		if err != nil {
			t.Errorf("%s: unexpected error %v", u, err)
			continue
		}
		opened.close()
	}

	// HLS manifests starting from dual-stack hosts: both pass the first-manifest check because a
	// private LAN peer served them, while allowHome for DecodeHLS stays strict DNS (true only for
	// nas-onlink.lan whose IPv6 is on-link).
	if hlsOn, err := openStream(ctx, client, "http://nas-onlink.lan/self.m3u8", false, false, nil, nil); err != nil {
		t.Errorf("nas-onlink.lan/self.m3u8: unexpected error %v", err)
	} else {
		if !hlsOn.hls || !hlsOn.allowHome {
			t.Errorf("nas-onlink.lan/self.m3u8: got hls=%v allowHome=%v, want true/true", hlsOn.hls, hlsOn.allowHome)
		}
		hlsOn.close()
	}
	if hlsOff, err := openStream(ctx, client, "http://nas-offlink.lan/self.m3u8", false, false, nil, nil); err != nil {
		t.Errorf("nas-offlink.lan/self.m3u8: unexpected error %v", err)
	} else {
		if !hlsOff.hls || hlsOff.allowHome {
			t.Errorf("nas-offlink.lan/self.m3u8: got hls=%v allowHome=%v, want true/false", hlsOff.hls, hlsOff.allowHome)
		}
		hlsOff.close()
	}
}

func TestSlowOrFailedDNSDoesNotBlockHomePlayback(t *testing.T) {
	wasLookup := lookupHostIPs
	t.Cleanup(func() { lookupHostIPs = wasLookup })

	var lookups int
	lookupHostIPs = func(_ context.Context, host string) ([]netip.Addr, error) {
		lookups++
		return nil, fmt.Errorf("temporary DNS timeout for %s", host)
	}

	wav := wavStreamBytes(speaker.Rate / 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tts.wav":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		case "/redir":
			http.Redirect(w, r, "/tts.wav", http.StatusFound)
		case "/list.m3u":
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\ntts.wav\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				if isPublicOnly(ctx) {
					return nil, fmt.Errorf("a station on the internet resolved to a non-public address")
				}
				c, err := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
				if err != nil {
					return nil, err
				}
				return spoofRemoteConn{Conn: c, remote: &net.TCPAddr{IP: net.ParseIP("192.168.1.5"), Port: 80}}, nil
			},
		},
		CheckRedirect: streamClient.CheckRedirect,
	}

	opened, err := openStream(context.Background(), client, "http://nas.lan/tts.wav", false, false, nil, nil)
	if err != nil {
		t.Fatalf("home playback failed when pre-dial DNS failed: %v", err)
	}
	opened.close()
	if lookups != 1 {
		t.Errorf("DNS lookups = %d, want 1 (should classify once and skip post-dial lookup on direct audio)", lookups)
	}

	// Redirect and playlist within the home network must also succeed when pre-dial DNS fails.
	for _, u := range []string{"http://nas.lan/redir", "http://nas.lan/list.m3u"} {
		o, err := openStream(context.Background(), client, u, false, false, nil, nil)
		if err != nil {
			t.Fatalf("%s failed when DNS lookup failed: %v", u, err)
		}
		o.close()
	}
}

func TestPublicOnlyRefusesReusedPrivateConnection(t *testing.T) {
	var hitPublicCheck bool
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/public-check" {
			mu.Lock()
			hitPublicCheck = true
			mu.Unlock()
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	// Warm streamClient's idle keep-alive pool with a private (127.0.0.1) connection.
	resp, err := streamClient.Get(srv.URL + "/warmup")
	if err != nil {
		t.Fatalf("warmup request failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	// A publicOnly request to the same host:port must not reuse the pooled private connection.
	pubCtx, _ := attachPeerGuard(context.Background(), true)
	req, err := http.NewRequestWithContext(pubCtx, http.MethodGet, srv.URL+"/public-check", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp2, err := streamClient.Do(req)
	if err == nil {
		resp2.Body.Close()
		t.Fatal("publicOnly request succeeded by reusing pooled private connection")
	}
	mu.Lock()
	reached := hitPublicCheck
	mu.Unlock()
	if reached {
		t.Fatal("publicOnly request reached private server handler via reused connection")
	}
}

func TestGuardedAddonCanRedirectFromPublicToHome(t *testing.T) {
	wav := wavStreamBytes(speaker.Rate / 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "http://192.168.1.5/audio.wav", http.StatusFound)
		case "/audio.wav":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// First hop connects to a public IP (203.0.113.5), redirect hop connects to a LAN media server
	// (192.168.1.5). Guarded add-on streams keep the LAN reachable (netguard only blocks loopback,
	// device own IPs, link-local, and multicast), so this redirect must succeed.
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, _, _ := net.SplitHostPort(addr)
				c, err := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
				if err != nil {
					return nil, err
				}
				return spoofRemoteConn{Conn: c, remote: &net.TCPAddr{IP: net.ParseIP(host), Port: 80}}, nil
			},
		},
		CheckRedirect: guardedClient.CheckRedirect,
	}

	opened, err := openStream(context.Background(), client, "http://203.0.113.5/start", true, false, nil, nil)
	if err != nil {
		t.Fatalf("guarded add-on redirect public -> home failed: %v", err)
	}
	opened.close()
}

// Live radio uses a short liveStall (8 s) during playback reads, but initial connect, headers, and
// playlist fallback across mirrors must still get the full stall (30 s) budget so slow stations and
// 3rd/4th playlist mirrors can play. Once 200 headers arrive, however, a silent body must still
// give up after liveStall rather than waiting out the 30 s connect budget.
func TestLiveConnectAndPlaylistFallbackNotCutShortByLiveStall(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))

	wasLiveStall := liveStall
	wasEntryTimeout := playlistEntryTimeout
	wasLiveCheck := liveCheck.Load()
	liveStall = 200 * time.Millisecond
	playlistEntryTimeout = 120 * time.Millisecond
	SetLive(func(string) bool { return true })
	t.Cleanup(func() {
		liveStall = wasLiveStall
		playlistEntryTimeout = wasEntryTimeout
		liveCheck.Store(wasLiveCheck)
	})

	wav := wavStreamBytes(speaker.Rate / 2)
	var srvURL string
	hangRelease := make(chan struct{})
	t.Cleanup(func() { close(hangRelease) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mirrors.pls":
			w.Header().Set("Content-Type", "audio/x-scpls")
			fmt.Fprintf(w, "[playlist]\nFile1=%s/hang1\nFile2=%s/hang2\nFile3=%s/ok.wav\n", srvURL, srvURL, srvURL)
		case "/silent-mirror.pls":
			w.Header().Set("Content-Type", "audio/x-scpls")
			fmt.Fprintf(w, "[playlist]\nFile1=%s/silent\nFile2=%s/ok.wav\n", srvURL, srvURL)
		case "/hang1", "/hang2":
			select {
			case <-r.Context().Done():
			case <-hangRelease:
			}
		case "/silent":
			// Flush 200 audio/mpeg headers, then send no body bytes.
			w.Header().Set("Content-Type", "audio/mpeg")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-hangRelease:
			}
		case "/slow.wav":
			// Headers arrive after liveStall (200ms) — must still play.
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		case "/ok.wav":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	stopAndWait := func(s *Stream) {
		s.mu.Lock()
		tr := s.track
		s.mu.Unlock()
		s.Stop()
		if tr != nil {
			<-tr.done
		}
	}

	// 1. Live playlist with two hanging mirrors (2 * 120ms > 200ms liveStall) reaches mirror 3.
	s := NewStream(speaker.NewDriver(speaker.New()), speaker.New(), func() {}, func(string) {})
	t.Cleanup(func() { stopAndWait(s) })
	if err := s.PlayChecked(srv.URL+"/mirrors.pls", 3*time.Second); err != nil {
		t.Fatalf("live playlist past two hanging mirrors failed: %v", err)
	}
	stopAndWait(s)

	// 2. Slow live direct station whose headers arrive after liveStall (300ms > 200ms) still plays.
	if err := s.PlayChecked(srv.URL+"/slow.wav", 3*time.Second); err != nil {
		t.Fatalf("slow live direct station failed: %v", err)
	}
	stopAndWait(s)

	// 3. Live playlist where mirror 1 flushes headers then stays silent falls back to mirror 2.
	if err := s.PlayChecked(srv.URL+"/silent-mirror.pls", 3*time.Second); err != nil {
		t.Fatalf("live playlist past silent-body mirror failed: %v", err)
	}
	stopAndWait(s)

	// 4. Direct live station that flushes 200 headers and sends no body gives up after ~liveStall
	// (200ms), not the 30s stall connect budget.
	tr := &track{item: srv.URL + "/silent"}
	tr.live.Store(true)
	start := time.Now()
	err := s.run(context.Background(), tr, srv.URL+"/silent")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "nothing arrived") {
		t.Fatalf("silent live stream = %v, want 'nothing arrived' error", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("silent live stream took %s to give up, want ~%s (liveStall)", elapsed, liveStall)
	}
}

type spoofRemoteConn struct {
	net.Conn
	remote net.Addr
}

func (c spoofRemoteConn) RemoteAddr() net.Addr { return c.remote }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// wavStreamBytes produces a valid 48 kHz stereo 16-bit WAV stream of nFrames silent frames.
func wavStreamBytes(nFrames int) []byte {
	return wavStreamBytesAt(speaker.Rate, speaker.Channels, nFrames)
}

func wavStreamBytesAt(rate, channels, nFrames int) []byte {
	dataLen := nFrames * channels * 2
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+dataLen))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(16))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint16(channels))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate*channels*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(channels*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(dataLen))
	b.Write(make([]byte, dataLen))
	return b.Bytes()
}

func TestStreamUnwrapsPlaylistWithFallbackAndReadsICYMeta(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	wav := wavStreamBytes(speaker.Rate / 2)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/station.pls":
			w.Header().Set("Content-Type", "audio/x-scpls")
			fmt.Fprintf(w, "[playlist]\nFile1=%s/dead\nFile2=%s/live.wav\n", srvURL, srvURL)
		case "/dead":
			http.Error(w, "gone", http.StatusServiceUnavailable)
		case "/live.wav":
			if r.Header.Get("Icy-MetaData") != "1" {
				t.Errorf("Icy-MetaData header = %q, want 1", r.Header.Get("Icy-MetaData"))
			}
			const metaint = 1024
			w.Header().Set("Content-Type", "audio/wav")
			w.Header().Set("Icy-MetaInt", fmt.Sprint(metaint))
			first := true
			for off := 0; off < len(wav); off += metaint {
				end := min(off+metaint, len(wav))
				_, _ = w.Write(wav[off:end])
				if end-off == metaint {
					if first {
						_, _ = w.Write(icyFrame("StreamTitle='Daft Punk - Voyager';"))
						first = false
					} else {
						_, _ = w.Write(icyFrame(""))
					}
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var mu sync.Mutex
	var seenMeta []StreamMeta
	s := NewStream(speaker.NewDriver(speaker.New()), speaker.New(), func() {}, func(string) {})
	s.streamMeta = func(m StreamMeta) {
		mu.Lock()
		seenMeta = append(seenMeta, m)
		mu.Unlock()
	}
	t.Cleanup(s.Stop)

	if err := s.PlayChecked(srv.URL+"/station.pls", 5*time.Second); err != nil {
		t.Fatalf("PlayChecked playlist failed: %v", err)
	}
	waitUntil(t, "ICY metadata arrived", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seenMeta) > 0
	})
	mu.Lock()
	got := seenMeta[0]
	mu.Unlock()
	if got.Artist != "Daft Punk" || got.Title != "Voyager" {
		t.Fatalf("ICY meta = %+v, want Daft Punk - Voyager", got)
	}
}

type fakeExtDecoder struct {
	mu       sync.Mutex
	ready    bool
	pipeHits int
	hlsHits  int
	hlsURL   string
	pcm      []byte
	pipeHead []byte
}

func (f *fakeExtDecoder) Ready() bool { return f.ready }

func (f *fakeExtDecoder) DecodePipe(_ context.Context, r io.Reader, _ string) (io.ReadCloser, error) {
	head := make([]byte, 8)
	n, _ := r.Read(head)
	f.mu.Lock()
	f.pipeHits++
	f.pipeHead = head[:n]
	out := append([]byte(nil), f.pcm...)
	f.mu.Unlock()
	return io.NopCloser(bytes.NewReader(out)), nil
}

func (f *fakeExtDecoder) DecodeHLS(_ context.Context, url string, _, _ bool) (io.ReadCloser, error) {
	f.mu.Lock()
	f.hlsHits++
	f.hlsURL = url
	out := append([]byte(nil), f.pcm...)
	f.mu.Unlock()
	return io.NopCloser(bytes.NewReader(out)), nil
}

func TestExternalDecoderFallbackForAACMislabelledMPEGAndHLS(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	pcm := make([]byte, chunk*2)
	ext := &fakeExtDecoder{ready: true, pcm: pcm}
	prev := SetExternalDecoder(ext)
	t.Cleanup(func() { SetExternalDecoder(prev) })

	aacBytes := []byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0x1F, 0xFC, 0x21}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.aac":
			w.Header().Set("Content-Type", "audio/aac")
			_, _ = w.Write(aacBytes)
		case "/mislabelled.mp3":
			// ADTS AAC mislabelled as audio/mpeg must still route to external decoder.
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write(aacBytes)
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.aac\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := NewStream(speaker.NewDriver(speaker.New()), speaker.New(), func() {}, func(string) {})
	t.Cleanup(s.Stop)

	if err := s.PlayChecked(srv.URL+"/live.aac", 5*time.Second); err != nil {
		t.Fatalf("AAC via external decoder failed: %v", err)
	}
	ext.mu.Lock()
	if ext.pipeHits != 1 || !bytes.Equal(ext.pipeHead, aacBytes) {
		t.Fatalf("DecodePipe hits=%d head=%x, want 1 and %x", ext.pipeHits, ext.pipeHead, aacBytes)
	}
	ext.mu.Unlock()

	if err := s.PlayChecked(srv.URL+"/mislabelled.mp3", 5*time.Second); err != nil {
		t.Fatalf("mislabelled ADTS AAC failed: %v", err)
	}
	ext.mu.Lock()
	if ext.pipeHits != 2 || !bytes.Equal(ext.pipeHead, aacBytes) {
		t.Fatalf("mislabelled ADTS AAC DecodePipe hits=%d head=%x", ext.pipeHits, ext.pipeHead)
	}
	ext.mu.Unlock()

	if err := s.PlayChecked(srv.URL+"/live.m3u8", 5*time.Second); err != nil {
		t.Fatalf("HLS via external decoder failed: %v", err)
	}
	ext.mu.Lock()
	if ext.hlsHits != 1 || ext.hlsURL != srv.URL+"/live.m3u8" {
		t.Fatalf("DecodeHLS hits=%d url=%q", ext.hlsHits, ext.hlsURL)
	}
	ext.mu.Unlock()
}

type stallOrErrExtDecoder struct {
	fn func(ctx context.Context) io.ReadCloser
}

func (d *stallOrErrExtDecoder) Ready() bool { return true }
func (d *stallOrErrExtDecoder) DecodePipe(ctx context.Context, _ io.Reader, _ string) (io.ReadCloser, error) {
	return d.fn(ctx), nil
}
func (d *stallOrErrExtDecoder) DecodeHLS(ctx context.Context, _ string, _, _ bool) (io.ReadCloser, error) {
	return d.fn(ctx), nil
}

type blockingEOFReader struct{ ctx context.Context }

func (b blockingEOFReader) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, io.EOF
}
func (b blockingEOFReader) Close() error { return nil }

type errReadCloser struct{ err error }

func (e errReadCloser) Read([]byte) (int, error) { return 0, e.err }
func (e errReadCloser) Close() error             { return nil }

func TestExternalDecoderStallNetworkErrAndPostHeardEOFAreNotUnplayable(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/aac")
		_, _ = w.Write([]byte{0xFF, 0xF1, 0x50, 0x80, 0, 0, 0, 0})
	}))
	defer srv.Close()

	s := NewStream(speaker.NewDriver(speaker.New()), speaker.New(), func() {}, func(string) {})
	t.Cleanup(s.Stop)

	// 1. Watchdog stall causing ffmpeg pipe EOF must return "nothing arrived" and NOT unplayable.
	wasLiveStall := liveStall
	liveStall = 100 * time.Millisecond
	t.Cleanup(func() { liveStall = wasLiveStall })
	t.Cleanup(func() {
		s.mu.Lock()
		tr := s.track
		s.mu.Unlock()
		s.Stop()
		if tr != nil {
			<-tr.done
		}
	})

	prev := SetExternalDecoder(&stallOrErrExtDecoder{fn: func(ctx context.Context) io.ReadCloser {
		return blockingEOFReader{ctx: ctx}
	}})
	t.Cleanup(func() { SetExternalDecoder(prev) })

	liveTrack := &track{item: srv.URL, heard: make(chan struct{}), done: make(chan struct{})}
	liveTrack.live.Store(true)
	err := s.run(context.Background(), liveTrack, srv.URL)
	if err == nil || IsUnplayable(err) || !strings.Contains(err.Error(), "nothing arrived") {
		t.Fatalf("watchdog stall gave err=%v (unplayable=%v), want non-unplayable 'nothing arrived'", err, IsUnplayable(err))
	}

	// 2. Transient HTTP/network error from ffmpeg before first audio must NOT return unplayable.
	SetExternalDecoder(&stallOrErrExtDecoder{fn: func(ctx context.Context) io.ReadCloser {
		return errReadCloser{err: fmt.Errorf("ffmpeg audio: Server returned 503 Service Unavailable")}
	}})
	err = s.run(context.Background(), liveTrack, srv.URL)
	if err == nil || IsUnplayable(err) {
		t.Fatalf("external 503 error gave err=%v (unplayable=%v), want transient non-unplayable error", err, IsUnplayable(err))
	}

	// 3. Once t.heard is already closed (format proven playable), an EOF on a later live resume
	// must NOT return unplayable.
	SetExternalDecoder(&stallOrErrExtDecoder{fn: func(ctx context.Context) io.ReadCloser {
		return io.NopCloser(bytes.NewReader(nil))
	}})
	close(liveTrack.heard)
	err = s.run(context.Background(), liveTrack, srv.URL)
	if IsUnplayable(err) {
		t.Fatalf("post-heard EOF returned unplayable: %v", err)
	}
}

func TestCanPlayCodec(t *testing.T) {
	prev := SetExternalDecoder(nil)
	t.Cleanup(func() { SetExternalDecoder(prev) })
	for _, c := range []string{"MP3", "OGG", "OPUS", "VORBIS", "FLAC", "mp3"} {
		if !CanPlayCodec(c) {
			t.Errorf("CanPlayCodec(%q) without external decoder = false, want true", c)
		}
	}
	for _, c := range []string{"AAC", "AAC+", "HLS", "M4A", "AC3", "EAC3", "WAV", ""} {
		if CanPlayCodec(c) {
			t.Errorf("CanPlayCodec(%q) without external decoder = true, want false", c)
		}
	}

	SetExternalDecoder(&fakeExtDecoder{ready: true})
	for _, c := range []string{"MP3", "OGG", "OPUS", "FLAC", "AAC", "AAC+", "HLS", "M4A", ""} {
		if !CanPlayCodec(c) {
			t.Errorf("CanPlayCodec(%q) with external decoder = false, want true", c)
		}
	}
	for _, c := range []string{"AC3", "EAC3", "WAV"} {
		if CanPlayCodec(c) {
			t.Errorf("CanPlayCodec(%q) = true, want false (unsupported by shipped image ffmpeg)", c)
		}
	}
}
