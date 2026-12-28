package home

import (
	"testing"
	"time"
)

// TestSlideshowPairUsesSwipeFadeDuration verifies MF2: SlideshowPair matches slideshowFadeNow()
// (400 ms after a swipe vs 900 ms on normal auto-advance) so GPU crossfade and SlideshowTransitioning
// stay synchronized.
func TestSlideshowPairUsesSwipeFadeDuration(t *testing.T) {
	f := slideshowFeature(t, &moreImmich{}, screensaver, wide1, wide2, wide3)
	f.advanceSlideshow()
	due(f)
	f.advanceSlideshow()

	// Normal auto-advance uses slideshowFade (900 ms).
	_, _, _, dur, ok := f.SlideshowPair()
	if !ok || dur != slideshowFade {
		t.Fatalf("normal crossfade: ok=%v dur=%v, want true %v", ok, dur, slideshowFade)
	}

	// Swiped photo uses slideshowSwipeFade (400 ms).
	f.step(-1)
	_, _, _, dur, ok = f.SlideshowPair()
	if !ok || dur != slideshowSwipeFade {
		t.Fatalf("swipe crossfade: ok=%v dur=%v, want true %v", ok, dur, slideshowSwipeFade)
	}

	// Halfway between 400 ms and 900 ms, both SlideshowTransitioning and SlideshowPair must be done.
	f.mu.Lock()
	f.slideshow.at = time.Now().Add(-(slideshowSwipeFade + slideshowFade) / 2)
	f.mu.Unlock()
	if f.SlideshowTransitioning() {
		t.Fatal("SlideshowTransitioning still true past swipe fade")
	}
	if _, _, _, _, ok := f.SlideshowPair(); ok {
		t.Fatal("SlideshowPair still active past swipe fade (desynced from SlideshowTransitioning)")
	}
}
