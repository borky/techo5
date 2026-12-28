package home

import (
	"image"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
)

// SlideshowPair returns the outgoing and incoming slideshow photos along with the fade progress
// while a photo crossfade is under way, so the display's GPU compositor can blend the two textures
// directly at 60 fps instead of blending 4 MB per frame on the CPU.
func (f *Feature) SlideshowPair() (prev, cur *image.RGBA, elapsed, dur time.Duration, ok bool) {
	mode := config.Get().Home.Slideshow.Mode
	if (mode != config.SlideshowBackground && mode != config.SlideshowScreensaver) || f.SlideshowArtActive() {
		return nil, nil, 0, 0, false
	}
	f.mu.Lock()
	p, c, at := f.slideshow.prev, f.slideshow.image, f.slideshow.at
	fade := f.slideshowFadeNow()
	f.mu.Unlock()
	if p == nil || c == nil || p.Rect != c.Rect || p.Rect.Empty() {
		return nil, nil, 0, 0, false
	}
	el := time.Since(at)
	if el < 0 {
		el = 0
	}
	if el >= fade {
		return nil, nil, 0, 0, false
	}
	return p, c, el, fade, true
}
