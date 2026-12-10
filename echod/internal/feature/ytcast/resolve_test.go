//go:build !dot && !panel

package ytcast

import (
	"strings"
	"testing"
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
