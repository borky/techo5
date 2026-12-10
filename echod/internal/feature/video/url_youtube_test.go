package video

import (
	"net/url"
	"strings"
	"testing"
)

// A YouTube stream's address keeps only its host in the log: its path carries the viewer's public
// address (fork-only, feature/ytcast).
func TestRedactedYouTubeStream(t *testing.T) {
	u, _ := url.Parse("https://manifest.googlevideo.com/api/manifest/hls_playlist/expire/1/ip/203.0.113.7/id/x/playlist/index.m3u8")
	got := Redacted(u)
	if strings.Contains(got, "203.0.113.7") || !strings.HasPrefix(got, "https://manifest.googlevideo.com/") {
		t.Fatalf("Redacted = %q", got)
	}
	plain, _ := url.Parse("http://192.0.2.20:8096/Videos/clip.mp4?api_key=secret")
	if got := Redacted(plain); got != "http://192.0.2.20:8096/Videos/clip.mp4?…" {
		t.Fatalf("Redacted = %q", got)
	}
}
