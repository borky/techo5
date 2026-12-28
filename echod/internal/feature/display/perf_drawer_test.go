//go:build !dot && !spot

package display

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/touch"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

// The cached drawer chrome (drawerBase) produces the exact same pixels as drawing fresh across
// scrolling, tab changes, palette changes, held presses, empty-tab notes, open pickers and underFor
// refreshes, and releases its buffer when the drawer closes.
func TestDrawerBaseCacheMatchesFresh(t *testing.T) {
	keepPalette(t)
	oldPreview := skinPreview
	t.Cleanup(func() { skinPreview = oldPreview })
	skinPreview = skinFieldNotes
	applyTheme(current())

	at := time.Date(2026, 10, 4, 14, 7, 0, 0, time.Local)
	cams := []config.Camera{
		{Name: "Front Door", Entity: "camera.front"},
		{Name: "Back Yard", Entity: "camera.back"},
		{Name: "Garage", Entity: "camera.garage"},
		{Name: "Driveway", Entity: "camera.drive"},
		{Name: "Porch", Entity: "camera.porch"},
		{Name: "Garden", Entity: "camera.garden"},
		{Name: "Side Gate", Entity: "camera.side"},
	}
	radio := home.Radio{
		Configured: true,
		Source:     config.RadioPopular,
		Sources:    2,
		Stations:   []string{"Station One", "Station Two", "Station Three", "Station Four", "Station Five", "Station Six", "Station Seven", "Station Eight"},
	}
	draw := func(r *renderer, s scene) []byte {
		r.draw(s)
		return append([]byte(nil), r.dst.Pix...)
	}
	fresh := func(s scene) []byte {
		return draw(newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800))), s)
	}

	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	for _, tc := range []struct {
		name   string
		mutate func()
		s      scene
	}{
		{"open cameras", nil, scene{now: at, phase: "idle", showDrawer: true, drawerTab: drawerCameras, cameras: cams, radio: radio}},
		{"scroll cameras (cached base)", nil, scene{now: at.Add(100 * time.Millisecond), phase: "idle", showDrawer: true, drawerTab: drawerCameras, drawerScroll: 120, cameras: cams, radio: radio}},
		{"held press over cached base", nil, scene{now: at.Add(150 * time.Millisecond), phase: "idle", showDrawer: true, drawerTab: drawerCameras, drawerScroll: 120, cameras: cams, radio: radio, press: pressView{on: true, at: image.Pt(700, 200)}}},
		{"swap to radio", nil, scene{now: at.Add(200 * time.Millisecond), phase: "idle", showDrawer: true, drawerTab: drawerRadio, cameras: cams, radio: radio}},
		{"scroll radio (cached base)", nil, scene{now: at.Add(300 * time.Millisecond), phase: "idle", showDrawer: true, drawerTab: drawerRadio, drawerScroll: 140, cameras: cams, radio: radio}},
		{"open picker over radio", nil, scene{now: at.Add(350 * time.Millisecond), phase: "idle", showDrawer: true, drawerTab: drawerRadio, drawerScroll: 140, drawerPick: "radiosource", cameras: cams, radio: radio}},
		{"empty cameras tab with note", nil, scene{now: at.Add(400 * time.Millisecond), phase: "idle", showDrawer: true, drawerTab: drawerCameras, radio: radio}},
		{"palette change within underFor", func() { amber = color.RGBA{0x44, 0x88, 0xcc, 0xff} }, scene{now: at.Add(450 * time.Millisecond), phase: "idle", showDrawer: true, drawerTab: drawerRadio, drawerScroll: 140, cameras: cams, radio: radio}},
		{"after underFor refresh", nil, scene{now: at.Add(underFor + 100*time.Millisecond), phase: "idle", showDrawer: true, drawerTab: drawerRadio, drawerScroll: 140, cameras: cams, radio: radio}},
		{"close drawer", nil, scene{now: at.Add(underFor + 200*time.Millisecond), phase: "idle", showDrawer: false, drawerTab: drawerRadio, cameras: cams, radio: radio}},
	} {
		if tc.mutate != nil {
			tc.mutate()
		}
		got := draw(r, tc.s)
		want := fresh(tc.s)
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: cached drawer output differs from fresh render", tc.name)
		}
		if !tc.s.showDrawer && r.drawerBase != nil {
			t.Fatalf("%s: drawerBase was not released when drawer closed", tc.name)
		}
	}
}

// Fast integer blending in roundBlendSkip (with covered center skipped) matches full roundBlend
// everywhere outside the covered center, and cardTwoDraw's opaque fill overwrites the center.
func TestRoundBlendSkipMatchesFullOutsideCovered(t *testing.T) {
	b := image.Rect(40, 40, 240, 180)
	covered := b.Inset(20)
	rad := 14.0
	c := color.RGBA{0, 0, 0, 255}
	alpha := 0.25

	mk := func() *paint {
		img := image.NewRGBA(image.Rect(0, 0, 280, 220))
		for i := 0; i < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 200, 150, 100, 255
		}
		return &paint{dst: img, w: 280, h: 220}
	}
	a, d := mk(), mk()
	a.roundBlend(b, rad, c, alpha)
	d.roundBlendSkip(b, rad, c, alpha, covered)

	for y := 0; y < 220; y++ {
		for x := 0; x < 280; x++ {
			if image.Pt(x, y).In(covered) {
				continue
			}
			i := a.dst.PixOffset(x, y)
			if !bytes.Equal(a.dst.Pix[i:i+4], d.dst.Pix[i:i+4]) {
				t.Fatalf("pixel (%d,%d): full=%v skip=%v", x, y, a.dst.Pix[i:i+4], d.dst.Pix[i:i+4])
			}
		}
	}
}

// cardTextureOverlay's integer interior path matches a per-pixel blendAt reference, including for a
// card partly clipped off the left and top edges with an odd texture width.
func TestCardTextureOverlayMatchesReference(t *testing.T) {
	tex := image.NewNRGBA(image.Rect(0, 0, 7, 5))
	for y := range 5 {
		for x := range 7 {
			off := tex.PixOffset(x, y)
			tex.Pix[off] = uint8((x*37 + y*53) & 0xff)
			tex.Pix[off+1] = uint8((x*71 + y*19) & 0xff)
			tex.Pix[off+2] = uint8((x*13 + y*89) & 0xff)
			switch (x + y) % 4 {
			case 0:
				tex.Pix[off+3] = 0
			case 1:
				tex.Pix[off+3] = 255
			default:
				tex.Pix[off+3] = uint8(40 + ((x*29 + y*41) % 200))
			}
		}
	}
	mk := func() *paint {
		img := image.NewRGBA(image.Rect(0, 0, 120, 90))
		for y := range 90 {
			for x := range 120 {
				off := img.PixOffset(x, y)
				img.Pix[off], img.Pix[off+1], img.Pix[off+2], img.Pix[off+3] = uint8(x+30), uint8(y+40), 110, 255
			}
		}
		return &paint{dst: img, w: 120, h: 90}
	}
	// Card partly off the left and top edges so (midStart - b.Min.X) > 0 and clipping runs.
	b := image.Rect(-13, -9, 95, 73)
	rad := 14.0

	got, ref := mk(), mk()
	got.cardTextureOverlay(b, rad, tex)

	// Reference per-pixel implementation.
	tw, th := tex.Bounds().Dx(), tex.Bounds().Dy()
	x0, y0, x1, y1 := rectF(b)
	corner := min(int(math.Ceil(rad))+1, b.Dx()/2)
	area := b.Intersect(ref.dst.Rect)
	for y := area.Min.Y; y < area.Max.Y; y++ {
		ty := (y - b.Min.Y) % th
		rowOff := ty * tex.Stride
		py := float64(y) + 0.5
		inCornerRow := y < b.Min.Y+corner || y >= b.Max.Y-corner
		for x := area.Min.X; x < area.Max.X; x++ {
			cov := 1.0
			if inCornerRow && (x < b.Min.X+corner || x >= b.Max.X-corner) {
				cov = clamp01(0.5 - rrDist(float64(x)+0.5, py, x0, y0, x1, y1, rad))
				if cov <= 0 {
					continue
				}
			}
			off := rowOff + ((x-b.Min.X)%tw)*4
			ta := tex.Pix[off+3]
			if ta == 0 {
				continue
			}
			ref.blendAt(x, y, color.RGBA{tex.Pix[off], tex.Pix[off+1], tex.Pix[off+2], 255}, cov*float64(ta)/255)
		}
	}

	if !bytes.Equal(got.dst.Pix, ref.dst.Pix) {
		for y := range 90 {
			for x := range 120 {
				i := got.dst.PixOffset(x, y)
				if !bytes.Equal(got.dst.Pix[i:i+4], ref.dst.Pix[i:i+4]) {
					t.Fatalf("pixel (%d,%d): got=%v ref=%v", x, y, got.dst.Pix[i:i+4], ref.dst.Pix[i:i+4])
				}
			}
		}
	}
}

// rowMetrics cache returns identical heights/lines to a fresh renderer and invalidates on card width.
func TestRowMetricsCache(t *testing.T) {
	keepPalette(t)
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	fresh := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	row := settingRow{
		id: "long", label: "A reasonably long setting label that will wrap cleanly on a narrow card",
		sub: "Helpful description text beneath the label that also wraps when narrowed", kind: ctlButton, button: "Show",
	}
	wide := image.Rect(0, 0, 900, 700)
	narrow := image.Rect(0, 0, 340, 700)

	h1, l1, s1 := r.rowMetrics(wide, row)
	h2, l2, s2 := r.rowMetrics(wide, row)
	wf, lf, sf := fresh.rowMetrics(wide, row)
	if h1 != h2 || h1 != wf || !slices.Equal(l1, l2) || !slices.Equal(l1, lf) || !slices.Equal(s1, s2) || !slices.Equal(s1, sf) {
		t.Fatalf("wide mismatch: (%d,%v,%v) vs cached (%d,%v,%v) vs fresh (%d,%v,%v)", h1, l1, s1, h2, l2, s2, wf, lf, sf)
	}
	hn, ln, sn := r.rowMetrics(narrow, row)
	hnf, lnf, snf := fresh.rowMetrics(narrow, row)
	if hn != hnf || !slices.Equal(ln, lnf) || !slices.Equal(sn, snf) {
		t.Fatalf("narrow mismatch: (%d,%v,%v) vs fresh (%d,%v,%v)", hn, ln, sn, hnf, lnf, snf)
	}
	if hn <= h1 {
		t.Fatalf("narrow height %d <= wide height %d", hn, h1)
	}
}

// Swapping settings categories with cached rail strips matches a fresh render byte-for-byte,
// and closing settings releases the cached strips.
func TestSettingsRailStripCacheMatchesFresh(t *testing.T) {
	keepPalette(t)
	oldPreview := skinPreview
	t.Cleanup(func() { skinPreview = oldPreview })
	skinPreview = skinFieldNotes
	applyTheme(current())

	at := time.Date(2026, 10, 4, 14, 7, 0, 0, time.Local)
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	for _, cat := range []category{catDisplay, catSound, catAlarms, catConnections, catSecurity, catGeneral, catDisplay, catSound} {
		s := scene{now: at, phase: "idle", showSheet: true, sheet: settings{cat: cat}}
		r.draw(s)
		got := append([]byte(nil), r.dst.Pix...)
		fr := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
		fr.draw(s)
		if !bytes.Equal(got, fr.dst.Pix) {
			t.Fatalf("category %d: cached rail strip output differs from fresh render", cat)
		}
	}
	r.draw(scene{now: at, phase: "idle", showSheet: false})
	for i, st := range r.railStrips {
		if st != nil {
			t.Fatalf("railStrips[%d] not cleared when settings closed", i)
		}
	}
}

func TestBuildGPUWeatherItems(t *testing.T) {
	for _, fx := range []skyFx{fxRain, fxPour, fxSnow, fxSleet, fxHail} {
		items := buildGPUWeatherItems(fx, 1280, 800, 1.333)
		if len(items) == 0 || len(items) > 4096 {
			t.Fatalf("fx %v: got %d items", fx, len(items))
		}
	}
}

func TestWeatherBoundaryWait(t *testing.T) {
	// Minute-precision clock runs uninterrupted to the next minute (or remain if tighter).
	at := time.Date(2026, 10, 4, 14, 7, 58, 700_000_000, time.Local)
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	s := scene{phase: "idle", slideshow: img, style: styleFacts{kind: styleWeather, chosen: true}}
	if got := weatherBoundaryWait(s, at, 30*time.Second); got != 1300*time.Millisecond {
		t.Fatalf("minute boundary wait = %v, want 1.3s", got)
	}
	atMid := time.Date(2026, 10, 4, 14, 7, 10, 0, time.Local)
	if got := weatherBoundaryWait(s, atMid, time.Minute); got != 50*time.Second {
		t.Fatalf("mid-minute wait = %v, want 50s (full minute boundary, no 4s stutter cap)", got)
	}
	if got := clockKeepDuration(s); got != time.Minute {
		t.Fatalf("static photo clockKeepDuration = %v, want 1m", got)
	}
	plain := scene{phase: "idle", style: styleFacts{kind: styleWeather, chosen: true}}
	if got := clockKeepDuration(plain); got != artStep {
		t.Fatalf("plain clockKeepDuration = %v, want %v", got, artStep)
	}
	// Analog second hand or running timer caps at the next whole second.
	analog := scene{phase: "idle", slideshow: img, style: styleFacts{kind: styleAnalog, chosen: true}}
	if got := weatherBoundaryWait(analog, at, 30*time.Second); got != 300*time.Millisecond {
		t.Fatalf("analog second boundary wait = %v, want 300ms", got)
	}
	withTimer := scene{phase: "idle", slideshow: img, style: styleFacts{kind: styleWeather, chosen: true}, timers: sampleTimers()}
	if got := weatherBoundaryWait(withTimer, at, 30*time.Second); got != 300*time.Millisecond {
		t.Fatalf("timer second boundary wait = %v, want 300ms", got)
	}
	// artStep remainder tighter than boundary wins.
	if got := weatherBoundaryWait(s, atMid, 250*time.Millisecond); got != 250*time.Millisecond {
		t.Fatalf("remain wait = %v, want 250ms", got)
	}
}

// Rendering scrolled rows into a transparent premultiplied strip and compositing over the chrome
// (as fxScrollShader does) matches CPU rendering on every pixel, including buttons, shadows, rules,
// text, and textured skin-pack cards (Field notes).
func TestGPUScrollPremulCompositeMatchesCPU(t *testing.T) {
	keepPalette(t)
	oldPreview := skinPreview
	t.Cleanup(func() { skinPreview = oldPreview })
	skinPreview = skinFieldNotes
	applyTheme(current())

	at := time.Date(2026, 10, 4, 14, 7, 0, 0, time.Local)
	stations := make([]string, 15)
	for i := range stations {
		stations[i] = "Station Example FM"
	}
	s := scene{
		now: at, phase: "idle",
		showDrawer: true, drawerTab: drawerRadio, drawerScroll: 64,
		radio: home.Radio{Configured: true, Source: config.RadioPopular, Stations: stations},
	}

	// CPU reference render.
	cpuR := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	cpuR.draw(s)

	// Simulated GPU render: chrome (t0) + transparent premultiplied strip (t1).
	gpuR := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	gpuR.draw(scene{now: at, phase: "idle", showDrawer: true, drawerTab: drawerRadio, radio: s.radio})
	chrome := image.NewRGBA(gpuR.dst.Rect)
	copy(chrome.Pix, gpuR.drawerBase.Pix)

	rows, _ := drawerRows(s)
	panel := image.Rect(gpuR.w-gpuR.cardIn()-gpuR.drawerW(), gpuR.cardIn(), gpuR.w-gpuR.cardIn(), gpuR.h-gpuR.cardIn())
	list := image.Rect(panel.Min.X, panel.Min.Y+gpuR.headerH(), panel.Max.X, panel.Max.Y-gpuR.s(8))
	totalH := gpuR.rowsHeight(panel, rows)
	strip := image.NewRGBA(image.Rect(panel.Min.X, 0, panel.Max.X, totalH))
	origDst := gpuR.dst
	gpuR.dst = strip
	gpuR.press.on = false
	top := 0
	for i, row := range rows {
		rh := gpuR.rowHeight(panel, row)
		gpuR.settingRow(panel, top, row)
		if i < len(rows)-1 && row.kind != ctlHeading && rows[i+1].kind != ctlHeading {
			gpuR.rule(panel.Min.X+gpuR.rowIn(), panel.Max.X-gpuR.rowIn(), top+rh, 0.6)
		}
		top += rh
	}
	gpuR.dst = origDst

	// Compare interior of list (excluding scrollHints fade margins and scrollbar thumb).
	fade := gpuR.s(26)
	scroll := s.drawerScroll
	maxDiff := 0
	var worstX, worstY int
	for y := list.Min.Y + fade + 2; y < list.Max.Y-fade-2; y++ {
		for x := list.Min.X + 4; x < list.Max.X-gpuR.s(20); x++ {
			bi := chrome.PixOffset(x, y)
			fi := strip.PixOffset(x, y-list.Min.Y+scroll)
			ci := cpuR.dst.PixOffset(x, y)
			fa := float64(strip.Pix[fi+3]) / 255.0
			for ch := 0; ch < 3; ch++ {
				got := int(math.Round(float64(strip.Pix[fi+ch]) + float64(chrome.Pix[bi+ch])*(1.0-fa)))
				want := int(cpuR.dst.Pix[ci+ch])
				diff := got - want
				if diff < 0 {
					diff = -diff
				}
				if diff > maxDiff {
					maxDiff = diff
					worstX, worstY = x, y
				}
			}
		}
	}
	if maxDiff > 3 {
		t.Fatalf("GPU premultiplied composite differs from CPU by %d/255 at (%d,%d), want <= 3", maxDiff, worstX, worstY)
	}
}

func TestRoundShadowAndDimAllMatchRef(t *testing.T) {
	// Verify blendSpan-accelerated roundShadowIn matches pixel-by-pixel reference exactly.
	got := image.NewRGBA(image.Rect(0, 0, 220, 160))
	want := image.NewRGBA(image.Rect(0, 0, 220, 160))
	fillCanvas(got, color.RGBA{240, 235, 220, 255})
	fillCanvas(want, color.RGBA{240, 235, 220, 255})

	b := image.Rect(30, 25, 190, 130)
	rad, blur, dy, alpha := 14.0, 20.0, 6, 0.35
	pGot := &paint{dst: got, w: 220, h: 160}
	pGot.roundShadow(b, rad, blur, dy, alpha)

	pWant := &paint{dst: want, w: 220, h: 160}
	x0, y0, x1, y1 := rectF(b.Add(image.Pt(0, dy)))
	pad := int(blur) + 1
	covered := b.Inset(int(rad) + 2)
	area := image.Rect(b.Min.X-pad, b.Min.Y+dy-pad, b.Max.X+pad, b.Max.Y+dy+pad).Intersect(want.Rect)
	black := color.RGBA{0, 0, 0, 255}
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			if !covered.Empty() && y >= covered.Min.Y && y < covered.Max.Y && x >= covered.Min.X && x < covered.Max.X {
				continue
			}
			d := rrDist(float64(x)+0.5, float64(y)+0.5, x0, y0, x1, y1, rad)
			f := 1 - clamp01((d+blur*0.3)/(blur*1.3))
			pWant.blendAt(x, y, black, alpha*f*f)
		}
	}
	if !bytes.Equal(got.Pix, want.Pix) {
		t.Fatalf("roundShadowIn blendSpan path differs from pixel reference")
	}

	// Verify unrolled dimAll matches byte-for-byte on non-multiple-of-4 pixel count.
	dGot := image.NewRGBA(image.Rect(0, 0, 13, 7))
	dWant := image.NewRGBA(image.Rect(0, 0, 13, 7))
	for i := range dGot.Pix {
		v := byte((i*37 + 11) & 0xff)
		dGot.Pix[i], dWant.Pix[i] = v, v
	}
	(&paint{dst: dGot}).dimAll(underDim)
	by := float64(underDim)
	k := uint32((1 - by) * 256)
	for i := 0; i+3 < len(dWant.Pix); i += 4 {
		dWant.Pix[i] = uint8(uint32(dWant.Pix[i]) * k >> 8)
		dWant.Pix[i+1] = uint8(uint32(dWant.Pix[i+1]) * k >> 8)
		dWant.Pix[i+2] = uint8(uint32(dWant.Pix[i+2]) * k >> 8)
		dWant.Pix[i+3] = uint8(255 - ((255 - uint32(dWant.Pix[i+3])) * k >> 8))
	}
	if !bytes.Equal(dGot.Pix, dWant.Pix) {
		t.Fatalf("unrolled dimAll differs from reference")
	}
}

func TestClearGPUOverlaysClearsStaleHitBoxes(t *testing.T) {
	box := image.Rect(100, 100, 500, 300)
	badge := image.Rect(980, 690, 1260, 770)
	badgeCenter := image.Pt((badge.Min.X+badge.Max.X)/2, (badge.Min.Y+badge.Max.Y)/2)

	// A renderer with every transient hit box a GPU early return could leave stale.
	stale := func() *renderer {
		r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
		r.setPopupAt(box)
		r.setCaptionsAt(box)
		r.setPortalPill(image.Rect(900, 10, 1200, 44))
		r.seekBars.begin()
		r.seekBars.drew(seekZone{bar: box})
		r.seekBars.publish()
		r.alertMu.Lock()
		r.badgeAt = badge
		r.alertMu.Unlock()
		return r
	}
	wantPortal := image.Rect(920, 12, 1180, 42)
	check := func(t *testing.T, r *renderer, wantAlert bool) {
		t.Helper()
		if r.popupTapped(image.Pt(200, 200)) {
			t.Fatal("stale popupAt not cleared")
		}
		if !r.captionsAt.Empty() {
			t.Fatal("stale captionsAt not cleared")
		}
		if !r.seekBars.zone().bar.Empty() {
			t.Fatal("stale seekBar not cleared")
		}
		if got := r.portalPillAt(); got != wantPortal {
			t.Fatalf("portalPill = %v, want %v", got, wantPortal)
		}
		if wantAlert {
			if got := r.alertBadgeAt(); !got.Empty() {
				t.Fatalf("alert badge = %v, want cleared with clearAlerts=true", got)
			}
			if r.badgeTapped(badgeCenter) {
				t.Fatal("alert badge still tappable with clearAlerts=true")
			}
		} else {
			if got := r.alertBadgeAt(); got != badge {
				t.Fatalf("alert badge = %v, want preserved %v with clearAlerts=false", got, badge)
			}
			if !r.badgeTapped(badgeCenter) {
				t.Fatal("alert badge no longer tappable with clearAlerts=false")
			}
		}
	}

	// clearAlerts=true: the alert badge is cleared along with popupAt, captionsAt and seekBars.
	r := stale()
	r.clearGPUOverlays(wantPortal, true)
	check(t, r, true)

	// clearAlerts=false (Glow clock): the alert badge Glow draws itself is preserved.
	r = stale()
	r.clearGPUOverlays(wantPortal, false)
	check(t, r, false)
}

func TestPressRefusedPreservesClockEdgeControls(t *testing.T) {
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	d := &Display{r: r}
	shown := pageID{phase: "idle"}

	// Empty edge-swipe areas are refused to avoid a wasted clock redraw before opening a sidepanel.
	if !d.pressRefused(image.Pt(1260, 400), shown) {
		t.Fatal("empty right edge should be refused")
	}
	if !d.pressRefused(image.Pt(640, 10), shown) {
		t.Fatal("empty top edge should be refused")
	}
	if !d.pressRefused(image.Pt(10, 200), shown) {
		t.Fatal("empty left edge should be refused")
	}

	// Call button sits in the bottom-left edge band and must NOT be refused.
	callRect := r.callButtonRect()
	callCenter := image.Pt((callRect.Min.X+callRect.Max.X)/2, (callRect.Min.Y+callRect.Max.Y)/2)
	if d.pressRefused(callCenter, shown) {
		t.Fatalf("call button at %v was wrongly refused", callCenter)
	}

	// Weather/temperature in the top band must NOT be refused.
	r.setTempAt(image.Rect(20, 16, 180, 64))
	if d.pressRefused(image.Pt(60, 30), shown) {
		t.Fatal("weather control in top edge band was wrongly refused")
	}

	// When appsPop or volume slider is up, edge rule must be skipped.
	d.appsPop = true
	if d.pressRefused(image.Pt(1260, 400), shown) {
		t.Fatal("right edge refused while appsPop is open")
	}
	d.appsPop = false
}

type fakeFXPrewarmDev struct {
	gen      uint64
	compiled map[uint32]uint32
	released []uint32
}

func (f *fakeFXPrewarmDev) GPUFXGen() uint64 { return f.gen }
func (f *fakeFXPrewarmDev) SetFXProgram(slot, kind uint32, src string) error {
	if f.compiled == nil {
		f.compiled = map[uint32]uint32{}
	}
	f.compiled[slot] = kind
	return nil
}
func (f *fakeFXPrewarmDev) ReleaseFXTexture(slot uint32) {
	f.released = append(f.released, slot)
}

func TestGPUPrewarmAndTextureRelease(t *testing.T) {
	var st gpuUIState
	dev := &fakeFXPrewarmDev{gen: 1}
	// Seventeen steps are the whole ladder (case 0..16), compiling all sixteen base shader slots
	// (0..15) plus probing v2-only extra/specialized slots (including fxProgBoardSurface) when
	// GPUCaps advertises them.
	for range 17 {
		st.prewarmStep(dev)
	}
	for _, slot := range []uint32{
		fxProgLayerBase, fxProgQuadT5, fxProgWeatherItems, fxProgCue,
		fxProgQuadT1, fxProgGlow, fxProgFlip, fxProgQuadT4,
		fxProgVolume, fxProgCrossfade, fxProgSheetDial, fxProgTurnVis,
		fxProgCamera, fxProgFace, fxProgOverlay, fxProgQuadSDF,
	} {
		if _, ok := dev.compiled[slot]; !ok {
			t.Fatalf("prewarmStep did not compile shader slot %d", slot)
		}
	}
	if !st.layerBaseOK || !st.layerOK || !st.weatherOK || !st.cueOK || !st.glowOK || !st.flipOK ||
		!st.volOK || !st.xfadeOK || !st.dialOK || !st.turnVisOK || !st.camOK || !st.faceOK || !st.overlayOK {
		t.Fatal("expected all shader OK flags set after prewarm")
	}
	// An eighteenth step is a no-op, a new GPU generation restarts the ladder from step 0, and gen 0
	// or the disabled generation are skipped entirely.
	st.prewarmStep(dev)
	if st.prewarmIdx != 17 {
		t.Fatalf("prewarmIdx = %d after the full ladder, want 17 (no further steps)", st.prewarmIdx)
	}
	dev.gen = 2
	st.prewarmStep(dev)
	if st.prewarmGen != 2 || st.prewarmIdx != 1 {
		t.Fatalf("new gen left prewarm at gen %d idx %d, want gen 2 idx 1", st.prewarmGen, st.prewarmIdx)
	}
	idx := st.prewarmIdx
	dev.gen = 0
	st.prewarmStep(dev)
	if st.prewarmIdx != idx || st.prewarmGen != 2 {
		t.Fatal("gen 0 moved the prewarm state")
	}
	dev.gen = 3
	st.disabled = 3
	st.prewarmStep(dev)
	if st.prewarmIdx != idx {
		t.Fatal("a disabled generation ran a prewarm step")
	}
	st.disabled = 0
	dev.gen = 1
	// Resetting scroll releases only the slots it owns (t0/t1 for Settings; t4/t5/t2 for Drawer).
	st.chromeGen = 1
	st.sheetList.ring.slot, st.sheetList.ring.owner, st.sheetList.ring.gen = fxSlotStrip, fxOwnerScroll, 1
	st.claimSlot(fxSlotPage, fxOwnerScroll)
	st.claimSlot(fxSlotStrip, fxOwnerScroll)
	st.resetScroll(dev)
	if len(dev.released) != 2 {
		t.Fatalf("released %v, want 2 slots", dev.released)
	}
	if st.texOwner[fxSlotPage] != fxOwnerNone || st.texOwner[fxSlotStrip] != fxOwnerNone {
		t.Fatal("texOwner flags not cleared after release")
	}

	// Shared t2 ownership: Glow holds fxTexOverlay; DrawerBG's claim of the same slot
	// invalidates Glow's cached generation, and Glow's releaseOwned must not release a slot
	// DrawerBG now owns.
	st.clock.glowGen = 7
	st.claimSlot(fxTexOverlay, fxOwnerGlow)
	if st.texOwner[fxTexOverlay] != fxOwnerGlow {
		t.Fatalf("texOwner[fxTexOverlay] = %v, want fxOwnerGlow", st.texOwner[fxTexOverlay])
	}
	st.drawerBGGen = 5
	st.claimSlot(fxTexOverlay, fxOwnerDrawerBG)
	if st.clock.glowGen != 0 {
		t.Fatalf("glowGen = %d after DrawerBG claimed t2, want 0 (invalidated)", st.clock.glowGen)
	}
	if st.texOwner[fxTexOverlay] != fxOwnerDrawerBG {
		t.Fatalf("texOwner[fxTexOverlay] = %v, want fxOwnerDrawerBG", st.texOwner[fxTexOverlay])
	}
	releasedBefore := len(dev.released)
	st.releaseOwned(dev, fxTexOverlay, fxOwnerGlow)
	if len(dev.released) != releasedBefore {
		t.Fatalf("releaseOwned by fxOwnerGlow released %v, want nothing (slot now DrawerBG's)", dev.released[releasedBefore:])
	}
	if st.texOwner[fxTexOverlay] != fxOwnerDrawerBG {
		t.Fatalf("texOwner[fxTexOverlay] = %v after Glow's releaseOwned, want still fxOwnerDrawerBG", st.texOwner[fxTexOverlay])
	}

	// resetDrawer releases fxTexOverlay while DrawerBG owns it.
	st.resetDrawer(dev)
	if st.texOwner[fxTexOverlay] != fxOwnerNone {
		t.Fatalf("texOwner[fxTexOverlay] = %v after resetDrawer, want fxOwnerNone", st.texOwner[fxTexOverlay])
	}
	overlayReleased := false
	for _, slot := range dev.released[releasedBefore:] {
		if slot == fxTexOverlay {
			overlayReleased = true
		}
	}
	if !overlayReleased {
		t.Fatalf("resetDrawer released %v, want fxTexOverlay among them", dev.released[releasedBefore:])
	}

	// Canvas freshness: a bumped seq (PresentFrame/video overwriting canvas_tex), a different
	// gen, or clearCanvasFresh all reject; zero gen or seq never marks fresh.
	st.markCanvasFresh(1, 2, true)
	if st.canvasFreshSec == 0 {
		t.Fatal("markCanvasFresh did not stamp the second it ran in")
	}
	if !st.isCanvasFresh(1, 2) {
		t.Fatal("markCanvasFresh(1, 2, true) not fresh at (1, 2)")
	}
	if !st.isCanvasSlideOK(1, 2) {
		t.Fatal("slideOK=true canvas not slide-OK")
	}
	if st.isCanvasFresh(1, 3) {
		t.Fatal("bumped seq still fresh (canvas_tex overwritten)")
	}
	if st.isCanvasFresh(2, 2) {
		t.Fatal("different gen still fresh")
	}
	// slideOK=false (a drawer, camera, overlay or cue base drew the canvas) stays fresh for
	// isCanvasFresh but rejects the drawer slide-in through isCanvasSlideOK.
	st.markCanvasFresh(1, 4, false)
	if !st.isCanvasFresh(1, 4) {
		t.Fatal("markCanvasFresh(1, 4, false) not fresh at (1, 4)")
	}
	if st.isCanvasSlideOK(1, 4) {
		t.Fatal("slideOK=false canvas reported slide-OK")
	}
	st.clearCanvasFresh()
	if st.isCanvasFresh(1, 2) || st.isCanvasSlideOK(1, 2) {
		t.Fatal("clearCanvasFresh left state fresh")
	}
	if st.canvasFreshSec != 0 {
		t.Fatal("clearCanvasFresh did not zero the stamped second")
	}
	st.markCanvasFresh(0, 5, true)
	if st.isCanvasFresh(0, 5) {
		t.Fatal("gen 0 marked fresh")
	}
	st.markCanvasFresh(3, 0, true)
	if st.isCanvasFresh(3, 0) {
		t.Fatal("seq 0 marked fresh")
	}
	// Mode B overlay canvas must never satisfy isCanvasFresh or isCanvasSlideOK so page(c)-reading
	// shaders (drawer slide-in, volume HUD, cue) cannot mistake transparent overlays for a base page.
	st.markCanvasOverlay(1, 9)
	if st.canvasKind != canvasKindOverlay {
		t.Fatalf("canvasKind = %v, want canvasKindOverlay", st.canvasKind)
	}
	if st.isCanvasFresh(1, 9) || st.isCanvasSlideOK(1, 9) {
		t.Fatal("markCanvasOverlay must reject both isCanvasFresh and isCanvasSlideOK")
	}

	// --- The new slot owners: picker, library, volume, media, controls, turn visualiser ---
	// Picker takes t0/t1; Library claims t0 then t1 away from it, invalidating Picker's cached
	// generations while its own stay; resetPicker then releases nothing (Library owns both).
	st.picker.chromeGen, st.picker.ring.gen = 3, 4
	st.picker.ring.slot, st.picker.ring.owner = fxSlotStrip, fxOwnerPicker
	st.picker.ring.texW, st.picker.ring.texH = 640, 512
	st.library.chromeGen, st.library.ring.gen = 5, 6
	st.library.ring.slot, st.library.ring.owner = fxSlotStrip, fxOwnerLibrary
	st.claimSlot(fxTexChrome, fxOwnerPicker)
	st.claimSlot(fxTexList, fxOwnerPicker)
	if st.texOwner[fxTexChrome] != fxOwnerPicker || st.texOwner[fxTexList] != fxOwnerPicker {
		t.Fatalf("picker did not take t0/t1: %v %v", st.texOwner[fxTexChrome], st.texOwner[fxTexList])
	}
	st.claimSlot(fxTexChrome, fxOwnerLibrary)
	if st.picker.chromeGen != 0 {
		t.Fatalf("picker.chromeGen = %d after Library claimed t0, want 0 (invalidated)", st.picker.chromeGen)
	}
	if st.picker.ring.gen != 4 || st.library.chromeGen != 5 {
		t.Fatalf("claiming t0 disturbed the strip gens: picker=%d library=%d, want 4 and 5", st.picker.ring.gen, st.library.chromeGen)
	}
	st.claimSlot(fxTexList, fxOwnerLibrary)
	if st.picker.ring.gen != 0 || st.picker.ring.texW != 0 || st.picker.ring.texH != 0 {
		t.Fatalf("picker strip survived Library claiming t1: gen=%d %dx%d, want 0 0x0", st.picker.ring.gen, st.picker.ring.texW, st.picker.ring.texH)
	}
	if st.library.ring.gen != 6 {
		t.Fatalf("library.ring.gen = %d, want 6 (its own generation untouched)", st.library.ring.gen)
	}
	released := len(dev.released)
	st.resetPicker(dev)
	if len(dev.released) != released {
		t.Fatalf("resetPicker released %v, want nothing (Library owns t0/t1)", dev.released[released:])
	}
	if st.picker.chromeGen != 0 || st.picker.ring.gen != 0 {
		t.Fatal("resetPicker left its own state behind")
	}
	// resetLibrary releases the slots Library does own.
	st.resetLibrary(dev)
	if st.texOwner[fxTexChrome] != fxOwnerNone || st.texOwner[fxTexList] != fxOwnerNone {
		t.Fatal("resetLibrary left a slot owned")
	}
	for _, slot := range []uint32{fxTexChrome, fxTexList} {
		if !slices.Contains(dev.released[released:], slot) {
			t.Fatalf("resetLibrary released %v, want %d among them", dev.released[released:], slot)
		}
	}

	// Library's own generations die when its slots are claimed away.
	st.library.chromeGen, st.library.ring.gen = 5, 6
	st.claimSlot(fxTexChrome, fxOwnerLibrary)
	st.claimSlot(fxTexList, fxOwnerLibrary)
	st.claimSlot(fxTexChrome, fxOwnerScroll)
	if st.library.chromeGen != 0 {
		t.Fatalf("library.chromeGen = %d after Scroll claimed t0, want 0 (invalidated)", st.library.chromeGen)
	}
	st.claimSlot(fxTexList, fxOwnerMedia)
	if st.library.ring.gen != 0 {
		t.Fatalf("library.ring.gen = %d after Media claimed t1, want 0 (invalidated)", st.library.ring.gen)
	}

	// Volume holds t2; DrawerBG claims it away (volume.gen dies) and resetVolume must not release
	// DrawerBG's slot even with an image of its own left to tear down.
	st.volume.gen = 9
	st.claimSlot(fxTexOverlay, fxOwnerVolume)
	st.drawerBGGen = 5
	st.claimSlot(fxTexOverlay, fxOwnerDrawerBG)
	if st.volume.gen != 0 {
		t.Fatalf("volume.gen = %d after DrawerBG claimed t2, want 0 (invalidated)", st.volume.gen)
	}
	if st.drawerBGGen != 5 {
		t.Fatalf("drawerBGGen = %d, want 5 (its own generation untouched)", st.drawerBGGen)
	}
	st.volume.key = "vol-k"
	released = len(dev.released)
	st.resetVolume(dev)
	if len(dev.released) != released {
		t.Fatalf("resetVolume released %v, want nothing (DrawerBG owns t2)", dev.released[released:])
	}
	if st.volume.key != "" || st.volume.gen != 0 {
		t.Fatal("resetVolume left its own state behind")
	}
	if st.texOwner[fxTexOverlay] != fxOwnerDrawerBG {
		t.Fatal("resetVolume took DrawerBG's slot")
	}

	// Controls hold t0; Scroll takes it back (controls.gen dies) and resetControls must not
	// release Scroll's slot.
	st.controls.gen = 2
	st.claimSlot(fxTexChrome, fxOwnerControls)
	st.claimSlot(fxTexChrome, fxOwnerScroll)
	if st.controls.gen != 0 {
		t.Fatalf("controls.gen = %d after Scroll claimed t0 back, want 0 (invalidated)", st.controls.gen)
	}
	st.controls.key = "ctrl-k"
	released = len(dev.released)
	st.resetControls(dev)
	if len(dev.released) != released {
		t.Fatalf("resetControls released %v, want nothing (Scroll owns t0)", dev.released[released:])
	}
	if st.controls.key != "" || st.controls.gen != 0 {
		t.Fatal("resetControls left its own state behind")
	}
	if st.texOwner[fxTexChrome] != fxOwnerScroll {
		t.Fatal("resetControls took Scroll's slot")
	}

	// TurnVis holds t1; Media claims it away (turn.visGen dies), then Picker claims it from Media
	// (media's slide/radar gens die), and resetMedia must not release Picker's slot.
	st.turn.visGen = 3
	st.claimSlot(fxTexList, fxOwnerTurnVis)
	st.media.slideGen, st.media.radarGen = 7, 8
	st.claimSlot(fxTexList, fxOwnerMedia)
	if st.turn.visGen != 0 {
		t.Fatalf("turn.visGen = %d after Media claimed t1, want 0 (invalidated)", st.turn.visGen)
	}
	if st.media.slideGen != 7 || st.media.radarGen != 8 {
		t.Fatalf("media gens = %d %d, want 7 8 (its own generations untouched)", st.media.slideGen, st.media.radarGen)
	}
	st.claimSlot(fxTexList, fxOwnerPicker)
	if st.media.slideGen != 0 || st.media.radarGen != 0 {
		t.Fatalf("media gens survived Picker claiming t1: slide=%d radar=%d, want 0 0", st.media.slideGen, st.media.radarGen)
	}
	st.media.slideFGKey = "slfg-k"
	released = len(dev.released)
	st.resetMedia(dev)
	if len(dev.released) != released {
		t.Fatalf("resetMedia released %v, want nothing (Picker owns t1)", dev.released[released:])
	}
	if st.media.slideFGKey != "" {
		t.Fatal("resetMedia left its own state behind")
	}
	if st.texOwner[fxTexList] != fxOwnerPicker {
		t.Fatal("resetMedia took Picker's slot")
	}

	// --- The camera owner: Live Camera holds t0 (the live frame) and t2 (its premultiplied chrome).
	// Claiming either slot away invalidates cam.gen, and resetCamera releases only the slots it
	// still owns.
	st.cam.gen = 11
	st.cam.ovKey = "cam-k"
	st.claimSlot(fxTexChrome, fxOwnerCamera)
	st.claimSlot(fxTexOverlay, fxOwnerCamera)
	if st.texOwner[fxTexChrome] != fxOwnerCamera || st.texOwner[fxTexOverlay] != fxOwnerCamera {
		t.Fatalf("camera did not take t0/t2: t0=%v t2=%v", st.texOwner[fxTexChrome], st.texOwner[fxTexOverlay])
	}
	// Glow claims t2 away: cam.gen dies while Glow's own glowGen lives on.
	st.clock.glowGen = 5
	st.claimSlot(fxTexOverlay, fxOwnerGlow)
	if st.cam.gen != 0 {
		t.Fatalf("cam.gen = %d after Glow claimed t2, want 0 (invalidated)", st.cam.gen)
	}
	if st.clock.glowGen != 5 {
		t.Fatalf("glowGen = %d, want 5 (its own generation untouched)", st.clock.glowGen)
	}
	// resetCamera releases the t0 camera still owns, but never Glow's t2.
	released = len(dev.released)
	st.resetCamera(dev)
	if !slices.Contains(dev.released[released:], fxTexChrome) {
		t.Fatalf("resetCamera released %v, want fxTexChrome (camera still owned t0)", dev.released[released:])
	}
	if slices.Contains(dev.released[released:], fxTexOverlay) {
		t.Fatalf("resetCamera released %v, want nothing for t2 (Glow owns it)", dev.released[released:])
	}
	if st.texOwner[fxTexChrome] != fxOwnerNone || st.texOwner[fxTexOverlay] != fxOwnerGlow {
		t.Fatalf("texOwner after resetCamera: t0=%v t2=%v, want none and Glow", st.texOwner[fxTexChrome], st.texOwner[fxTexOverlay])
	}
	if st.cam.ovKey != "" || st.cam.gen != 0 {
		t.Fatal("resetCamera left its own state behind")
	}
	// Camera takes both slots back; Scroll claims t0 and Glow claims t2, killing cam.gen through
	// either slot, and with nothing left owned resetCamera is a no-op.
	st.cam.gen = 4
	st.cam.ovKey = "cam-k2"
	st.claimSlot(fxTexChrome, fxOwnerCamera)
	st.claimSlot(fxTexOverlay, fxOwnerCamera)
	st.claimSlot(fxTexChrome, fxOwnerScroll)
	if st.cam.gen != 0 {
		t.Fatalf("cam.gen = %d after Scroll claimed t0, want 0 (invalidated)", st.cam.gen)
	}
	st.claimSlot(fxTexOverlay, fxOwnerGlow)
	if st.cam.gen != 0 {
		t.Fatalf("cam.gen = %d after Glow claimed t2, want 0 (invalidated)", st.cam.gen)
	}
	released = len(dev.released)
	st.resetCamera(dev)
	if len(dev.released) != released {
		t.Fatalf("resetCamera released %v, want nothing (Scroll owns t0, Glow owns t2)", dev.released[released:])
	}
	if st.cam.ovKey != "" || st.cam.gen != 0 {
		t.Fatal("resetCamera left its own state behind with no slot of its own")
	}
}

// hashPickerOpts keys a picker's lazy strip on everything that changes what it must show: the
// style key, the picker's title, its current choice, its options and swatches, and the card width
// and list height the rows are laid out in. Identical inputs hash identically.
func TestHashPickerOpts(t *testing.T) {
	card := image.Rect(100, 50, 700, 600)
	list := image.Rect(104, 112, 698, 590)
	p := pickerView{
		title: "Theme",
		opts:  []string{"Warm", "Cool", "Dusk"},
		cur:   1,
		swatches: [][2]color.RGBA{
			{{255, 200, 150, 255}, {200, 100, 50, 255}},
			{{150, 200, 255, 255}, {50, 100, 200, 255}},
			{{180, 150, 220, 255}, {90, 60, 140, 255}},
		},
	}
	base := hashPickerOpts("pick|style", p, card, list)
	if hashPickerOpts("pick|style", p, card, list) != base {
		t.Fatal("hashPickerOpts is not deterministic")
	}
	changed := func(name, style string, p pickerView, card, list image.Rectangle) {
		t.Helper()
		if hashPickerOpts(style, p, card, list) == base {
			t.Fatalf("hashPickerOpts ignores a changed %s", name)
		}
	}
	q := p
	q.title = "Skin"
	changed("title", "pick|style", q, card, list)
	q = p
	q.cur = 2
	changed("current choice", "pick|style", q, card, list)
	q = p
	q.opts = []string{"Warm", "Cool", "Night"}
	changed("options", "pick|style", q, card, list)
	q = p
	q.swatches = nil
	changed("swatches", "pick|style", q, card, list)
	q = p
	q.swatches = append([][2]color.RGBA(nil), p.swatches...)
	q.swatches[1][0].G = 7
	changed("swatch colours", "pick|style", q, card, list)
	changed("style key", "pick|other", p, card, list)
	// The hash reads the card's width and the list's height (their other edges are not part of it).
	changed("card rect", "pick|style", p, card.Add(image.Pt(6, 0)), list)
	changed("list rect", "pick|style", p, card, list.Add(image.Pt(0, -6)))
}

// tryGPUVolume stands down — (0, false), leaving the HUD to the CPU — over a stale canvas
// (captured in an earlier second), mid drawer slide, or a moving page (cast, rain art).
func TestGPUVolumeFreshnessAndSlideGuards(t *testing.T) {
	d := &Display{r: newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))} // d.dev == nil
	at := time.Date(2026, 10, 4, 14, 7, 0, 0, time.Local)

	// markCanvasFresh stamps the second it ran in; clearCanvasFresh zeroes it again.
	d.gpuUI.markCanvasFresh(1, 7, true)
	if d.gpuUI.canvasFreshSec == 0 {
		t.Fatal("markCanvasFresh did not stamp canvasFreshSec")
	}
	d.gpuUI.clearCanvasFresh()
	if d.gpuUI.canvasFreshSec != 0 {
		t.Fatal("clearCanvasFresh did not zero canvasFreshSec")
	}

	// A stale canvas: the last clean one was captured in an earlier second, so the clock and
	// timers behind the HUD would freeze — the GPU path must not present over it.
	d.gpuUI.canvasFreshGen, d.gpuUI.canvasFreshSeq = 1, 7
	d.gpuUI.canvasFreshSec = at.Unix()
	stale := at.Add(-90 * time.Second)
	if stale.Unix() == d.gpuUI.canvasFreshSec {
		t.Fatal("test setup: the stale moment lands in the marked second")
	}
	if _, ok := d.tryGPUVolume(scene{now: stale, phase: "idle", showVolume: true}, stale); ok {
		t.Fatal("volume HUD presented over a stale canvas")
	}

	// Mid drawer slide: the slide owns canvas_tex; the volume HUD waits for it to end.
	d.gpuUI.drawerSlideStart = at
	if _, ok := d.tryGPUVolume(scene{now: at, phase: "idle", showVolume: true}, at); ok {
		t.Fatal("volume HUD presented mid drawer slide")
	}
	d.gpuUI.drawerSlideStart = time.Time{}

	// Moving pages keep the volume HUD on the CPU path: a cast or rain art is never calm.
	for _, s := range []scene{
		{now: at, phase: "idle", showVolume: true, showCast: true},
		{now: at, phase: "idle", showVolume: true, artFx: fxRain},
	} {
		if !gpuCueMovingPage(s, d.r, at) {
			t.Fatal("moving page reported calm")
		}
		if _, ok := d.tryGPUVolume(s, at); ok {
			t.Fatal("volume HUD presented over a moving page")
		}
	}
}

// d.seekMoving reflects the finger's moving flag, and tryGPUControls keeps the interactive sheets
// and the Now Playing seekbar on the CPU path unless their exact preconditions hold.
func TestGPUControlsGuards(t *testing.T) {
	d := &Display{r: newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))}
	at := time.Date(2026, 10, 4, 14, 7, 0, 0, time.Local)

	if d.seekMoving() {
		t.Fatal("fresh Display reports a moving seek bar")
	}
	d.mu.Lock()
	d.seekF.moving = true
	d.mu.Unlock()
	if !d.seekMoving() {
		t.Fatal("seekMoving does not reflect d.seekF.moving")
	}
	d.mu.Lock()
	d.seekF.moving = false
	d.mu.Unlock()
	if d.seekMoving() {
		t.Fatal("seekMoving stuck on after the finger left")
	}

	// A light color sheet needs the Drawn dashboard up: neither a bare scene nor a streamed
	// dashboard runs it on the GPU.
	lamp := &dashboard.LightColor{Entity: "light.lamp", Name: "Lamp", Kelvin: true, MinK: 2000, MaxK: 6500}
	if _, ok := d.tryGPUControls(scene{now: at, phase: "idle", dashColor: lamp}, at); ok {
		t.Fatal("color sheet ran without the dashboard up")
	}
	if _, ok := d.tryGPUControls(scene{now: at, phase: "idle", showDash: true, dashMode: config.DashboardStreamed, dashColor: lamp}, at); ok {
		t.Fatal("color sheet ran on a streamed dashboard")
	}

	// A running timer keeps the Now Playing seekbar on the CPU path even while its bar is shown.
	seekScene := scene{
		now: at, phase: "idle", nowPlaying: true,
		musicSeek:     seekView{route: seekMusic, id: 7, dur: 3 * time.Minute, shown: true, to: time.Minute},
		musicPosition: media.Position{Dur: 3 * time.Minute},
		timers:        sampleTimers(),
	}
	if !seekScene.musicSeek.tappable() || len(seekScene.timers) == 0 {
		t.Fatal("test setup: the seek bar must be tappable with a timer running")
	}
	if _, ok := d.tryGPUControls(seekScene, at); ok {
		t.Fatal("seekbar drag ran with a timer counting down")
	}
}

// home.SlideshowPair only offers a pair of photos mid-crossfade: with the slideshow idle (no
// photos fetched yet) the display's GPU compositor gets nothing to blend and stays on the CPU.
func TestHomeSlideshowPairIdle(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "state.json"))
	sl := config.Get().Home.Slideshow
	sl.Mode = config.SlideshowBackground // past the mode gate: the pair check itself must say no.
	if err := config.Set().Home().Slideshow(sl); err != nil {
		t.Fatal(err)
	}
	prev, cur, elapsed, dur, ok := home.Get().SlideshowPair()
	if ok {
		t.Fatal("SlideshowPair reported a crossfade with the slideshow idle")
	}
	if prev != nil || cur != nil || elapsed != 0 || dur != 0 {
		t.Fatalf("SlideshowPair = (%v, %v, %v, %v, %v), want nothing while idle", prev, cur, elapsed, dur, ok)
	}
}

// The drawer's GPU slide-in only ever plays over a clean base page: a drawer opened while a
// blocker (volume, camera, ...) was up never replays it when the blocker clears, a scrolled drawer
// or held press never slides, and a clean open over a clean canvas does.
func TestGPUDrawerSlideInGuards(t *testing.T) {
	at := time.Date(2026, 10, 4, 14, 7, 0, 0, time.Local)
	clockScene := scene{now: at, phase: "idle"}
	if !gpuSlideBackdropOK(clockScene) {
		t.Fatal("plain idle clock scene is not a clean slide-in backdrop")
	}

	d := &Display{} // d.dev == nil: tryGPUUI only tracks the drawer transition, then falls back.

	// Frame 0: the CPU has drawn a clean clock canvas.
	d.gpuUI.markCanvasFresh(1, 5, gpuSlideBackdropOK(clockScene))
	if !d.gpuUI.isCanvasSlideOK(1, 5) {
		t.Fatal("clean clock canvas should be slide-OK")
	}

	// "Opened while blocked, then unblocked": frame 1 opens the drawer under a volume overlay.
	// tryGPUUI records the open transition even with no GPU device, and the CPU-drawn blocked
	// frame marks the canvas fresh but NOT slide-OK.
	blocked := scene{now: at, phase: "idle", showDrawer: true, showVolume: true}
	if gpuSlideBackdropOK(blocked) {
		t.Fatal("drawer over a volume overlay is not a clean backdrop")
	}
	if next, ok := d.tryGPUUI(blocked, at); ok || next != 0 {
		t.Fatalf("tryGPUUI without a device = (%v, %v), want (0, false)", next, ok)
	}
	if !d.gpuUI.drawerWasOpen {
		t.Fatal("drawerWasOpen not set when the drawer opened under a blocker")
	}
	d.gpuUI.markCanvasFresh(1, 6, gpuSlideBackdropOK(blocked))
	if !d.gpuUI.isCanvasFresh(1, 6) {
		t.Fatal("blocked frame canvas not fresh")
	}
	if d.gpuUI.isCanvasSlideOK(1, 6) {
		t.Fatal("blocked frame canvas reported slide-OK")
	}

	// Frame 2: the blocker clears. The drawer is already open, so nothing counts as opening.
	unblocked := scene{now: at.Add(50 * time.Millisecond), phase: "idle", showDrawer: true}
	opening := unblocked.showDrawer && !d.gpuUI.drawerWasOpen
	if opening {
		t.Fatal("drawer counted as opening although it opened under a blocker")
	}
	if d.gpuUI.shouldSlideDrawer(unblocked, 1, 6, opening) {
		t.Fatal("slide-in played for a drawer that opened while blocked")
	}
	// Even a forced opening is rejected because the canvas is not slide-OK.
	if d.gpuUI.shouldSlideDrawer(unblocked, 1, 6, true) {
		t.Fatal("slide-in played over a canvas drawn under a blocker")
	}
	if next, ok := d.tryGPUUI(unblocked, at.Add(50*time.Millisecond)); ok || next != 0 {
		t.Fatalf("tryGPUUI on the unblocked drawer without a device = (%v, %v), want (0, false)", next, ok)
	}
	if !d.gpuUI.drawerWasOpen {
		t.Fatal("drawerWasOpen lost while the drawer stayed open")
	}

	// "drawer → camera → back": a camera frame is never a clean backdrop, so returning from the
	// camera to a freshly opening drawer still must not slide over the camera's canvas.
	cam := scene{now: at.Add(100 * time.Millisecond), phase: "idle", showCamera: true}
	if gpuSlideBackdropOK(cam) {
		t.Fatal("camera frame is not a clean backdrop")
	}
	d.gpuUI.markCanvasFresh(1, 7, gpuSlideBackdropOK(cam))
	back := scene{now: at.Add(150 * time.Millisecond), phase: "idle", showDrawer: true}
	if d.gpuUI.shouldSlideDrawer(back, 1, 7, true) {
		t.Fatal("slide-in played back from a camera frame")
	}

	// A scrolled drawer never slides in, even over a clean canvas.
	d.gpuUI.markCanvasFresh(1, 8, gpuSlideBackdropOK(clockScene))
	scrolled := scene{now: at.Add(200 * time.Millisecond), phase: "idle", showDrawer: true, drawerScroll: 60}
	if d.gpuUI.shouldSlideDrawer(scrolled, 1, 8, true) {
		t.Fatal("slide-in played for a scrolled drawer")
	}

	// A held press never slides in either.
	pressed := scene{now: at.Add(200 * time.Millisecond), phase: "idle", showDrawer: true, press: pressView{on: true}}
	if d.gpuUI.shouldSlideDrawer(pressed, 1, 8, true) {
		t.Fatal("slide-in played under a held press")
	}

	// A clean open over a clean canvas slides in.
	clean := scene{now: at.Add(250 * time.Millisecond), phase: "idle", showDrawer: true}
	if !d.gpuUI.shouldSlideDrawer(clean, 1, 8, true) {
		t.Fatal("clean drawer open over a clean canvas did not slide in")
	}
}

// gpuCueMovingPage keeps tryGPUCueFX on the CPU path while the page under the cue band animates
// or receives live frames faster than once a second, and cueGPUKeyOf notices a redrawn dashboard.
func TestGPUCueMovingPageAndDashVersion(t *testing.T) {
	at := time.Date(2026, 10, 4, 14, 7, 0, 0, time.Local)
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))

	calm := scene{now: at, phase: "idle"}
	if gpuCueMovingPage(calm, r, at) {
		t.Fatal("calm clock reported as a moving page")
	}
	drawn := scene{now: at, phase: "idle", showDash: true, dashMode: config.DashboardDrawn}
	if gpuCueMovingPage(drawn, r, at) {
		t.Fatal("Drawn Dashboard reported as a moving page")
	}

	for _, tc := range []struct {
		name string
		s    scene
	}{
		{"cast", scene{now: at, phase: "idle", showCast: true}},
		{"streamed dashboard", scene{now: at, phase: "idle", showDash: true, dashMode: config.DashboardStreamed}},
		{"tessera dashboard", scene{now: at, phase: "idle", showDash: true, dashMode: config.DashboardTessera}},
		{"rain art over screensaver", scene{now: at, phase: "idle", artFx: fxRain, slideshowScreensaver: image.NewRGBA(image.Rect(0, 0, 8, 8))}},
		{"rain art over weather clock", scene{now: at, phase: "idle", artFx: fxRain}},
		{"rainy forecast page", scene{now: at, phase: "idle", showWeather: true, sky: fxRain}},
	} {
		if !gpuCueMovingPage(tc.s, r, at) {
			t.Fatalf("%s: moving page reported as calm", tc.name)
		}
	}

	// An active flip-clock turn: the cards changed a moment ago and were drawn just now.
	flipper := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	flipper.flip.at = at.Add(-100 * time.Millisecond)
	flipper.flip.drawn = at
	if !flipper.flipBusy(at) {
		t.Fatal("flip clock not busy mid-flip")
	}
	if !gpuCueMovingPage(calm, flipper, at) {
		t.Fatal("active flip clock reported as a calm page")
	}

	// cueGPUKeyOf changes when the drawn dashboard's version increments.
	s1 := scene{now: at, phase: "idle", showDash: true, dashMode: config.DashboardDrawn, drawn: dashboard.Drawn{Version: 1}}
	s2 := s1
	s2.drawn.Version = 2
	if cueGPUKeyOf(s1, r) == cueGPUKeyOf(s2, r) {
		t.Fatal("cueGPUKeyOf unchanged across drawn.Version 1 -> 2")
	}
}

// The Flip clock's GPU path never paints over a drawer, sheet, cue, popup, notification or held
// press, even on the red night clock.
func TestGPUFlipBlockedUnderOverlays(t *testing.T) {
	plain := scene{phase: "idle"}
	if gpuFlipBlocked(plain) {
		t.Fatal("plain Flip clock: flip should not be blocked")
	}

	// The night red clock alone still allows the GPU flip.
	night := scene{phase: "idle", redClock: true}
	if !night.redClockFace() {
		t.Fatal("night scene should be the red clock face")
	}
	if gpuFlipBlocked(night) {
		t.Fatal("plain red-clock Flip: flip should not be blocked")
	}

	for _, tc := range []struct {
		name   string
		mutate func(*scene)
	}{
		{"showDrawer", func(s *scene) { s.showDrawer = true }},
		{"showSheet", func(s *scene) { s.showSheet = true }},
		{"cue", func(s *scene) { s.cue = "on" }},
		{"popup", func(s *scene) { s.popup = &hass.Event{} }},
		{"showNotification", func(s *scene) { s.showNotification = true }},
		{"press.on", func(s *scene) { s.press.on = true }},
		{"style name tag", func(s *scene) { s.style = styleFacts{named: "Flip"} }},
	} {
		s := night
		tc.mutate(&s)
		if !s.redClockFace() {
			t.Fatalf("%s: scene no longer the red clock face", tc.name)
		}
		if !gpuFlipBlocked(s) {
			t.Fatalf("%s over the red clock: flip should be blocked", tc.name)
		}
	}
}

// The GPU dashboard's measure (dashVisMode=1) and strip draw (dashVisMode=2) passes never mutate
// r.h, even for cards whose height is clamped to the panel height, and all three passes agree on
// the section heights.
func TestGPUDashVisModePreservesHeight(t *testing.T) {
	keepPalette(t)
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	r.useFont()
	if r.h != show8High {
		t.Fatalf("panel height = %d, want %d", r.h, show8High)
	}
	pal := r.palette(dashboard.Theme{})
	view := dashboard.Drawn{
		Sections: []dashboard.Section{
			{Blocks: []dashboard.Block{
				{Tiles: []dashboard.Tile{{Name: "Porch", Icon: "lightbulb"}, {Name: "Garage", Icon: "car", Value: "Open"}}},
			}},
			{Blocks: []dashboard.Block{
				// High past two rows clamps graphHeight to r.h - 2*dashSide: a height that depends
				// on the panel height.
				{Graph: &dashboard.Graph{Name: "Power", Icon: "flash", Value: "380 W", High: 10, Points: []float64{320, 410, 390, 520, 440}}},
			}},
			{Blocks: []dashboard.Block{
				{Tiles: []dashboard.Tile{{Name: "Office", Icon: "desktop", Value: "On"}}},
			}},
		},
	}

	side, gap := r.s(dashSide), r.s(dashGap)
	width := r.w - 2*side
	cols := max(1, (width+gap)/(r.s(sectionMinW)+gap))
	colW := (width - gap*(cols-1)) / cols

	// contentHeight lays the view out with dashVisMode set, drawing into dst when mode is 2.
	contentHeight := func(mode uint8, dst *image.RGBA) int {
		origDst := r.dst
		r.dst = dst
		r.dashVisMode = mode
		heights := make([]int, cols)
		var tiles []dashTile
		for _, sec := range view.Sections {
			c := 0
			for i := range heights {
				if heights[i] < heights[c] {
					c = i
				}
			}
			x := side + c*(colW+gap)
			y := heights[c] + gap
			h := r.section(sec, x, y, colW, pal, dashAdjusting{}, &tiles)
			heights[c] = y + h
		}
		r.dashVisMode = 0
		r.dst = origDst
		most := 0
		for _, h := range heights {
			most = max(most, h)
		}
		return most + gap
	}

	// Measure pass (dashVisMode=1): no drawing, original dst.
	measured := contentHeight(1, r.dst)
	if r.h != show8High {
		t.Fatalf("r.h = %d after measure pass, want %d (never mutated)", r.h, show8High)
	}

	// Draw pass (dashVisMode=2) into a tall strip.
	strip := image.NewRGBA(image.Rect(0, 0, r.w, measured))
	drawn := contentHeight(2, strip)
	if r.h != show8High {
		t.Fatalf("r.h = %d after draw pass, want %d (never mutated)", r.h, show8High)
	}
	if drawn != measured {
		t.Fatalf("drawn height %d != measured height %d", drawn, measured)
	}

	// CPU pass (dashVisMode=0) onto the original panel-sized dst.
	cpu := contentHeight(0, r.dst)
	if r.h != show8High {
		t.Fatalf("r.h = %d after CPU pass, want %d (never mutated)", r.h, show8High)
	}
	if cpu != measured {
		t.Fatalf("CPU height %d != measured height %d", cpu, measured)
	}
}

// glowBlobPoly gives the GPU shader degree-2 Taylor polynomials for all 4 Lissajous blobs around
// tMid with ZERO per-pixel sin() calls, matching CPU glowField within <0.0005 (<0.6 px on Show 8)
// across the full 4 s window and remaining continuous across midnight UTC.
func TestGlowBlobPhasesMatchCPU(t *testing.T) {
	const twoPi = 2 * math.Pi
	amps := [2]float64{0.38, 0.36}
	checkPoly := func(tSec float64) [8]float64 {
		t.Helper()
		const tMid = 2.0
		p4, p5, p6, p7, p8, p9 := glowBlobPoly(tSec, tMid)
		c0 := [8]float64{float64(p4[0]), float64(p4[1]), float64(p4[2]), float64(p4[3]), float64(p5[0]), float64(p5[1]), float64(p5[2]), float64(p5[3])}
		c1 := [8]float64{float64(p6[0]), float64(p6[1]), float64(p6[2]), float64(p6[3]), float64(p7[0]), float64(p7[1]), float64(p7[2]), float64(p7[3])}
		c2 := [8]float64{float64(p8[0]), float64(p8[1]), float64(p8[2]), float64(p8[3]), float64(p9[0]), float64(p9[1]), float64(p9[2]), float64(p9[3])}
		var atZero [8]float64
		for _, since := range []float64{0, 1.0, 2.0, 3.0, 4.0} {
			dt := since - tMid
			for i, b := range glowBlobs {
				for axis := range 2 {
					var off, period float64
					if axis == 0 {
						off, period = b.phase, b.periodX
					} else {
						off, period = b.phase*1.3, b.periodY
					}
					idx := 2*i + axis
					want := 0.5 + amps[axis]*math.Sin(twoPi*(tSec+since)/period+off)
					have := c0[idx] + c1[idx]*dt + c2[idx]*dt*dt
					if d := math.Abs(have - want); d > 5e-4 {
						t.Fatalf("t=%v since=%v blob %d axis %d: poly=%v, CPU=%v (diff %v > 5e-4)", tSec, since, i, axis, have, want, d)
					}
					if since == 0 {
						atZero[idx] = have
					}
				}
			}
		}
		return atZero
	}
	checkPoly(1797600000.5)

	// Right across midnight UTC the blob positions must not jump.
	before := checkPoly(86399.9)
	after := checkPoly(86400.1)
	for i := range before {
		if d := math.Abs(after[i] - before[i]); d > 0.01 {
			t.Fatalf("blob coord %d jumped %v across midnight UTC", i, d)
		}
	}
}

// gpu_edge_fork.go: a live edge swipe opens the drawer mid-gesture on a right-edge leftward drag,
// closes it on an in-drawer rightward drag, and swallows every gesture of the fired contact --
// every kind, before and after its ContactUp, including the follow-mode Hold/Drag/Release of a
// dashboard the close just revealed -- until a fresh first-finger ContactDown ends the swallow.
// Vertical drags and multi-touch chords cancel an armed edge swipe, a reused ID 0 never arms while
// another finger is still held, an add-on's page blocks edge swipes, and nightGlow or a sheet
// blocks them entirely.
func TestEdgeSwipeLiveOpenCloseAndSwallow(t *testing.T) {
	newDisplay := func() *Display {
		r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
		return &Display{r: r, on: true, pageShown: pageID{phase: "idle"}}
	}
	d := newDisplay()

	// Right-edge live drawer open: ~100 px of leftward travel (past the scaled 60 px trigger) opens
	// the drawer without waiting for the finger lift, and every gesture of that contact is
	// swallowed -- every kind, not just the release-time swipe.
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 1260, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 1160, Y: 402})
	if !d.drawer {
		t.Fatal("right-edge leftward drag did not open the drawer mid-gesture")
	}
	for _, g := range []touch.Gesture{
		{Kind: touch.SwipeLeft},
		{Kind: touch.Hold, X: 1160, Y: 402, Moved: true},
		{Kind: touch.Drag, X: 1160, Y: 402},
		{Kind: touch.Release, X: 1160, Y: 402},
		{Kind: touch.Tap},
	} {
		if !d.swallowEdgeSwipe(g) {
			t.Fatalf("%v from the fired contact was not swallowed", g.Kind)
		}
	}
	// A second finger landing while ID 0 is still down does not clear the swallow...
	d.edgeSwipeContact(touch.Contact{ID: 1, Phase: touch.ContactDown, X: 600, Y: 400})
	if !d.swallowEdgeSwipe(touch.Gesture{Kind: touch.SwipeLeft}) {
		t.Fatal("a second finger down cleared the edge-swipe swallow")
	}
	d.edgeSwipeContact(touch.Contact{ID: 1, Phase: touch.ContactUp, X: 600, Y: 400})
	// ...and neither does the fired contact's own ContactUp, which touch.go emits just before the
	// release-time SwipeLeft (or the follow-mode Release).
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 1160, Y: 402})
	if !d.swallowEdgeSwipe(touch.Gesture{Kind: touch.SwipeLeft}) {
		t.Fatal("the swallow did not survive the fired contact's ContactUp")
	}
	// A fresh first-finger ContactDown, with no other finger down, ends the swallow.
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 600, Y: 400})
	if d.swallowEdgeSwipe(touch.Gesture{Kind: touch.SwipeLeft}) {
		t.Fatal("a fresh first finger did not clear the edge-swipe swallow")
	}
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 600, Y: 400})

	// Live drawer close over a dashboard: with the drawer in over the dashboard, ~120 px of
	// rightward travel (past the scaled 65 px trigger) closes it mid-gesture and leaves the
	// dashboard up.
	d.dash, d.dashShowing, d.drawer = true, true, true
	d.pageShown = pageID{phase: "idle", drawer: true, dash: true}
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 700, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 820, Y: 405})
	if d.drawer {
		t.Fatal("rightward drag did not close the open drawer mid-gesture")
	}
	if !d.dashShowing {
		t.Fatal("closing the drawer took the dashboard away too")
	}
	// The closing finger's follow-mode Hold/Drag/Release would otherwise leave the dashboard
	// (a Hold at the left edge is edgeLeft -> leaveDashboard) or drag a dashboard tile: the
	// swallow eats all of them before they reach dashGesture.
	d.gesture(touch.Gesture{Kind: touch.Hold, X: 10, Y: 400, Moved: true})
	d.gesture(touch.Gesture{Kind: touch.Drag, X: 200, Y: 400})
	d.gesture(touch.Gesture{Kind: touch.Release, X: 200, Y: 400})
	if !d.dash || !d.dashShowing {
		t.Fatalf("follow-mode gestures after a live close reached the dashboard: dash=%v dashShowing=%v", d.dash, d.dashShowing)
	}
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 820, Y: 405})

	// An add-on's page on screen blocks edge swipes: every finger is the add-on's then.
	d.r.zmu.Lock()
	d.r.addon.pageAt.id = "weather"
	d.r.zmu.Unlock()
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 1260, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 1100, Y: 400})
	if d.drawer {
		t.Fatal("edge swipe opened the drawer over an add-on's page")
	}
	d.r.zmu.Lock()
	d.r.addon.pageAt.id = ""
	d.r.zmu.Unlock()
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 1100, Y: 400})

	// A reused ID 0 never arms while another finger is still held: the chord's second half
	// arriving at the right edge is not a fresh first finger.
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 600, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 1, Phase: touch.ContactDown, X: 600, Y: 500})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 600, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 1260, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 1100, Y: 400})
	if d.drawer {
		t.Fatal("reused ID 0 armed an edge swipe while another finger was still held")
	}
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 1100, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 1, Phase: touch.ContactUp, X: 600, Y: 500})

	// A vertical drag cancels the armed edge swipe: the horizontal move that follows never fires.
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 1260, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 1255, Y: 490})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 1100, Y: 490})
	if d.drawer {
		t.Fatal("vertical drag opened the drawer (edge swipe not cancelled)")
	}
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 1100, Y: 490})

	// A multi-touch chord cancels the armed single-finger edge swipe.
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 1260, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 1, Phase: touch.ContactDown, X: 600, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 1100, Y: 400})
	if d.drawer {
		t.Fatal("multi-touch chord opened the drawer (edge swipe not cancelled)")
	}
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 1100, Y: 400})
	d.edgeSwipeContact(touch.Contact{ID: 1, Phase: touch.ContactUp, X: 600, Y: 400})

	// nightGlow and the settings sheet both block edge swipes.
	for _, blocker := range []struct {
		name  string
		set   func(*Display)
		clear func(*Display)
	}{
		{"nightGlow", func(d *Display) { d.nightGlow = true }, func(d *Display) { d.nightGlow = false }},
		{"sheet", func(d *Display) { d.sheet = true }, func(d *Display) { d.sheet = false }},
	} {
		d.drawer, d.pageShown = false, pageID{phase: "idle"}
		blocker.set(d)
		d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 1260, Y: 400})
		d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 1100, Y: 400})
		if d.drawer {
			t.Fatalf("%s: edge swipe opened the drawer while blocked", blocker.name)
		}
		blocker.clear(d)
		d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 1100, Y: 400})
	}
}

// gpu_ui_fork.go: stripBucketH rounds content up to 512 px buckets, reuses a prevH that still fits
// (so switching to a shorter tab never reallocates the GPU texture with glTexImage2D), grows when
// the content no longer fits, and clamps at fxScrollMaxStripH.
func TestStripBucketH(t *testing.T) {
	for _, tc := range []struct {
		name         string
		totalH, prev int
		want         int
	}{
		{"empty content still gets the minimum bucket", 0, 0, 512},
		{"rounds up to a 512 bucket", 500, 0, 512},
		{"exact bucket fit (totalH+2 == 512)", 510, 0, 512},
		{"one pixel past a bucket grows", 511, 0, 1024},
		{"grows in 512 steps", 1200, 0, 1536},
		{"reuses a prevH that still fits", 100, 512, 512},
		{"reuses an exactly fitting prevH", 510, 512, 512},
		{"grows when prevH is one pixel short", 510, 511, 512},
		{"grows past a full bucket", 600, 512, 1024},
		{"clamps at fxScrollMaxStripH", 5000, 0, fxScrollMaxStripH},
		{"clamped content reuses a max-height prevH", 4094, 4096, 4096},
		{"an oversized prevH is not reused", 100, 5000, 512},
	} {
		if got := stripBucketH(tc.totalH, tc.prev); got != tc.want {
			t.Errorf("%s: stripBucketH(%d, %d) = %d, want %d", tc.name, tc.totalH, tc.prev, got, tc.want)
		}
	}
}

// gpu_ui_fork.go: the lazy strip's row helpers and strip-key hash behave on sub-ranges and over
// changed content, the fxOwnerDrawerBG slot is owned exclusively (claiming it invalidates the
// displaced feature's generation, other features cannot release it, and resetScroll releases it),
// and the property that makes incremental rendering safe: drawing rows in lazy chunks whose top
// divider rules live inside each row's own band produces the exact same pixels as one full pass.
func TestLazyStripRendersViewportThenExtendsIncrementally(t *testing.T) {
	// --- clearStripRows, copyRectRows and brightestRGBARows on sub-ranges ---
	mk := func() *image.RGBA {
		img := image.NewRGBA(image.Rect(0, 0, 16, 12))
		for y := 0; y < 12; y++ {
			for x := 0; x < 16; x++ {
				off := img.PixOffset(x, y)
				img.Pix[off], img.Pix[off+1], img.Pix[off+2], img.Pix[off+3] = uint8(y*10), uint8(x), 0, 255
			}
		}
		return img
	}

	img := mk()
	clearStripRows(img, 4, 8)
	for y := 0; y < 12; y++ {
		for x := 0; x < 16; x++ {
			off := img.PixOffset(x, y)
			if y >= 4 && y < 8 {
				if img.Pix[off] != 0 || img.Pix[off+1] != 0 || img.Pix[off+2] != 0 || img.Pix[off+3] != 0 {
					t.Fatalf("clearStripRows: row %d not cleared at x=%d", y, x)
				}
			} else if img.Pix[off] != uint8(y*10) || img.Pix[off+1] != uint8(x) || img.Pix[off+3] != 255 {
				t.Fatalf("clearStripRows: row %d touched outside the cleared range at x=%d", y, x)
			}
		}
	}
	clearStripRows(img, 8, 4) // inverted range: nothing happens
	clearStripRows(img, -20, 100)
	for i := range img.Pix {
		if img.Pix[i] != 0 {
			t.Fatal("clearStripRows with an over-spanning range did not clear everything")
		}
	}
	clearStripRows(nil, 0, 10) // nil image: no panic

	src, dst := mk(), image.NewRGBA(image.Rect(0, 0, 16, 12))
	for i := range dst.Pix {
		dst.Pix[i] = 0xAA
	}
	copyRectRows(dst, src, 2, 10, 3, 7)
	for y := 0; y < 12; y++ {
		for x := 0; x < 16; x++ {
			i := dst.PixOffset(x, y)
			if y >= 3 && y < 7 && x >= 2 && x < 10 {
				if !bytes.Equal(dst.Pix[i:i+4], src.Pix[i:i+4]) {
					t.Fatalf("copyRectRows: (%d,%d) not copied", x, y)
				}
			} else {
				for k := range 4 {
					if dst.Pix[i+k] != 0xAA {
						t.Fatalf("copyRectRows: (%d,%d) touched outside the copied range", x, y)
					}
				}
			}
		}
	}
	whole := image.NewRGBA(image.Rect(0, 0, 16, 12))
	copyRectRows(whole, src, -20, 50, -20, 50) // over-spanning range clips to the intersection
	if !bytes.Equal(whole.Pix, src.Pix) {
		t.Fatal("copyRectRows with an over-spanning range did not copy everything")
	}
	noop := image.NewRGBA(image.Rect(0, 0, 16, 12))
	copyRectRows(noop, src, 5, 5, 0, 10) // empty range: nothing copied
	for i := range noop.Pix {
		if noop.Pix[i] != 0 {
			t.Fatal("copyRectRows with an empty range copied something")
		}
	}
	copyRectRows(nil, src, 0, 10, 0, 10) // nil dst/src: no panic
	copyRectRows(noop, nil, 0, 10, 0, 10)

	bright := mk()
	clearStripRows(bright, 4, 8)
	if got := brightestRGBARows(bright, 3, 7); got != 30 {
		t.Fatalf("brightestRGBARows(3, 7) = %d, want 30 (only intact row 3 counts)", got)
	}
	if got := brightestRGBARows(bright, 0, 3); got != 20 {
		t.Fatalf("brightestRGBARows(0, 3) = %d, want 20", got)
	}
	if got := brightestRGBARows(bright, 8, 12); got != 110 {
		t.Fatalf("brightestRGBARows(8, 12) = %d, want 110", got)
	}
	if got := brightestRGBARows(bright, 10, 100); got != 110 {
		t.Fatalf("brightestRGBARows clamps y1: got %d, want 110", got)
	}
	if got := brightestRGBARows(bright, 5, 5); got != 0 {
		t.Fatalf("brightestRGBARows of an empty range = %d, want 0", got)
	}
	if got := brightestRGBARows(nil, 0, 10); got != 255 {
		t.Fatalf("brightestRGBARows(nil) = %d, want 255", got)
	}

	// --- hashRows differentiates note strings and row content ---
	card := image.Rect(0, 0, 900, 700)
	list := image.Rect(0, 100, 900, 690)
	bg := color.RGBA{9, 8, 7, 255}
	rows := []settingRow{
		{id: "r1", label: "Brightness", kind: ctlValue, value: "60%"},
		{id: "r2", label: "Night light", kind: ctlToggle, on: true},
	}
	base := hashRows("style", card, list, bg, rows, "note")
	if hashRows("style", card, list, bg, rows, "note") != base {
		t.Fatal("hashRows is not deterministic")
	}
	if hashRows("style", card, list, bg, rows, "other note") == base {
		t.Fatal("hashRows ignores the note string")
	}
	more := append(slices.Clone(rows), settingRow{id: "r3", label: "More", kind: ctlValue})
	if hashRows("style", card, list, bg, more, "note") == base {
		t.Fatal("hashRows ignores a changed row list")
	}
	relabeled := slices.Clone(rows)
	relabeled[1].label = "Night Light"
	if hashRows("style", card, list, bg, relabeled, "note") == base {
		t.Fatal("hashRows ignores a changed row label")
	}
	rekinded := slices.Clone(rows)
	rekinded[0].kind = ctlToggle
	if hashRows("style", card, list, bg, rekinded, "note") == base {
		t.Fatal("hashRows ignores a changed row kind")
	}
	if hashRows("other style", card, list, bg, rows, "note") == base {
		t.Fatal("hashRows ignores the style key")
	}
	if hashRows("style", card, list, color.RGBA{1, 2, 3, 255}, rows, "note") == base {
		t.Fatal("hashRows ignores the background color")
	}

	// --- fxOwnerDrawerBG slot ownership on the shared t2 ---
	var st gpuUIState
	dev := &fakeFXPrewarmDev{gen: 1}
	st.clock.glowGen = 7
	st.claimSlot(fxTexOverlay, fxOwnerGlow)
	st.claimSlot(fxTexOverlay, fxOwnerDrawerBG)
	if st.clock.glowGen != 0 {
		t.Fatalf("glowGen = %d after the drawer backdrop claimed t2, want 0 (invalidated)", st.clock.glowGen)
	}
	if st.texOwner[fxTexOverlay] != fxOwnerDrawerBG {
		t.Fatalf("texOwner[fxTexOverlay] = %v, want fxOwnerDrawerBG", st.texOwner[fxTexOverlay])
	}
	releasedBefore := len(dev.released)
	st.releaseOwned(dev, fxTexOverlay, fxOwnerGlow)
	if len(dev.released) != releasedBefore {
		t.Fatalf("releaseOwned by fxOwnerGlow released %v, want nothing (slot is the drawer backdrop's)", dev.released[releasedBefore:])
	}
	if st.texOwner[fxTexOverlay] != fxOwnerDrawerBG {
		t.Fatalf("texOwner[fxTexOverlay] = %v after Glow's releaseOwned, want still fxOwnerDrawerBG", st.texOwner[fxTexOverlay])
	}
	// Drawer uses dedicated slots t4/t5 so claiming them never evicts Dashboard/YouTube on t0/t1.
	st.dash.bgGen = 5
	st.dash.ring.gen = 6
	st.claimSlot(fxSlotPage, fxOwnerDash)
	st.claimSlot(fxSlotStrip, fxOwnerDash)
	st.claimSlot(fxSlotDrawer, fxOwnerSlide)
	st.claimSlot(fxSlotDrawerRow, fxOwnerSlide)
	if st.dash.bgGen != 5 || st.dash.ring.gen != 6 {
		t.Fatalf("Drawer t4/t5 evicted Dashboard t0/t1: bgGen=%d ringGen=%d", st.dash.bgGen, st.dash.ring.gen)
	}
	// resetScroll releases the drawer backdrop's slot cleanly.
	st.drawerBGGen = 3
	st.resetScroll(dev)
	if st.texOwner[fxTexOverlay] != fxOwnerNone {
		t.Fatalf("texOwner[fxTexOverlay] = %v after resetScroll, want fxOwnerNone", st.texOwner[fxTexOverlay])
	}
	if st.drawerBGGen != 0 {
		t.Fatalf("resetScroll left the drawer backdrop gen=%d", st.drawerBGGen)
	}
	bgReleased := false
	for _, slot := range dev.released[releasedBefore:] {
		if slot == fxTexOverlay {
			bgReleased = true
		}
	}
	if !bgReleased {
		t.Fatalf("resetScroll released %v, want fxTexOverlay among them", dev.released[releasedBefore:])
	}

	// --- Chunked lazy rendering matches one full pass exactly ---
	keepPalette(t)
	applyTheme(current())
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	r.useFont()
	rows2 := []settingRow{
		{id: "h1", label: "Display", kind: ctlHeading},
		{id: "bright", label: "Brightness", sub: "How bright the screen looks", kind: ctlValue, value: "60%"},
		{id: "night", label: "Night light", kind: ctlToggle, on: true},
		{id: "long", label: "A setting whose label is long enough to wrap onto more than one line inside the card", sub: "with a sub-line underneath it as well", kind: ctlToggle},
		{id: "check", label: "Check now", kind: ctlButton, button: "Check"},
		{id: "vol", label: "Volume", sub: "Speaker and headphones", kind: ctlValue, value: "12"},
	}
	card2 := image.Rect(40, 0, 1240, 780)
	var tops, heights []int
	totalH := 0
	for _, row := range rows2 {
		rh := r.rowHeight(card2, row)
		tops, heights = append(tops, totalH), append(heights, rh)
		totalH += rh
	}
	texH := stripBucketH(totalH, 0)
	stripRect := image.Rect(card2.Min.X, 0, card2.Max.X, texH)

	// drawRows mirrors prepareLazyStrip's paintRange: the chunk clears its own y0..y1 band first
	// (unless rendering fresh), and every row's top divider rule is drawn inside that row's own
	// [top, top+rh) band, so adjacent chunks never overwrite each other's divider.
	drawRows := func(img *image.RGBA, r0, r1 int, clear bool) {
		y0 := tops[r0]
		y1 := tops[r1-1] + heights[r1-1]
		if r1 == len(rows2) {
			y1 = min(y1+2, texH) // transparent guard rows, as in paintRange
		}
		if clear {
			clearStripRows(img, y0, y1)
		}
		origDst, origPress := r.dst, r.press
		r.dst, r.press.on = img, false
		r.pending = r.pending[:0]
		for i := r0; i < r1; i++ {
			row := rows2[i]
			top := tops[i]
			if i > 0 && rows2[i-1].kind != ctlHeading && row.kind != ctlHeading {
				r.rule(card2.Min.X+r.rowIn(), card2.Max.X-r.rowIn(), top, 0.6)
			}
			r.settingRow(card2, top, row)
		}
		r.dst, r.press = origDst, origPress
	}

	one := image.NewRGBA(stripRect)
	drawRows(one, 0, len(rows2), false)

	const mid = 3
	two := image.NewRGBA(stripRect)
	drawRows(two, 0, mid, false)         // first viewport-first chunk onto a fresh strip
	drawRows(two, mid, len(rows2), true) // incremental downward extension chunk

	if !bytes.Equal(one.Pix, two.Pix) {
		for y := 0; y < texH; y++ {
			for x := card2.Min.X; x < card2.Max.X; x++ {
				i := one.PixOffset(x, y)
				if !bytes.Equal(one.Pix[i:i+4], two.Pix[i:i+4]) {
					t.Fatalf("chunked lazy strip differs from a single pass at (%d,%d): one=%v two=%v",
						x, y, one.Pix[i:i+4], two.Pix[i:i+4])
				}
			}
		}
	}
}

func TestGPURainbowReuseSurvivesCueResetAndControlPressBands(t *testing.T) {
	// MF-NEW-1 regression guard: tryGPUCueFX calls turn.reset() on every Rainbow frame before
	// tryGPURainbowSettled runs, so reset() must clear only baseOK and leave rbBaseOK intact;
	// resetForGen clears both on helper restart.
	var g gpuUIState
	g.turn.baseOK = true
	g.turn.rbBaseOK = true
	g.turn.reset()
	if g.turn.baseOK {
		t.Fatal("turn.reset() did not clear Cue baseOK")
	}
	if !g.turn.rbBaseOK {
		t.Fatal("turn.reset() cleared Rainbow rbBaseOK (defeats settled-Rainbow canvas reuse)")
	}
	g.resetForGen(nil, 2)
	if g.turn.rbBaseOK {
		t.Fatal("resetForGen did not clear Rainbow rbBaseOK")
	}

	// Color/Fan band drag guard: dragging on Kelvin/Hue or Fan speed stays on GPU; pressing a
	// button (Done, swatch, preset) falls back to CPU so button press feedback still renders.
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	kRect := image.Rect(300, 300, 900, 360)
	hRect := image.Rect(300, 420, 900, 480)
	doneRect := image.Rect(800, 600, 920, 650)
	czones := []colorZone{
		{r: kRect, kind: colorPartWhite},
		{r: hRect, kind: colorPartHue},
		{r: doneRect, kind: colorPartDone},
	}
	if !r.pressOnColorBand(scene{press: pressView{on: true, at: image.Pt(500, 330)}}, czones) {
		t.Fatal("pressOnColorBand rejected Kelvin bar drag")
	}
	if !r.pressOnColorBand(scene{press: pressView{on: true, at: image.Pt(500, 450)}}, czones) {
		t.Fatal("pressOnColorBand rejected Hue bar drag")
	}
	if r.pressOnColorBand(scene{press: pressView{on: true, at: image.Pt(850, 625)}}, czones) {
		t.Fatal("pressOnColorBand accepted Done button press (should fall back to CPU)")
	}

	speedRect := image.Rect(300, 360, 900, 410)
	fzones := []mediaZone{
		{r: speedRect, kind: fanPartSpeed},
		{r: doneRect, kind: fanPartDone},
	}
	if !r.pressOnFanSpeed(scene{press: pressView{on: true, at: image.Pt(600, 385)}}, fzones) {
		t.Fatal("pressOnFanSpeed rejected speed bar drag")
	}
	if r.pressOnFanSpeed(scene{press: pressView{on: true, at: image.Pt(850, 625)}}, fzones) {
		t.Fatal("pressOnFanSpeed accepted Done button press (should fall back to CPU)")
	}
}

func BenchmarkDrawerScrollShow8(b *testing.B) {
	oldPreview := skinPreview
	b.Cleanup(func() { skinPreview = oldPreview })
	skinPreview = skinFieldNotes
	applyTheme(current())

	at := time.Date(2026, 10, 4, 14, 7, 0, 0, time.Local)
	stations := make([]string, 30)
	for i := range stations {
		stations[i] = "Example Radio Station Stream"
	}
	s := scene{
		now: at, phase: "idle",
		showDrawer: true, drawerTab: drawerRadio,
		radio: home.Radio{Configured: true, Source: config.RadioPopular, Stations: stations},
	}
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	r.draw(s) // warm up caches (first frame)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.drawerScroll = (i % 10) * 60
		s.now = at.Add(time.Duration(i%8) * 50 * time.Millisecond)
		r.draw(s)
	}
}
