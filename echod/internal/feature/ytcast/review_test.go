//go:build !dot && !panel

package ytcast

import (
	"net/http/httptest"
	"testing"
)

// A launch from an app is taken; one from a web page (which a browser sends with no question asked)
// is not: it would pair a phone of the page's choosing for good.
func TestLaunchOnlyFromAnApp(t *testing.T) {
	for origin, want := range map[string]bool{
		"":                                   true,
		"package:com.google.android.youtube": true,
		"https://www.youtube.com":            true,
		"http://evil.example":                false,
		"https://evil.example":               false,
		"null":                               false,
		"file://":                            false,
	} {
		r := httptest.NewRequest("POST", appPath, nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if got := fromApp(r); got != want {
			t.Errorf("fromApp(Origin %q) = %v, want %v", origin, got, want)
		}
	}
}

// A rendition whose AUDIO group the manifest does not list is passed over for one with its sound.
func TestChoosePrefersARenditionWithItsSound(t *testing.T) {
	vs := []variant{
		{url: "silent", height: 720, fps: 30, codecs: "avc1,mp4a", noSound: true},
		{url: "with sound", height: 480, fps: 30, codecs: "avc1,mp4a", audio: "a"},
	}
	if v, ok := choose(vs); !ok || v.url != "with sound" {
		t.Fatalf("choose = %+v", v)
	}
}

// The phones a loungeStatus lists are its remote controls; the screen itself is listed too.
func TestRemotes(t *testing.T) {
	if n := remotes(`[{"type":"LOUNGE_SCREEN"},{"type":"REMOTE_CONTROL"},{"type":"REMOTE_CONTROL"}]`); n != 2 {
		t.Fatalf("remotes = %d", n)
	}
	if n := remotes(`[{"type":"LOUNGE_SCREEN"}]`); n != 0 {
		t.Fatalf("remotes = %d", n)
	}
	if n := remotes(`not json`); n != -1 {
		t.Fatalf("remotes = %d", n)
	}
}

// The files are chosen as the renditions are, the sound being the AAC with the most bits; one with no
// address of its own is passed over, and with no sound there is no pair.
func TestChooseFiles(t *testing.T) {
	ts := []mp4Track{
		{URL: "v1080", MimeType: `video/mp4; codecs="avc1.640028"`, Height: 1080, FPS: 30},
		{URL: "v720", MimeType: `video/mp4; codecs="avc1.4D401F"`, Height: 720, FPS: 30},
		{URL: "", MimeType: `video/mp4; codecs="avc1.4D401F"`, Height: 720, FPS: 30, Bitrate: 9e6},
		{URL: "vp9", MimeType: `video/webm; codecs="vp9"`, Height: 720, FPS: 30},
		{URL: "a48", MimeType: `audio/mp4; codecs="mp4a.40.5"`, Bitrate: 48000},
		{URL: "a128", MimeType: `audio/mp4; codecs="mp4a.40.2"`, Bitrate: 128000},
		{URL: "opus", MimeType: `audio/webm; codecs="opus"`, Bitrate: 160000},
	}
	v, a, ok := chooseFiles(ts)
	if !ok || v.URL != "v720" || a.URL != "a128" {
		t.Fatalf("chooseFiles = %q %q %v", v.URL, a.URL, ok)
	}
	if _, _, ok := chooseFiles(ts[:2]); ok {
		t.Fatal("a picture with no sound chosen")
	}
}
