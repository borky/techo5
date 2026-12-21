//go:build !dot

package display

import (
	"image"
	"math"
	"time"
)

// gpuAnimTouch records an active GPU vertex-shader scroll or horizontal slide transition so touch
// hit-testing maps screen taps onto the visibly displayed position during the 70–160 ms ease
// instead of jumping immediately to the unseen destination coordinates.
type gpuAnimTouch struct {
	active       bool
	list         image.Rectangle
	fromScroll   float64
	toScroll     int
	scrollDur    float64
	at           time.Time
	slideDistX   float64
	slideDur     float64
	slideElapsed float64
}

func newGPUAnimTouch(list image.Rectangle, fromScroll float64, toScroll int, scrollDurSec float32, at time.Time, slideDistX, slideDurSec, slideElapsedSec float32) gpuAnimTouch {
	sDur := float64(scrollDurSec)
	slDur := float64(slideDurSec)
	active := (sDur > 0.001 && math.Abs(fromScroll-float64(toScroll)) > 0.5) ||
		(slDur > 0.001 && math.Abs(float64(slideDistX)) > 0.5)
	if !active {
		return gpuAnimTouch{}
	}
	return gpuAnimTouch{
		active:       true,
		list:         list,
		fromScroll:   fromScroll,
		toScroll:     toScroll,
		scrollDur:    sDur,
		at:           at,
		slideDistX:   float64(slideDistX),
		slideDur:     slDur,
		slideElapsed: float64(slideElapsedSec),
	}
}

// offsetsAt computes the exact delta (curScroll - toScroll) and horizontal slideX at now using the
// identical 1 - u^3 cubic ease-out curve used in fxTexQuadShaderTemplate / fxQuadSDFShader.
func (a gpuAnimTouch) offsetsAt(now time.Time) (scrollDelta int, slideX int, active bool) {
	if !a.active || a.at.IsZero() {
		return 0, 0, false
	}
	since := now.Sub(a.at).Seconds()
	if since < 0 {
		since = 0
	}
	if a.scrollDur > 0.001 && since < a.scrollDur {
		u := 1.0 - since/a.scrollDur
		cur := a.fromScroll + (float64(a.toScroll)-a.fromScroll)*(1.0-u*u*u)
		scrollDelta = int(math.Round(cur)) - a.toScroll
		if scrollDelta != 0 {
			active = true
		}
	}
	if a.slideDur > 0.001 && since+a.slideElapsed < a.slideDur {
		u := 1.0 - (since+a.slideElapsed)/a.slideDur
		slideX = int(math.Round(a.slideDistX * u * u * u))
		if slideX != 0 {
			active = true
		}
	}
	return scrollDelta, slideX, active
}

// mapPoint inverse-maps a screen tap coordinate pt at now into the destination zone coordinate
// space published for the settled frame.
func (a gpuAnimTouch) mapPoint(pt image.Point, now time.Time) image.Point {
	dScroll, slideX, active := a.offsetsAt(now)
	if !active {
		return pt
	}
	mapped := image.Pt(pt.X-slideX, pt.Y)
	if a.list.Empty() || mapped.In(a.list) {
		mapped.Y += dScroll
	}
	return mapped
}

func (r *paint) retimeZoneAnim(at time.Time) {
	r.zmu.Lock()
	if r.zoneAnim.active {
		r.zoneAnim.at = at
	}
	r.zmu.Unlock()
}

func (r *paint) retimeDashAnim(at time.Time) {
	r.zmu.Lock()
	if r.dashAnim.active {
		r.dashAnim.at = at
	}
	r.zmu.Unlock()
}

// zoneInAnimated matches a tap against zones shifted to the visually displayed scroll/slide
// coordinates. Whenever anim.active is true, the published zone slice carries unclipped rows
// covering the swept animation range, so rows MUST remain clipped to anim.list even once the
// instantaneous offsets have settled to zero.
func zoneInAnimated(zones []zone, anim gpuAnimTouch, p image.Point, slop int, now time.Time) (zone, bool) {
	if !anim.active || len(zones) == 0 {
		return zoneIn(zones, p, slop)
	}
	dScroll, slideX, _ := anim.offsetsAt(now)
	clip := anim.list.Add(image.Pt(slideX, 0))
	shifted := make([]zone, 0, len(zones))
	for _, z := range zones {
		switch z.kind {
		case zoneRow, zoneOption:
			z.r = z.r.Add(image.Pt(slideX, -dScroll))
			if !clip.Empty() {
				z.r = z.r.Intersect(clip)
				if z.r.Empty() {
					continue
				}
			}
		case zoneTab:
			if slideX != 0 {
				z.r = z.r.Add(image.Pt(slideX, 0))
			}
		case zoneDone:
			// Drawer close X lives inside the sliding panel; backdrop dismiss left of panel does not.
			if slideX != 0 && !anim.list.Empty() && z.r.Min.X >= anim.list.Min.X {
				z.r = z.r.Add(image.Pt(slideX, 0))
			}
		}
		shifted = append(shifted, z)
	}
	return zoneIn(shifted, p, slop)
}
