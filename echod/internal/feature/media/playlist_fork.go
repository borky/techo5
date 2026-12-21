package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Pure-Go playlist unwrapping for online radio links (.m3u, .pls, .xspf) and HLS (.m3u8)
// detection. Normal audio streams (MP3, Ogg, FLAC, WAV, AAC) bypass playlist parsing completely.

const (
	playlistMaxBytes   = 64 << 10 // 64 KiB cap on a non-HLS playlist response body
	playlistMaxHops    = 3        // max nested playlist redirects
	playlistMaxEntries = 4        // max fallback stream entries tried from one playlist
	hlsMaxHostsChecked = 16       // cap distinct hosts resolved during early hlsPointsHome check
)

// playlistEntryTimeout is the per-entry connect cap when a playlist has fallbacks; a variable for tests.
var playlistEntryTimeout = 4 * time.Second

var playlistTypes = []string{
	"audio/x-mpegurl",
	"audio/mpegurl",
	"application/vnd.apple.mpegurl",
	"application/x-mpegurl",
	"audio/x-scpls",
	"application/pls+xml",
	"application/xspf+xml",
}

var textPlaylistTypes = []string{
	"",
	"application/octet-stream",
	"text/plain",
	"application/xml",
	"text/xml",
}

// looksLikeAudioStart reports whether the leading bytes are obviously a binary audio container we
// decode natively or hand off as raw audio (WAV, FLAC, Ogg, MP3/ID3, ADTS AAC).
func looksLikeAudioStart(head []byte) bool {
	if len(head) >= 4 {
		switch string(head[:4]) {
		case "RIFF", "fLaC", "OggS":
			return true
		}
	}
	if len(head) >= 3 && string(head[:3]) == "ID3" {
		return true
	}
	// MPEG Layer I/II/III or ADTS AAC frame sync word (11 or 12 set bits).
	if len(head) >= 2 && head[0] == 0xFF && head[1]&0xE0 == 0xE0 {
		return true
	}
	return false
}

// looksLikePlaylist reports whether a stream's Content-Type or first bytes indicate a playlist
// (.m3u, .m3u8, .pls, .xspf) rather than a raw audio stream.
func looksLikePlaylist(head []byte, contentType string) bool {
	if looksLikeAudioStart(head) {
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	if slices.Contains(playlistTypes, ct) {
		return true
	}
	trimmed := trimPlaylistLead(head)
	if len(trimmed) == 0 {
		return false
	}
	upper := strings.ToUpper(string(trimmed))
	if strings.HasPrefix(upper, "#EXTM3U") ||
		strings.HasPrefix(upper, "#EXT-X-") ||
		strings.HasPrefix(upper, "[PLAYLIST]") ||
		strings.HasPrefix(upper, "<PLAYLIST") ||
		strings.HasPrefix(upper, "<?XML") {
		return true
	}
	if slices.Contains(textPlaylistTypes, ct) &&
		(strings.HasPrefix(upper, "HTTP://") || strings.HasPrefix(upper, "HTTPS://")) {
		return true
	}
	return false
}

func trimPlaylistLead(b []byte) []byte {
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
	return bytes.TrimLeft(b, " \t\r\n")
}

func looksLikePlaylistLead(b byte) bool {
	switch b {
	case '#', '[', '<', 'h', 'H', ' ', '\t', '\r', '\n', 0xEF:
		return true
	}
	return false
}

// parsePlaylist parses a .m3u, .pls, or .xspf playlist body into resolved http/https stream URLs.
// If the body is an HLS playlist (contains #EXT-X- directives), it returns hls=true and no URLs so
// the caller hands the playlist URL itself to an HLS decoder rather than unwrapping segments.
func parsePlaylist(data []byte, base *neturl.URL) (urls []string, hls bool) {
	trimmed := trimPlaylistLead(data)
	if len(trimmed) == 0 {
		return nil, false
	}
	if bodyIsHLS(trimmed) {
		return nil, true
	}
	upper := strings.ToUpper(string(trimmed))
	switch {
	case strings.HasPrefix(upper, "[PLAYLIST]"):
		return parsePLS(trimmed, base), false
	case strings.HasPrefix(upper, "<?XML") || strings.HasPrefix(upper, "<PLAYLIST"):
		if u := parseXSPF(trimmed, base); len(u) > 0 {
			return u, false
		}
		return nil, false
	default:
		return parseM3U(trimmed, base), false
	}
}

func bodyIsHLS(data []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if len(line) >= 7 && strings.EqualFold(line[:7], "#EXT-X-") {
			return true
		}
	}
	return false
}

func parseM3U(data []byte, base *neturl.URL) []string {
	var out []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if resolved, ok := resolvePlaylistEntry(line, base); ok && !seen[resolved] {
			seen[resolved] = true
			out = append(out, resolved)
			if len(out) >= playlistMaxEntries {
				break
			}
		}
	}
	return out
}

func parsePLS(data []byte, base *neturl.URL) []string {
	type entry struct {
		num int
		url string
	}
	var entries []entry
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		if !strings.HasPrefix(k, "file") {
			continue
		}
		num, err := strconv.Atoi(k[len("file"):])
		if err != nil || num < 1 {
			continue
		}
		if resolved, ok := resolvePlaylistEntry(strings.TrimSpace(v), base); ok {
			entries = append(entries, entry{num: num, url: resolved})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].num < entries[j].num })
	var out []string
	seen := map[string]bool{}
	for _, e := range entries {
		if !seen[e.url] {
			seen[e.url] = true
			out = append(out, e.url)
			if len(out) >= playlistMaxEntries {
				break
			}
		}
	}
	return out
}

func parseXSPF(data []byte, base *neturl.URL) []string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var out []string
	seen := map[string]bool{}
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || !strings.EqualFold(se.Name.Local, "location") {
			continue
		}
		var loc string
		if err := dec.DecodeElement(&loc, &se); err != nil {
			continue
		}
		if resolved, ok := resolvePlaylistEntry(strings.TrimSpace(loc), base); ok && !seen[resolved] {
			seen[resolved] = true
			out = append(out, resolved)
			if len(out) >= playlistMaxEntries {
				break
			}
		}
	}
	return out
}

func resolvePlaylistEntry(raw string, base *neturl.URL) (string, bool) {
	if raw == "" {
		return "", false
	}
	u, err := neturl.Parse(raw)
	if err != nil {
		return "", false
	}
	if !u.IsAbs() {
		if base == nil {
			return "", false
		}
		u = base.ResolveReference(u)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return u.String(), true
}

// openedStream is the result of opening a radio/media URL, with any .m3u/.pls/.xspf playlist hops
// already resolved. When hls is true, resp and body are nil, finalURL is the HLS playlist URL, and
// allowHome is true only when every hop stayed on the home network AND finalURL's hostname resolves
// strictly to home/on-link addresses (never carried over after hopping onto the public internet).
type openedStream struct {
	resp        *http.Response
	body        *bufio.Reader
	contentType string
	finalURL    string
	hls         bool
	allowHome   bool
	cancel      context.CancelFunc
}

func (o *openedStream) close() {
	if o == nil {
		return
	}
	if o.resp != nil && o.resp.Body != nil {
		o.resp.Body.Close()
	}
	if o.cancel != nil {
		o.cancel()
	}
}

// openStream fetches rawURL, unwrapping up to playlistMaxHops levels of .m3u/.pls/.xspf playlists
// and detecting HLS (#EXT-X-) playlists. Once a URL is on the public internet (or hops from home
// onto the public internet), subsequent redirects, playlist entries, and TCP dials refuse
// non-public addresses. When firstByteLimit is non-nil, once a hop receives HTTP 200 headers its
// wait for the first body bytes (and playlist body read) is bounded by firstByteLimit() on that
// hop alone so a silent live response gives up after liveStall rather than the 30 s connect budget.
// When wantICY is true and the server responds with a valid Icy-MetaInt, inline ICY metadata is
// stripped and reported to onMeta.
func openStream(ctx context.Context, client *http.Client, rawURL string, guarded, wantICY bool, firstByteLimit func() time.Duration, onMeta func(StreamMeta)) (*openedStream, error) {
	origURL, err := neturl.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	// Resolve at most once for the original URL. Separate "may dial private" from "trusted as
	// home": if the host has any home address (e.g. dual-stack home server) OR DNS lookup timed
	// out/failed, leave publicOnly off on the first dial so slow/flaky LAN DNS does not break
	// playback. GotConn still checks the actual dialed peer IP and blocks any public peer from
	// pivoting into the home network.
	origPublicOnly := false
	if !guarded {
		anyHome, _, resolved := classifyHost(ctx, origURL.Hostname())
		origPublicOnly = resolved && !anyHome
	}
	visited := map[string]bool{}
	return openStreamHop(ctx, client, rawURL, !guarded, origPublicOnly, guarded, wantICY, firstByteLimit, onMeta, 0, visited)
}

func openStreamHop(ctx context.Context, client *http.Client, rawURL string, canTrustHome, publicOnly, guarded, wantICY bool, firstByteLimit func() time.Duration, onMeta func(StreamMeta), hop int, visited map[string]bool) (*openedStream, error) {
	if visited[rawURL] {
		return nil, errors.New("playlist redirected in a loop")
	}
	visited[rawURL] = true

	hopCtx, hopCancel := context.WithCancel(ctx)
	keepHop := false
	defer func() {
		if !keepHop {
			hopCancel()
		}
	}()

	reqCtx, pg := hopCtx, &peerGuard{}
	if !guarded {
		reqCtx, pg = attachPeerGuard(hopCtx, publicOnly)
	}
	useClient := client
	if !guarded && publicOnly && client == streamClient {
		// Use a dedicated transport/pool for public-only requests so they can never reuse an idle
		// connection opened to a private/home peer.
		useClient = publicStreamClient
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errors.New(safeErr(err, rawURL))
	}
	if !guarded {
		if p, _ := http.ProxyFromEnvironment(req); p != nil {
			pg.markProxied()
		}
	}
	if wantICY {
		req.Header.Set("Icy-MetaData", "1")
	}
	resp, err := useClient.Do(req)
	if err != nil {
		return nil, errors.New(safeErr(err, rawURL))
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: %s", safeURL(rawURL), resp.Status)
	}

	finalURL := rawURL
	finalHost := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
		finalHost = resp.Request.URL.Hostname()
	} else if u, perr := neturl.Parse(rawURL); perr == nil {
		finalHost = u.Hostname()
	}
	ct := resp.Header.Get("Content-Type")

	var rawReader io.Reader = resp.Body
	if wantICY {
		metaint, merr := parseICYMetaInt(resp.Header.Get("Icy-MetaInt"))
		if merr != nil {
			resp.Body.Close()
			return nil, merr
		}
		if metaint > 0 {
			rawReader = newICYReader(resp.Body, metaint, onMeta)
		}
	}
	body := bufio.NewReaderSize(rawReader, chunk)

	// Once 200 headers have arrived, bound this hop's first body bytes (and any playlist body read)
	// by firstByteLimit so a live server that flushes headers and then goes silent gives up after
	// liveStall (8 s) rather than waiting out the 30 s connect watchdog, while canceling only this
	// hop so playlist fallbacks can still try later mirrors.
	var peekTimer *time.Timer
	var hopWait time.Duration
	if firstByteLimit != nil {
		if hopWait = firstByteLimit(); hopWait > 0 {
			peekTimer = time.AfterFunc(hopWait, hopCancel)
		}
	}
	stopPeekTimer := func() bool {
		return peekTimer != nil && !peekTimer.Stop()
	}

	// Peek up to 512 bytes to detect playlists without consuming audio bytes. For live audio streams
	// that start with a small chunk, do not block waiting for 512 bytes: read at least 4 bytes first
	// and inspect whatever is already buffered.
	head, err := body.Peek(4)
	if err != nil && len(head) == 0 {
		timedOut := stopPeekTimer()
		resp.Body.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if timedOut {
			return nil, fmt.Errorf("nothing arrived for %s", hopWait)
		}
		return nil, fmt.Errorf("reading the stream: %w", err)
	}
	peek := head
	if !looksLikeAudioStart(head) {
		if avail := body.Buffered(); avail > len(head) {
			if more, _ := body.Peek(min(avail, 512)); len(more) > len(peek) {
				peek = more
			}
		} else if len(head) == 4 && looksLikePlaylistLead(head[0]) {
			if more, _ := body.Peek(min(64, chunk)); len(more) > len(peek) {
				peek = more
			}
		}
	}

	if !looksLikePlaylist(peek, ct) {
		if stopPeekTimer() {
			resp.Body.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("nothing arrived for %s", hopWait)
		}
		keepHop = true
		return &openedStream{resp: resp, body: body, contentType: ct, finalURL: finalURL, cancel: hopCancel}, nil
	}

	// Determine whether this playlist was actually served by a home peer (or, when no direct TCP
	// peer evidence is available such as proxied/synthetic transports, strictly home DNS).
	var hopTrustedHome bool
	if canTrustHome && !guarded {
		if pg.hasPeerEvidence() {
			hopTrustedHome = pg.allPeersHome()
		} else {
			hopTrustedHome = !pg.hadPublic() && allInHomeContext(ctx, finalHost)
		}
	}

	data, rerr := io.ReadAll(io.LimitReader(body, playlistMaxBytes+1))
	timedOut := stopPeekTimer()
	resp.Body.Close()
	hopCancel()
	if rerr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if timedOut {
			return nil, fmt.Errorf("nothing arrived for %s", hopWait)
		}
		return nil, fmt.Errorf("reading the playlist: %w", rerr)
	}
	var base *neturl.URL
	if resp.Request != nil {
		base = resp.Request.URL
	}
	// Long DVR HLS manifests can exceed playlistMaxBytes; check the first 64 KiB for #EXT-X- before
	// rejecting on size so valid HLS radio streams still reach DecodeHLS.
	if len(data) > playlistMaxBytes {
		if bodyIsHLS(trimPlaylistLead(data[:playlistMaxBytes])) {
			if !guarded && !hopTrustedHome && hlsPointsHome(ctx, data[:playlistMaxBytes], base) {
				return nil, errors.New("a station on the internet linked to an address on the home network")
			}
			// Keep strict DNS for DecodeHLS's allowHome because ffmpeg re-resolves finalHost itself.
			hlsAllowHome := hopTrustedHome && allInHomeContext(ctx, finalHost)
			return &openedStream{contentType: "application/vnd.apple.mpegurl", finalURL: finalURL, hls: true, allowHome: hlsAllowHome}, nil
		}
		return nil, unplayable{cleanContentType(ct)}
	}
	entries, isHLS := parsePlaylist(data, base)
	if isHLS {
		if !guarded && !hopTrustedHome && hlsPointsHome(ctx, data, base) {
			return nil, errors.New("a station on the internet linked to an address on the home network")
		}
		// Keep strict DNS for DecodeHLS's allowHome because ffmpeg re-resolves finalHost itself.
		hlsAllowHome := hopTrustedHome && allInHomeContext(ctx, finalHost)
		return &openedStream{contentType: "application/vnd.apple.mpegurl", finalURL: finalURL, hls: true, allowHome: hlsAllowHome}, nil
	}
	if len(entries) == 0 {
		return nil, unplayable{cleanContentType(ct)}
	}
	if hop >= playlistMaxHops {
		return nil, errors.New("too many playlist redirects")
	}

	var lastErr, unplayableErr error
	for i, entry := range entries {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		eu, perr := neturl.Parse(entry)
		if perr != nil {
			continue
		}
		entryAnyHome, _, entryResolved := classifyHost(ctx, eu.Hostname())
		if !guarded && !hopTrustedHome && entryAnyHome {
			lastErr = errors.New("a station on the internet linked to an address on the home network")
			continue
		}
		entryCanTrustHome := hopTrustedHome && (entryAnyHome || !entryResolved)
		entryPublicOnly := !guarded && (!hopTrustedHome || (entryResolved && !entryAnyHome))
		entryCtx := ctx
		var entryCancel context.CancelFunc
		var entryTimer *time.Timer
		// Bound only non-final entries' connect/header handshake so a blackholed mirror falls
		// through quickly while the last entry gets the full outer watchdog budget.
		if i < len(entries)-1 {
			entryCtx, entryCancel = context.WithCancel(ctx)
			entryTimer = time.AfterFunc(playlistEntryTimeout, entryCancel)
		}
		opened, oerr := openStreamHop(entryCtx, client, entry, entryCanTrustHome, entryPublicOnly, guarded, wantICY, firstByteLimit, onMeta, hop+1, visited)
		timedOut := entryTimer != nil && !entryTimer.Stop()
		if oerr == nil && !timedOut {
			if entryCancel != nil {
				if prev := opened.cancel; prev != nil {
					opened.cancel = func() { prev(); entryCancel() }
				} else {
					opened.cancel = entryCancel
				}
			}
			return opened, nil
		}
		if oerr == nil {
			// The per-entry timer fired just as openStreamHop returned, canceling entryCtx; drop
			// this entry cleanly and try the next fallback.
			opened.close()
			oerr = fmt.Errorf("nothing arrived from %s in %s", safeURL(entry), playlistEntryTimeout)
		}
		if entryCancel != nil {
			entryCancel()
		}
		if IsUnplayable(oerr) && unplayableErr == nil {
			unplayableErr = oerr
		}
		lastErr = oerr
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if unplayableErr != nil {
		return nil, unplayableErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, unplayable{cleanContentType(ct)}
}

func cleanContentType(ct string) string {
	ct = strings.TrimSpace(strings.SplitN(ct, ";", 2)[0])
	if ct == "" {
		return "an unknown format"
	}
	return ct
}

// hlsPointsHome reports whether any segment, variant, key, or media URI in an HLS playlist resolves
// to a home-network address. Distinct hosts are cached and capped at hlsMaxHostsChecked, and ctx
// cancellation aborts immediately; DecodeHLS also enforces public-only dialing at connect time for
// internet streams.
func hlsPointsHome(ctx context.Context, data []byte, base *neturl.URL) bool {
	checked := map[string]bool{}
	checkURI := func(raw string) bool {
		if ctx.Err() != nil {
			return false
		}
		u, ok := resolvePlaylistEntry(raw, base)
		if !ok {
			return false
		}
		pu, err := neturl.Parse(u)
		if err != nil {
			return false
		}
		host := strings.ToLower(pu.Hostname())
		if host == "" {
			return false
		}
		if home, seen := checked[host]; seen {
			return home
		}
		if len(checked) >= hlsMaxHostsChecked {
			return false
		}
		home := inHomeContext(ctx, host)
		checked[host] = home
		return home
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if ctx.Err() != nil {
			return false
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			rest := line
			for {
				idx := indexFoldASCII([]byte(rest), `uri="`)
				if idx < 0 {
					break
				}
				rest = rest[idx+5:]
				end := strings.IndexByte(rest, '"')
				if end < 0 {
					break
				}
				if checkURI(rest[:end]) {
					return true
				}
				rest = rest[end+1:]
			}
			continue
		}
		if checkURI(line) {
			return true
		}
	}
	return false
}
