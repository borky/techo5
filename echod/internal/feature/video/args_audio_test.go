//go:build !dot

package video

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// A video whose sound is a stream of its own (Request.Audio, fork-only) is decoded from two inputs:
// the picture from the first, the sound from the second, each opened with the network options and
// moved to the same start.
func TestDecodeArgsWithSeparateSound(t *testing.T) {
	info := Info{VideoIndex: 0, AudioIndex: 0, Width: 854, Height: 480, FPS: 25}
	a := DecodeArgs(Decoding{URL: "https://example.invalid/v.m3u8", Audio: "https://example.invalid/a.m3u8",
		Info: info, Screen: Screen{W: 960, H: 480}, Start: 90 * time.Second})
	line := strings.Join(a, " ")
	if strings.Count(line, "-ss 90.000") != 2 || strings.Count(line, "-protocol_whitelist") != 2 {
		t.Fatalf("both inputs not opened and moved alike: %s", line)
	}
	vi, ai := slices.Index(a, "https://example.invalid/v.m3u8"), slices.Index(a, "https://example.invalid/a.m3u8")
	if vi < 0 || ai < vi {
		t.Fatalf("inputs out of order: %s", line)
	}
	if !strings.Contains(line, "-map 0:v:0 ") || !strings.Contains(line, "-map 1:a:0 ") {
		t.Fatalf("picture and sound not taken from their inputs: %s", line)
	}
	if one := DecodeArgs(Decoding{URL: "https://example.invalid/v.mp4", Info: info, Screen: Screen{W: 960, H: 480}}); slices.Contains(one, "1:a:0") {
		t.Fatalf("a video with its own sound given a second input: %s", strings.Join(one, " "))
	}
}
