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
