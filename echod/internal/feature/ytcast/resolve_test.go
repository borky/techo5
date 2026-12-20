//go:build !dot && !panel

package ytcast

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const master = `#EXTM3U
#EXT-X-INDEPENDENT-SEGMENTS
#EXT-X-MEDIA:URI="https://example.invalid/a233.m3u8",TYPE=AUDIO,GROUP-ID="233",NAME="Default",DEFAULT=YES,AUTOSELECT=YES
#EXT-X-MEDIA:URI="https://example.invalid/a234.m3u8",TYPE=AUDIO,GROUP-ID="234",NAME="Default",DEFAULT=YES,AUTOSELECT=YES
#EXT-X-STREAM-INF:BANDWIDTH=310508,CODECS="avc1.4D4015,mp4a.40.5",RESOLUTION=426x240,FRAME-RATE=30,VIDEO-RANGE=SDR
https://example.invalid/240.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1200000,CODECS="avc1.4D401E,mp4a.40.2",RESOLUTION=854x480,FRAME-RATE=30,VIDEO-RANGE=SDR,AUDIO="234"
https://example.invalid/480.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=3801024,CODECS="avc1.4D4020,mp4a.40.2",RESOLUTION=1280x720,FRAME-RATE=60,VIDEO-RANGE=SDR
https://example.invalid/720p60.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,CODECS="vp09.00.40.08,mp4a.40.2",RESOLUTION=1920x1080,FRAME-RATE=30
https://example.invalid/vp9.m3u8
`

// The renditions are read with their codecs whole (the comma inside the quotes is not a new attribute),
// and the one played is H.264 with sound: 480 lines when the 720 is at 60 frames a second.
func TestChooseSkips720At60(t *testing.T) {
	vs := variants(strings.NewReader(master))
	if len(vs) != 4 || vs[1].codecs != "avc1.4D401E,mp4a.40.2" || vs[2].height != 720 || vs[2].fps != 60 {
		t.Fatalf("variants = %+v", vs)
	}
	v, ok := choose(vs)
	if !ok || v.url != "https://example.invalid/480.m3u8" || v.audio != "https://example.invalid/a234.m3u8" {
		t.Fatalf("choose = %+v, %v", v, ok)
	}
}

// A 720 at 30 frames a second is the one played where there is one.
func TestChoose720At30(t *testing.T) {
	vs := variants(strings.NewReader(master + "#EXT-X-STREAM-INF:BANDWIDTH=2500000,CODECS=\"avc1.4D401F,mp4a.40.2\",RESOLUTION=1280x720,FRAME-RATE=30\nhttps://example.invalid/720p30.m3u8\n"))
	if v, ok := choose(vs); !ok || v.url != "https://example.invalid/720p30.m3u8" {
		t.Fatalf("choose = %+v, %v", v, ok)
	}
}

// Only a 720 at 60 and nothing at 480 or below: the shortest there is still plays.
func TestChooseFallsBackToTheShortest(t *testing.T) {
	vs := []variant{{url: "a", height: 1080, fps: 60, codecs: "avc1,mp4a"}, {url: "b", height: 720, fps: 60, codecs: "avc1,mp4a"}}
	if v, ok := choose(vs); !ok || v.url != "b" {
		t.Fatalf("choose = %+v, %v", v, ok)
	}
	if _, ok := choose([]variant{{url: "c", height: 480, codecs: "vp09,mp4a"}}); ok {
		t.Fatal("a VP9 rendition chosen")
	}
}

func TestSplitIDsAndSeconds(t *testing.T) {
	if got := splitIDs("abcdefghijk, bad id,ABCDEFGHIJ_"); len(got) != 2 || got[1] != "ABCDEFGHIJ_" {
		t.Fatalf("splitIDs = %v", got)
	}
	if seconds("74.5").Milliseconds() != 74500 || seconds("x") != 0 || seconds("-3") != 0 {
		t.Fatal("seconds")
	}
}

// The player API is asked as IOS_PRODUCER, then IOS, then ANDROID_VR, each with a fresh request and
// no forced gl=US. A client that is refused (LOGIN_REQUIRED, UNPLAYABLE) hands over to the next;
// a muxed H.264/AAC progressive MP4 in streamingData.formats plays with no separate audio stream.
func TestResolveMultiClientFallbackAndMuxed(t *testing.T) {
	const muxedURL = "https://example.invalid/muxed-18.mp4"

	t.Run("fallback to a muxed format", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(b, &req)
			mu.Lock()
			bodies = append(bodies, req)
			mu.Unlock()
			ctx, _ := req["context"].(map[string]any)
			client, _ := ctx["client"].(map[string]any)
			switch client["clientName"] {
			case "IOS_PRODUCER":
				_, _ = w.Write([]byte(`{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you're not a bot"}}`))
			case "IOS":
				_, _ = w.Write([]byte(`{"playabilityStatus":{"status":"UNPLAYABLE","reason":"This video is unavailable"}}`))
			case "ANDROID":
				_, _ = w.Write([]byte(`{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you're not a bot"}}`))
			case "ANDROID_VR":
				_, _ = w.Write([]byte(`{"playabilityStatus":{"status":"OK"},` +
					`"videoDetails":{"title":"Muxed video","lengthSeconds":"74"},` +
					`"streamingData":{"formats":[{"url":"` + muxedURL +
					`","mimeType":"video/mp4; codecs=\"avc1.42001E, mp4a.40.2\"","height":360,"fps":30,"bitrate":900000}]}}`))
			default:
				t.Errorf("unexpected client asked: %v", client["clientName"])
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer srv.Close()
		old := playerURL
		playerURL = srv.URL
		t.Cleanup(func() { playerURL = old })

		st, err := resolve(context.Background(), "abcdefghijk")
		if err != nil {
			t.Fatalf("resolve = %v, want the muxed stream", err)
		}
		if st.url != muxedURL {
			t.Fatalf("resolve stream url = %q, want %q", st.url, muxedURL)
		}
		if st.audio != "" {
			t.Fatalf("resolve stream audio = %q, want empty (the muxed file carries its own sound)", st.audio)
		}
		if st.title != "Muxed video" || st.dur != 74*time.Second {
			t.Fatalf("resolve stream title/dur = %q %v, want %q 74s", st.title, st.dur, "Muxed video")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 4 {
			t.Fatalf("%d player requests, want one per client (4)", len(bodies))
		}
		for i, req := range bodies {
			ctx, _ := req["context"].(map[string]any)
			client, _ := ctx["client"].(map[string]any)
			if _, has := client["gl"]; has {
				t.Fatalf("request %d forced a gl field: %v", i, client["gl"])
			}
			if _, has := req["gl"]; has {
				t.Fatalf("request %d sent a top-level gl field: %v", i, req["gl"])
			}
		}
	})

	t.Run("a refused video leaks nothing", func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"SECRET_REASON_TOKEN"}}`))
		}))
		defer srv.Close()
		old := playerURL
		playerURL = srv.URL
		t.Cleanup(func() { playerURL = old })

		_, err := resolve(context.Background(), "abcdefghijk")
		if !errors.Is(err, errNotPlayable) {
			t.Fatalf("resolve err = %v, want errNotPlayable", err)
		}
		if got := failure(err); got != "unavailable (login_required)" {
			t.Fatalf("failure(err) = %q, want %q", got, "unavailable (login_required)")
		}
		if strings.Contains(err.Error(), "SECRET_REASON_TOKEN") || strings.Contains(failure(err), "SECRET_REASON_TOKEN") {
			t.Fatalf("the server's reason leaked: err = %q, failure = %q", err.Error(), failure(err))
		}
		mu.Lock()
		defer mu.Unlock()
		if n != 4 {
			t.Fatalf("%d player requests, want all 4 clients tried", n)
		}
	})
}

// chooseMuxed takes only progressive H.264+AAC MP4 formats with a URL of their own: an empty URL,
// a codec without avc1 or without mp4a, and a sound-alone file are all passed over, and the tallest
// that fits the player's ceiling is chosen.
func TestChooseMuxed(t *testing.T) {
	tracks := []mp4Track{
		{URL: "", MimeType: `video/mp4; codecs="avc1.42001E, mp4a.40.2"`, Height: 720, FPS: 30, Bitrate: 9e6}, // no URL: skipped
		{URL: "https://example.invalid/vp9.mp4", MimeType: `video/mp4; codecs="vp9, mp4a.40.2"`, Height: 720, FPS: 30},
		{URL: "https://example.invalid/opus.mp4", MimeType: `video/mp4; codecs="avc1.42001E, opus"`, Height: 720, FPS: 30},
		{URL: "https://example.invalid/audio.mp4", MimeType: `audio/mp4; codecs="mp4a.40.2"`, Bitrate: 128000},
		{URL: "https://example.invalid/muxed-360.mp4", MimeType: `video/mp4; codecs="avc1.4D401E, mp4a.40.2"`, Height: 360, FPS: 30, Bitrate: 400000},
		{URL: "https://example.invalid/muxed-720.mp4", MimeType: `video/mp4; codecs="avc1.4D401F, mp4a.40.2"`, Height: 720, FPS: 30, Bitrate: 1500000},
	}
	v, ok := chooseMuxed(tracks)
	if !ok || v.URL != "https://example.invalid/muxed-720.mp4" || v.Height != 720 {
		t.Fatalf("chooseMuxed = %+v, %v", v, ok)
	}
	if _, ok := chooseMuxed(nil); ok {
		t.Fatal("chooseMuxed found a stream in nothing")
	}
	if _, ok := chooseMuxed(tracks[:4]); ok {
		t.Fatal("chooseMuxed picked a URL-less, non-avc1, non-mp4a or sound-alone format")
	}
}

func TestAdBlockRejectsAdStreamURLs(t *testing.T) {
	for _, u := range []string{
		"https://googleads.g.doubleclick.net/pagead/id",
		"https://rr1.googlevideo.com/videoplayback?adformat=15_2_1",
		"https://rr1.googlevideo.com/videoplayback?expire=1&oad=5200",
	} {
		if !isAdStreamURL(u) {
			t.Errorf("isAdStreamURL(%q) = false, want true", u)
		}
	}
	if isAdStreamURL("https://rr1---sn-abc.googlevideo.com/videoplayback?itag=18") {
		t.Error("clean googlevideo URL flagged as ad")
	}

	tracks := []mp4Track{
		{URL: "https://googleads.g.doubleclick.net/pagead/video.mp4", MimeType: `video/mp4; codecs="avc1.64001f, mp4a.40.2"`, Height: 720, FPS: 30},
		{URL: "https://rr1.googlevideo.com/videoplayback?itag=18", MimeType: `video/mp4; codecs="avc1.42001E, mp4a.40.2"`, Height: 360, FPS: 30},
	}
	got, ok := chooseMuxed(tracks)
	if !ok || got.Height != 360 {
		t.Fatalf("chooseMuxed = (%+v, %v), want clean 360p stream (skipping 720p ad URL)", got, ok)
	}

	// Disabling AdBlock via RegisterAdBlockChecker allows stream fallback through.
	t.Cleanup(func() { RegisterAdBlockChecker(nil) })
	RegisterAdBlockChecker(func() bool { return false })
	gotOff, ok := chooseMuxed(tracks)
	if !ok || gotOff.Height != 720 {
		t.Fatalf("chooseMuxed with AdBlock off = (%+v, %v), want 720p stream", gotOff, ok)
	}
}
