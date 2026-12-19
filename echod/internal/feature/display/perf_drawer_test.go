//go:build !dot && !spot

package display

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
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
	// Minute-precision clock caps at the next minute (and at 4s).
	at := time.Date(2026, 10, 4, 14, 7, 58, 700_000_000, time.Local)
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	s := scene{phase: "idle", slideshow: img, style: styleFacts{kind: styleWeather, chosen: true}}
	if got := weatherBoundaryWait(s, at, 30*time.Second); got != 1300*time.Millisecond {
		t.Fatalf("minute boundary wait = %v, want 1.3s", got)
	}
	atMid := time.Date(2026, 10, 4, 14, 7, 10, 0, time.Local)
	if got := weatherBoundaryWait(s, atMid, 30*time.Second); got != 4*time.Second {
		t.Fatalf("mid-minute wait = %v, want 4s", got)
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
	}
	if !bytes.Equal(dGot.Pix, dWant.Pix) {
		t.Fatalf("unrolled dimAll differs from reference")
	}
}

func TestClearGPUOverlaysClearsStaleHitBoxes(t *testing.T) {
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 1280, 800)))
	box := image.Rect(100, 100, 500, 300)
	r.setPopupAt(box)
	r.setCaptionsAt(box)
	r.setPortalPill(image.Rect(900, 10, 1200, 44))
	r.seekBars.begin()
	r.seekBars.drew(seekZone{bar: box})
	r.seekBars.publish()

	wantPortal := image.Rect(920, 12, 1180, 42)
	r.clearGPUOverlays(wantPortal)

	if r.popupTapped(image.Pt(200, 200)) {
		t.Fatal("stale popupAt not cleared")
	}
	if r.captionsAt.Overlaps(box) {
		t.Fatal("stale captionsAt not cleared")
	}
	if !r.seekBars.zone().bar.Empty() {
		t.Fatal("stale seekBar not cleared")
	}
	if got := r.portalPillAt(); got != wantPortal {
		t.Fatalf("portalPill = %v, want %v", got, wantPortal)
	}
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
