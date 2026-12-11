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
	"time"
)

// Resolving: from a video's id to an address the player plays. The Show asks YouTube's player API
// itself, as YouTube's iOS production app (IOS_PRODUCER) does: that client is answered with an HLS
// manifest of H.264 renditions with no signature to work out and no token to show, so neither
// JavaScript nor anything on another machine is needed. Each rendition is picture alone; the AAC sound
// it is meant for is a stream of its own, the one its AUDIO group names (variants). It is
// the part YouTube changes most: when it stops working, this is where to look first (the clients
// yt-dlp keeps in yt_dlp/extractor/youtube/_base.py say what YouTube answers now).

// client is the YouTube client the Show asks as.
var client = struct {
	name, version, num, ua string
	ctx                    map[string]any
}{
	name: "IOS_PRODUCER", version: "0.147.945", num: "92",
	ua: "com.google.ios.youtubeproducer/0.147.945 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
	ctx: map[string]any{
		"clientName": "IOS_PRODUCER", "clientVersion": "0.147.945", "deviceMake": "Apple",
		"deviceModel": "iPhone16,2", "osName": "iPhone", "osVersion": "18.3.2.22D82", "hl": "en", "gl": "US",
		"userAgent": "com.google.ios.youtubeproducer/0.147.945 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
	},
}

// playerURL is YouTube's player API; a variable for the tests.
var playerURL = "https://www.youtube.com/youtubei/v1/player?prettyPrint=false"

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
// live only to signed-in viewers): its reason is said with it.
var errNotPlayable = errors.New("ytcast: YouTube will not play this video here")

// resolve is the rendition of the video id to play.
func resolve(ctx context.Context, id string) (stream, error) {
	if !videoIDRe.MatchString(id) {
		return stream{}, fmt.Errorf("ytcast: not a video id: %q", id)
	}
	body, _ := json.Marshal(map[string]any{"context": map[string]any{"client": client.ctx}, "videoId": id,
		"contentCheckOk": true, "racyCheckOk": true})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, playerURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", client.ua)
	req.Header.Set("X-Youtube-Client-Name", client.num)
	req.Header.Set("X-Youtube-Client-Version", client.version)
	req.Header.Set("Origin", "https://www.youtube.com")
	b, err := do(req)
	if err != nil {
		return stream{}, err
	}
	var p struct {
		Playability struct {
			Status string `json:"status"`
			Reason string `json:"reason"`
		} `json:"playabilityStatus"`
		Streaming struct {
			HLS      string     `json:"hlsManifestUrl"`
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
		return stream{}, fmt.Errorf("%w: %s %s", errNotPlayable, p.Playability.Status, p.Playability.Reason)
	}
	secs, _ := strconv.Atoi(p.Details.Length)
	dur := time.Duration(secs) * time.Second
	// The files first: one for the picture and one for the sound, which the player moves through by
	// asking for parts of them. YouTube's HLS playlists are the second choice: for some videos the
	// renditions they list answer 404.
	if v, a, ok := chooseFiles(p.Streaming.Adaptive); ok {
		return stream{url: v.URL, audio: a.URL, title: p.Details.Title, dur: dur,
			pick: variant{height: v.Height, fps: float64(v.FPS), codecs: v.MimeType}}, nil
	}
	if p.Streaming.HLS == "" {
		return stream{}, fmt.Errorf("%w: no stream offered", errNotPlayable)
	}
	vs, err := manifest(ctx, p.Streaming.HLS)
	if err != nil {
		return stream{}, err
	}
	v, ok := choose(vs)
	if !ok {
		return stream{}, fmt.Errorf("%w: no H.264 rendition", errNotPlayable)
	}
	return stream{url: v.url, audio: v.audio, title: p.Details.Title, dur: dur, pick: v}, nil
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
	var pics []variant
	byURL := map[string]mp4Track{}
	for _, t := range ts {
		if t.URL == "" {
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
func manifest(ctx context.Context, u string) ([]variant, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", client.ua)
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
