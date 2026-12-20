//go:build !dot && !panel

package ytcast

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Resolving: from a video's id to an address the player plays. The Show asks YouTube's player API
// itself, trying mobile/VR InnerTube clients in order (IOS_PRODUCER, IOS, ANDROID_VR) with a fresh
// visitorData token and natural IP geolocation (no forced gl=US) so videos playable on a local phone
// resolve without JS signature decryption or external helpers. Each adaptive rendition is picture
// alone paired with its AAC audio stream; HLS manifests and muxed H.264/AAC progressive MP4 formats
// serve as fallbacks.

type ytClient struct {
	name, version, num, ua string
	ctx                    map[string]any
}

// clients is the fallback order of InnerTube clients the Show asks as.
var clients = []ytClient{
	{
		name: "IOS_PRODUCER", version: "0.147.945", num: "92",
		ua: "com.google.ios.youtubeproducer/0.147.945 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
		ctx: map[string]any{
			"clientName": "IOS_PRODUCER", "clientVersion": "0.147.945", "deviceMake": "Apple",
			"deviceModel": "iPhone16,2", "osName": "iPhone", "osVersion": "18.3.2.22D82", "hl": "en",
			"userAgent": "com.google.ios.youtubeproducer/0.147.945 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
		},
	},
	{
		name: "IOS", version: "20.10.4", num: "5",
		ua: "com.google.ios.youtube/20.10.4 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
		ctx: map[string]any{
			"clientName": "IOS", "clientVersion": "20.10.4", "deviceMake": "Apple",
			"deviceModel": "iPhone16,2", "osName": "iPhone", "osVersion": "18.3.2.22D82", "hl": "en",
			"userAgent": "com.google.ios.youtube/20.10.4 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
		},
	},
	{
		name: "ANDROID", version: "20.10.38", num: "3",
		ua: "com.google.android.youtube/20.10.38 (Linux; U; Android 14) gzip",
		ctx: map[string]any{
			"clientName": "ANDROID", "clientVersion": "20.10.38",
			"androidSdkVersion": 34, "osName": "Android", "osVersion": "14", "hl": "en",
			"userAgent": "com.google.android.youtube/20.10.38 (Linux; U; Android 14) gzip",
		},
	},
	{
		name: "ANDROID_VR", version: "1.65.10", num: "28",
		ua: "com.google.android.apps.youtube.vr.oculus/1.65.10 (Linux; U; Android 12L; eureka-user Build/SQ3A.220605.009.A1) gzip",
		ctx: map[string]any{
			"clientName": "ANDROID_VR", "clientVersion": "1.65.10", "deviceMake": "Oculus",
			"deviceModel": "Quest 3", "androidSdkVersion": 32, "osName": "Android", "osVersion": "12L", "hl": "en",
			"userAgent": "com.google.android.apps.youtube.vr.oculus/1.65.10 (Linux; U; Android 12L; eureka-user Build/SQ3A.220605.009.A1) gzip",
		},
	},
}

// resolveClient uses isolated, non-keep-alive connections so video lookups never share Lounge's
// persistent HTTP/2 connection to www.youtube.com and each fallback attempt lands on a fresh edge
// connection instead of sticking to a bot-flagged one.
var resolveClient = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		DisableKeepAlives: true,
	},
}

const defaultPlayerURL = "https://www.youtube.com/youtubei/v1/player?prettyPrint=false"

// playerURL and visitorURL are YouTube's InnerTube endpoints; variables for tests.
var (
	playerURL  = defaultPlayerURL
	visitorURL = "https://www.youtube.com/youtubei/v1/visitor_id?prettyPrint=false"
)

var visitorCache struct {
	mu sync.Mutex
	id string
	at time.Time
}

const visitorTTL = 30 * time.Minute

func fetchFreshVisitorData(ctx context.Context) string {
	if playerURL != defaultPlayerURL {
		return ""
	}
	body := []byte(`{"context":{"client":{"clientName":"IOS","clientVersion":"20.10.4"}}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, visitorURL, bytes.NewReader(body))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Youtube-Client-Name", "5")
	req.Header.Set("X-Youtube-Client-Version", "20.10.4")
	b, err := request(resolveClient, req)
	if err != nil {
		return ""
	}
	var resp struct {
		Context struct {
			VisitorData string `json:"visitorData"`
		} `json:"responseContext"`
	}
	if json.Unmarshal(b, &resp) != nil || resp.Context.VisitorData == "" {
		return ""
	}
	return resp.Context.VisitorData
}

func getVisitorData(ctx context.Context) string {
	if playerURL != defaultPlayerURL {
		return ""
	}
	visitorCache.mu.Lock()
	if visitorCache.id != "" && time.Since(visitorCache.at) < visitorTTL {
		id := visitorCache.id
		visitorCache.mu.Unlock()
		return id
	}
	visitorCache.mu.Unlock()
	id := fetchFreshVisitorData(ctx)
	saveVisitorData(id)
	return id
}

func saveVisitorData(id string) {
	if id == "" {
		return
	}
	visitorCache.mu.Lock()
	visitorCache.id = id
	visitorCache.at = time.Now()
	visitorCache.mu.Unlock()
}

func clearVisitorData() {
	visitorCache.mu.Lock()
	visitorCache.id = ""
	visitorCache.at = time.Time{}
	visitorCache.mu.Unlock()
}

// stream is what the player is given: the address of the one rendition chosen, what the video is
// called, and how long it runs.
type stream struct {
	url   string
	audio string // the sound's own stream, where the rendition is picture alone; "" when it is in it
	title string
	dur   time.Duration
	pick  variant
}

// variant is one rendition in the manifest.
type variant struct {
	url    string
	height int
	fps    float64
	bw     int
	codecs string
	// audio is the address of the sound the rendition names (AUDIO="group"), from the manifest's
	// #EXT-X-MEDIA of that group: YouTube's renditions are picture alone, and their CODECS name the
	// sound they are meant to be played with.
	audio string
	// noSound is a rendition whose AUDIO group the manifest did not list: it would play silent.
	noSound bool
}

var videoIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// errNotPlayable is a video YouTube will not hand this client (made for kids, age-restricted, private,
// live only to signed-in viewers): its safe status category is carried in playabilityErr.
var errNotPlayable = errors.New("ytcast: YouTube will not play this video here")

// playabilityErr wraps errNotPlayable with a safe, fixed diagnostic code (never video IDs, titles,
// URLs, or free-form server strings) so logs show why playback was refused without leaking data.
type playabilityErr struct {
	code string
}

func (e playabilityErr) Error() string { return errNotPlayable.Error() + ": " + e.code }
func (e playabilityErr) Unwrap() error { return errNotPlayable }

func safePlayabilityCode(status string) string {
	switch status {
	case "LOGIN_REQUIRED":
		return "login_required"
	case "UNPLAYABLE":
		return "unplayable"
	case "AGE_CHECK_REQUIRED", "AGE_VERIFICATION_REQUIRED":
		return "age_restricted"
	case "LIVE_STREAM_OFFLINE":
		return "live_offline"
	case "CONTENT_CHECK_REQUIRED":
		return "content_check"
	case "ERROR":
		return "error"
	default:
		return "refused"
	}
}

var tvAuthClient = ytClient{
	num:     "7",
	version: "7.20260401.16.00",
	ua:      "Mozilla/5.0 (ChromiumStylePlatform) Cobalt/Version",
	ctx: map[string]any{
		"clientName":    "TVHTML5",
		"clientVersion": "7.20260401.16.00",
		"hl":            "en",
	},
}

// resolve is the rendition of the video id to play, trying authenticated TVHTML5 first when a
// YouTube account is signed in, then each anonymous InnerTube client on isolated connections.
func resolve(ctx context.Context, id string) (stream, error) {
	if !videoIDRe.MatchString(id) {
		return stream{}, fmt.Errorf("ytcast: not a video id: %q", id)
	}
	var lastErr error
	try := func(cl ytClient, vd, bearer string) (stream, bool, error) {
		st, err := resolveWith(ctx, id, cl, vd, bearer)
		if err == nil {
			return st, true, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return stream{}, false, err
		}
		var pe playabilityErr
		if errors.As(err, &pe) && pe.code == "login_required" && bearer == "" {
			clearVisitorData()
		}
		var hf *httpFailure
		if !errors.Is(err, errNotPlayable) && !(errors.As(err, &hf) && (hf.code == http.StatusForbidden || hf.code == http.StatusBadRequest || hf.code == http.StatusUnauthorized)) {
			return stream{}, false, err
		}
		return stream{}, false, nil
	}

	// When a user is signed into the standalone YouTube app, try authenticated TVHTML5 first:
	// avoids anonymous LOGIN_REQUIRED gates, syncs watch history and unlocks age-restricted videos.
	if tok, _, ok := currentAuth(ctx); ok && tok != "" {
		if st, ok, _ := try(tvAuthClient, "", tok); ok {
			return st, nil
		}
		if errors.Is(lastErr, errToken) {
			if fresh, _, ok := refreshAuth(ctx); ok && fresh != "" {
				if st, ok, _ := try(tvAuthClient, "", fresh); ok {
					return st, nil
				}
			}
		}
	}

	// First try IOS_PRODUCER cleanly without visitorData (fast, no extra round-trip).
	if st, ok, fatal := try(clients[0], "", ""); ok {
		return st, nil
	} else if fatal != nil {
		return stream{}, fatal
	}
	// On refusal (including intermittent LOGIN_REQUIRED), retry on fresh connections with a fresh
	// visitorData token across all configured clients (IOS_PRODUCER, IOS, ANDROID, ANDROID_VR).
	vd := getVisitorData(ctx)
	for i, cl := range clients {
		if i == 0 && vd == "" {
			// Already tried clients[0] without visitorData above (e.g. in tests with overridden playerURL).
			continue
		}
		if st, ok, fatal := try(cl, vd, ""); ok {
			return st, nil
		} else if fatal != nil {
			return stream{}, fatal
		}
		// Refresh visitorData if the previous attempt got LOGIN_REQUIRED and cleared the cache.
		if vd != "" {
			vd = getVisitorData(ctx)
		}
	}
	return stream{}, lastErr
}

func resolveWith(ctx context.Context, id string, cl ytClient, vd, bearer string) (stream, error) {
	cctx := make(map[string]any, len(cl.ctx)+1)
	for k, v := range cl.ctx {
		cctx[k] = v
	}
	if vd != "" {
		cctx["visitorData"] = vd
	}
	body, _ := json.Marshal(map[string]any{"context": map[string]any{"client": cctx}, "videoId": id,
		"contentCheckOk": true, "racyCheckOk": true})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, playerURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", cl.ua)
	req.Header.Set("X-Youtube-Client-Name", cl.num)
	req.Header.Set("X-Youtube-Client-Version", cl.version)
	req.Header.Set("Origin", "https://www.youtube.com")
	if vd != "" {
		req.Header.Set("X-Goog-Visitor-Id", vd)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	b, err := request(resolveClient, req)
	if err != nil {
		return stream{}, err
	}
	var p struct {
		Context struct {
			VisitorData string `json:"visitorData"`
		} `json:"responseContext"`
		Playability struct {
			Status string `json:"status"`
		} `json:"playabilityStatus"`
		Streaming struct {
			HLS      string     `json:"hlsManifestUrl"`
			Formats  []mp4Track `json:"formats"`
			Adaptive []mp4Track `json:"adaptiveFormats"`
		} `json:"streamingData"`
		Details struct {
			Title  string `json:"title"`
			Length string `json:"lengthSeconds"`
		} `json:"videoDetails"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return stream{}, err
	}
	if p.Playability.Status != "OK" {
		return stream{}, playabilityErr{code: safePlayabilityCode(p.Playability.Status)}
	}
	if p.Context.VisitorData != "" {
		saveVisitorData(p.Context.VisitorData)
	}
	secs, _ := strconv.Atoi(p.Details.Length)
	dur := time.Duration(secs) * time.Second
	blockAds := streamAdBlockOn()
	// Adaptive MP4 files first: one for picture and one for sound.
	if v, a, ok := chooseFilesWithAdBlock(p.Streaming.Adaptive, blockAds); ok {
		return stream{url: v.URL, audio: a.URL, title: p.Details.Title, dur: dur,
			pick: variant{height: v.Height, fps: float64(v.FPS), codecs: v.MimeType}}, nil
	}
	// HLS master playlist second (common for live streams and some iOS responses).
	if p.Streaming.HLS != "" && (!blockAds || !isAdStreamURL(p.Streaming.HLS)) {
		vs, err := manifest(ctx, p.Streaming.HLS, cl.ua)
		if err == nil {
			if v, ok := choose(vs); ok && (!blockAds || (!isAdStreamURL(v.url) && !isAdStreamURL(v.audio))) {
				return stream{url: v.url, audio: v.audio, title: p.Details.Title, dur: dur, pick: v}, nil
			}
		} else if ctx.Err() != nil {
			return stream{}, err
		}
	}
	// Muxed progressive H.264/AAC MP4 (e.g. format 18) as a final fallback.
	if v, ok := chooseMuxedWithAdBlock(p.Streaming.Formats, blockAds); ok {
		return stream{url: v.URL, title: p.Details.Title, dur: dur,
			pick: variant{height: v.Height, fps: float64(v.FPS), codecs: v.MimeType}}, nil
	}
	if p.Streaming.HLS == "" && len(p.Streaming.Adaptive) == 0 && len(p.Streaming.Formats) == 0 {
		return stream{}, playabilityErr{code: "no_stream"}
	}
	return stream{}, playabilityErr{code: "no_h264"}
}

// isAdStreamURL rejects ad-serving or ad-injected media URLs (SmartTube-style stream AdBlock).
func isAdStreamURL(raw string) bool {
	if raw == "" {
		return false
	}
	low := strings.ToLower(raw)
	for _, pat := range []string{
		"/pagead/", "doubleclick.net", "googlesyndication.com", "googleadservices.com",
		"adformat=", "&oad=", "?oad=", "&ad_type=", "?ad_type=",
	} {
		if strings.Contains(low, pat) {
			return true
		}
	}
	return false
}

// chooseMuxed picks the best progressive H.264+AAC MP4 stream (contains both video and audio).
func chooseMuxed(ts []mp4Track) (mp4Track, bool) {
	return chooseMuxedWithAdBlock(ts, streamAdBlockOn())
}

func chooseMuxedWithAdBlock(ts []mp4Track, blockAds bool) (mp4Track, bool) {
	var pics []variant
	byURL := map[string]mp4Track{}
	for _, t := range ts {
		if t.URL == "" || (blockAds && isAdStreamURL(t.URL)) {
			continue
		}
		if strings.HasPrefix(t.MimeType, "video/mp4") && strings.Contains(t.MimeType, "avc1") && strings.Contains(t.MimeType, "mp4a") {
			pics = append(pics, variant{url: t.URL, height: t.Height, fps: float64(t.FPS), bw: t.Bitrate, codecs: "avc1,mp4a"})
			byURL[t.URL] = t
		}
	}
	v, ok := choose(pics)
	if !ok {
		return mp4Track{}, false
	}
	return byURL[v.url], true
}

// mp4Track is one of the player API's adaptive formats: a file of picture alone or sound alone.
type mp4Track struct {
	URL      string `json:"url"`
	MimeType string `json:"mimeType"`
	Height   int    `json:"height"`
	FPS      int    `json:"fps"`
	Bitrate  int    `json:"bitrate"`
}

// chooseFiles is the picture file and the sound file to play: H.264 in MP4 by choose's rule (the
// tallest up to 720 lines at 30 frames a second, else up to 480 at any rate, else the shortest), and
// the AAC sound in MP4 with the most bits. A format with no address of its own (one that would need
// its signature worked out) is passed over.
func chooseFiles(ts []mp4Track) (video, sound mp4Track, ok bool) {
	return chooseFilesWithAdBlock(ts, streamAdBlockOn())
}

func chooseFilesWithAdBlock(ts []mp4Track, blockAds bool) (video, sound mp4Track, ok bool) {
	var pics []variant
	byURL := map[string]mp4Track{}
	for _, t := range ts {
		if t.URL == "" || (blockAds && isAdStreamURL(t.URL)) {
			continue
		}
		switch {
		case strings.HasPrefix(t.MimeType, "video/mp4") && strings.Contains(t.MimeType, "avc1"):
			pics = append(pics, variant{url: t.URL, height: t.Height, fps: float64(t.FPS), bw: t.Bitrate, codecs: "avc1,mp4a"})
			byURL[t.URL] = t
		case strings.HasPrefix(t.MimeType, "audio/mp4") && strings.Contains(t.MimeType, "mp4a"):
			if sound.URL == "" || t.Bitrate > sound.Bitrate {
				sound = t
			}
		}
	}
	v, found := choose(pics)
	if !found || sound.URL == "" {
		return mp4Track{}, mp4Track{}, false
	}
	return byURL[v.url], sound, true
}

// manifest is the renditions an HLS master playlist lists.
func manifest(ctx context.Context, u, ua string) ([]variant, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", ua)
	b, err := do(req)
	if err != nil {
		return nil, err
	}
	return variants(bytes.NewReader(b)), nil
}

// variants reads a master playlist: each #EXT-X-STREAM-INF and the address on the line after it, with
// the address of the sound its AUDIO group names.
func variants(r io.Reader) []variant {
	var out []variant
	groups := map[string]string{} // an audio group's id: its default stream's address
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var cur *variant
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(l, "#EXT-X-MEDIA:"):
			m := map[string]string{}
			for _, kv := range attrs(strings.TrimPrefix(l, "#EXT-X-MEDIA:")) {
				m[kv[0]] = kv[1]
			}
			if m["TYPE"] == "AUDIO" && m["URI"] != "" {
				if _, seen := groups[m["GROUP-ID"]]; !seen || m["DEFAULT"] == "YES" {
					groups[m["GROUP-ID"]] = m["URI"]
				}
			}
		case strings.HasPrefix(l, "#EXT-X-STREAM-INF:"):
			v := variant{}
			for _, kv := range attrs(strings.TrimPrefix(l, "#EXT-X-STREAM-INF:")) {
				switch kv[0] {
				case "RESOLUTION":
					if _, h, ok := strings.Cut(kv[1], "x"); ok {
						v.height, _ = strconv.Atoi(h)
					}
				case "FRAME-RATE":
					v.fps, _ = strconv.ParseFloat(kv[1], 64)
				case "BANDWIDTH":
					v.bw, _ = strconv.Atoi(kv[1])
				case "CODECS":
					v.codecs = kv[1]
				case "AUDIO":
					v.audio = kv[1] // the group's id until the end, where it becomes the group's address
				}
			}
			cur = &v
		case cur != nil && l != "" && !strings.HasPrefix(l, "#"):
			cur.url = l
			out = append(out, *cur)
			cur = nil
		}
	}
	// A group may be named after the renditions using it: their sound is looked up once all is read.
	for i := range out {
		if out[i].audio != "" {
			out[i].audio = groups[out[i].audio]
			out[i].noSound = out[i].audio == ""
		}
	}
	return out
}

// attrs splits an attribute list, minding the commas inside quoted values (CODECS="avc1...,mp4a...").
func attrs(s string) [][2]string {
	var out [][2]string
	for s != "" {
		k, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		var v string
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				break
			}
			v, rest = rest[1:1+end], rest[2+end:]
		} else {
			v, rest, _ = strings.Cut(rest, ",")
			rest = "," + rest
		}
		out = append(out, [2]string{strings.TrimSpace(k), v})
		s = strings.TrimPrefix(rest, ",")
	}
	return out
}

// choose is the rendition to play: H.264 with its sound, the tallest up to 720 lines at no more than
// 30 frames a second, which an Echo Show 5 1st gen decodes with room to spare; failing that, the
// tallest up to 480 lines at any rate; failing that, the shortest there is. (A 720p at 60 frames
// takes two of its four cores to decode, before the screen and the sound.)
func choose(vs []variant) (variant, bool) {
	var best variant
	found := false
	better := func(v variant, maxH int, maxFPS float64) {
		if v.height > maxH || (maxFPS > 0 && v.fps > maxFPS+0.5) {
			return
		}
		if !found || v.height > best.height || (v.height == best.height && v.bw > best.bw) {
			best, found = v, true
		}
	}
	h264 := vs[:0:0]
	for _, v := range vs {
		if strings.Contains(v.codecs, "avc1") && strings.Contains(v.codecs, "mp4a") && !v.noSound {
			h264 = append(h264, v)
		}
	}
	if len(h264) == 0 {
		// None with its sound found: a silent picture is better than nothing.
		for _, v := range vs {
			if strings.Contains(v.codecs, "avc1") {
				h264 = append(h264, v)
			}
		}
	}
	for _, v := range h264 {
		better(v, 720, 30)
	}
	if !found {
		for _, v := range h264 {
			better(v, 480, 0)
		}
	}
	if !found {
		for _, v := range h264 {
			if !found || v.height < best.height {
				best, found = v, true
			}
		}
	}
	return best, found
}
