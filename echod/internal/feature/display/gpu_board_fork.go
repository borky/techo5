//go:build !dot && !spot

package display

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

// Fork-only GPU Local Dashboard compositor (zero techo5-gpu.c / ABI changes):
//   - Slot 31 (fxProgBoardSurface, FXItems): renders rounded Glass/Default card surfaces, pinned
//     dock backing surfaces, directional upper-left specular bevel, subtle rim refraction sampling
//     t9 (1/4-res CPU-blurred wallpaper for exact CPU/GPU parity), drop shadow, active domain tint,
//     and live 60 fps slider fill bars — all inside Set 0 with vertex scroll & clip math!
//   - Base pass: fxProgBaseT0 sampling t0 (full-res wallpaper/gradient, uploaded once per backdrop).
//   - Set 1: fxProgQuadT1 sampling t1 (2x-viewport tiled scroll ring of transparent card text/icons).
//   - Set 2: fxProgQuadT6 sampling t6 (pinned non-scrolling dock foregrounds), OR fxProgQuadT3
//     sampling t3 during 60 fps view transitions.
//   - Set 3: fxProgOverlay (Mode B: edge handle, unreachable pill, running timers, privacy dots).
//
// Gated strictly on Caps().ABIVersion >= 2 && Caps().MaxPrograms > fxProgBoardSurface; older
// helpers and non-GPU boards fall back cleanly to CPU board_cards.go.

const (
	fxProgBoardSurface uint32 = 31 // FXItems: Glass/Default card & dock surfaces + sliders

	boardSurfScroll uint32 = 1 << 0
	boardSurfSlide  uint32 = 1 << 1
	boardSurfGlass  uint32 = 1 << 2
)

// fxBoardSurfaceShader renders anti-aliased rounded Glass/Default cards, dock surfaces, and live
// slider fills in one branch-light OP_FX_ITEMS pass sampling t9 (1/4-res blurred wallpaper).
//
//	p[0] = (fromScroll, toScroll, scrollDur, maxScroll)
//	p[1] = (clipY0, clipY1, glassOn, 0)
//	p[2] = (rimLightR, rimLightG, rimLightB, rimLightA)
//	p[3] = (rimDarkR,  rimDarkG,  rimDarkB,  rimDarkA)
//	p[4] = (sheenStrength, shadowAlpha, rimWidthPx, refractPx)
//	p[5] = (slideDistX, slideDur, slideElapsed, 0)
//	a0   = (x0, y0, x1, y1) in canvas pixels before scroll/slide
//	a1   = (fillR, fillG, fillB, fillAlpha)
//	a2   = (radiusPx, flags, padShadowPx, botShadeScale)
const fxBoardSurfaceShader = `
varying highp vec2 v_pos;
varying highp vec4 v_rect;
varying lowp vec4 v_fill;
varying highp vec4 v_meta; // (radius, isGlass, botShadeScale, 0)
varying lowp float v_doScroll;

#ifdef VERTEX
void item() {
	float ldur = p[0].z;
	float lt = ldur > 0.001 ? clamp(since / ldur, 0.0, 1.0) : 1.0;
	float lu = 1.0 - lt;
	float scroll = floor(mix(p[0].x, p[0].y, 1.0 - lu * lu * lu) + 0.5);

	float sdur = p[5].y;
	float st = sdur > 0.001 ? clamp((since + p[5].z) / sdur, 0.0, 1.0) : 1.0;
	float su = 1.0 - st;
	float slideX = floor(p[5].x * (su * su * su) + 0.5);

	float flags = a2.y;
	float doScroll = mod(flags, 2.0);
	float doSlide  = mod(floor(flags * 0.5), 2.0);
	float isGlass  = mod(floor(flags * 0.25), 2.0);

	vec4 rc = vec4(
		a0.x + slideX * doSlide,
		a0.y - scroll * doScroll,
		a0.z + slideX * doSlide,
		a0.w - scroll * doScroll
	);
	float pad = max(a2.z, 1.0);
	float clipY0 = p[1].x;
	float clipY1 = p[1].y;
	if (doScroll > 0.5 && (rc.w + pad <= clipY0 || rc.y - pad >= clipY1)) {
		v_pos = vec2(0.0);
		v_rect = vec4(0.0);
		v_fill = vec4(0.0);
		v_meta = vec4(0.0);
		v_doScroll = 0.0;
		gl_Position = vec4(-2.0, -2.0, 0.0, 1.0);
		return;
	}
	vec2 qmin = rc.xy - vec2(pad);
	vec2 qmax = rc.zw + vec2(pad, pad + 3.0);
	if (doScroll > 0.5) {
		qmin.y = max(qmin.y, clipY0);
		qmax.y = min(qmax.y, clipY1);
	}
	vec2 pos = mix(qmin, qmax, corner);
	v_pos = pos;
	v_rect = rc;
	v_fill = a1;
	v_meta = vec4(a2.x, isGlass, a2.w > 0.01 ? a2.w : 1.0, a2.w < -0.5 ? 1.0 : 0.0);
	v_doScroll = doScroll;
	gl_Position = at(pos);
}
#else
vec4 color() {
	vec2 hs = max((v_rect.zw - v_rect.xy) * 0.5, vec2(0.5));
	vec2 center = v_rect.xy + hs;
	float r = min(v_meta.x, min(hs.x, hs.y));
	vec2 q = abs(v_pos - center) - (hs - vec2(r));
	float d = length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - r;
	float cov = clamp(0.5 - d, 0.0, 1.0);

	// Soft outer drop shadow (skipped for flat SDF shapes where v_meta.w > 0.5).
	float shAlpha = 0.0;
	if (v_meta.w < 0.5 && p[4].y > 0.001 && d > -0.5) {
		vec2 sq = abs((v_pos - vec2(0.0, 3.0)) - center) - (hs - vec2(r));
		float sd = length(max(sq, 0.0)) + min(max(sq.x, sq.y), 0.0) - r;
		float sh = clamp(1.0 - max(sd, 0.0) / 8.0, 0.0, 1.0);
		shAlpha = sh * sh * p[4].y * (1.0 - cov);
	}

	vec2 uv01 = clamp((v_pos - v_rect.xy) / max(v_rect.zw - v_rect.xy, vec2(1.0)), 0.0, 1.0);
	vec3 fillRGB = mix(v_fill.rgb, v_fill.rgb * v_meta.z, uv01.y);
	vec3 surf = fillRGB;
	float outA = cov * v_fill.a;

	if (v_meta.y > 0.5 && p[1].z > 0.5) {
		vec2 scrUV = v_pos / csize;
		// Subtle edge refraction near the glass rim.
		if (d > -8.0 && p[4].w > 0.01) {
			float ef = clamp((d + 8.0) / 8.0, 0.0, 1.0);
			vec2 nrm = (v_pos - center) / hs;
			scrUV -= (nrm * ef * p[4].w) / csize;
		}
		vec3 bg = texture2D(t9, clamp(scrUV, vec2(0.002), vec2(0.998))).rgb;
		surf = mix(bg, fillRGB, v_fill.a);
		// Subtle upper inner glass sheen.
		float sheen = clamp(1.0 - uv01.y / 0.35, 0.0, 1.0) * p[4].x;
		surf = mix(surf, vec3(1.0), sheen);
		outA = cov;
	}

	// Directional upper-left specular bevel rim (skipped for flat SDF shapes).
	if (v_meta.w < 0.5 && cov > 0.001 && d > -p[4].z) {
		float rimCov = clamp((d + p[4].z) / max(p[4].z, 0.5), 0.0, 1.0);
		float dir = clamp(1.0 - (uv01.x * 0.55 + uv01.y * 0.65), 0.0, 1.0);
		vec4 rim = mix(p[3], p[2], dir);
		surf = mix(surf, rim.rgb, rim.a * rimCov);
	}

	// Premultiply card over drop shadow.
	vec3 pm = surf * outA;
	float totalA = outA + shAlpha;
	return vec4(pm, totalA);
}
#endif
`

type gpuBoardState struct {
	progTried uint64
	progOK    bool

	bgGen   uint64
	bgKey   string
	bgTop   int
	blurGen uint64
	blurKey string

	dockGen           uint64
	dockKey           string
	dockTop           int
	dockTexW          int
	dockTexH          int
	dockOrigin        image.Point
	dockAtlas         *gpuGlyphAtlas
	dockAtlasY        int
	dockCompactAtlas  *gpuGlyphAtlas
	dockCompactAtlasY int
	dragPillW         int
	dragPillH         int
	dragPillPad       int

	// Cached GPU More-Info popup foreground + embedded glyph atlas in t4 (fxSlotDrawer).
	popGen     uint64
	popKey     string
	popTop     int
	popTexH    int
	popAtlas   *gpuGlyphAtlas
	popAtlasY  int
	popSliders []popupSliderSpec
	popZones   []popupZone
	popPanel   image.Rectangle

	docID     string
	viewKey   string
	viewIdx   int
	transGen  uint64
	transAt   time.Time
	transKey  string
	transDir  float32
	transLive bool

	ring gpuScrollRing
	anim gpuScrollAnim
}

func (g *gpuUIState) ensureBoardSurfaceProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensureLayerRuntime(dev)
	if gen == 0 {
		return 0
	}
	if capper, ok := dev.(interface{ GPUCaps() gpu.Caps }); ok {
		c := capper.GPUCaps()
		if c.ABIVersion < 2 || c.MaxPrograms <= fxProgBoardSurface {
			return 0
		}
	} else {
		return 0
	}
	if g.board.progTried == gen {
		if g.board.progOK {
			return gen
		}
		return 0
	}
	g.board.progTried = gen
	g.board.progOK = false
	if err := dev.SetFXProgram(fxProgBoardSurface, gpu.FXItems, fxBoardSurfaceShader); err != nil {
		slog.Warn("gpu board: surface shader failed; using CPU", "err", err)
		return 0
	}
	g.board.progOK = true
	return gen
}

func (g *gpuUIState) resetBoard(dev interface{ ReleaseFXTexture(uint32) }) {
	bs := &g.board
	g.clearLastLive("board")
	if bs.bgGen == 0 && bs.blurGen == 0 && bs.dockGen == 0 && bs.popGen == 0 && bs.ring.gen == 0 &&
		g.texOwner[fxSlotPage] != fxOwnerBoard &&
		g.texOwner[fxSlotStrip] != fxOwnerBoard &&
		g.texOwner[fxSlotModal] != fxOwnerBoard &&
		g.texOwner[fxSlotAux] != fxOwnerBoard &&
		g.texOwner[fxSlotDrawer] != fxOwnerBoard {
		return
	}
	bs.bgGen, bs.bgKey, bs.bgTop = 0, "", 0
	bs.blurGen, bs.blurKey = 0, ""
	bs.dockGen, bs.dockKey, bs.dockTop, bs.dockTexW, bs.dockTexH, bs.dockOrigin = 0, "", 0, 0, 0, image.Point{}
	bs.dockAtlas, bs.dockAtlasY = nil, 0
	bs.dockCompactAtlas, bs.dockCompactAtlasY = nil, 0
	bs.dragPillW, bs.dragPillH, bs.dragPillPad = 0, 0, 0
	bs.popGen, bs.popKey, bs.popTop, bs.popTexH = 0, "", 0, 0
	bs.popAtlas, bs.popAtlasY, bs.popSliders, bs.popZones, bs.popPanel = nil, 0, nil, nil, image.Rectangle{}
	bs.docID, bs.viewKey, bs.transLive = "", "", false
	bs.anim.reset()
	bs.ring.reset(g, dev)
	if dev != nil {
		g.releaseOwned(dev, fxSlotPage, fxOwnerBoard)
		g.releaseOwned(dev, fxSlotModal, fxOwnerBoard)
		g.releaseOwned(dev, fxSlotAux, fxOwnerBoard)
		g.releaseOwned(dev, fxSlotDrawer, fxOwnerBoard)
	}
}

func (g *gpuUIState) resetBoardPopupCache(dev interface{ ReleaseFXTexture(uint32) }) {
	bs := &g.board
	if bs.popGen == 0 && bs.popKey == "" && g.texOwner[fxSlotDrawer] != fxOwnerBoard {
		return
	}
	bs.popGen, bs.popKey, bs.popTop, bs.popTexH = 0, "", 0, 0
	bs.popAtlas, bs.popAtlasY, bs.popSliders, bs.popZones, bs.popPanel = nil, 0, nil, nil, image.Rectangle{}
	if dev != nil {
		g.releaseOwned(dev, fxSlotDrawer, fxOwnerBoard)
	}
}

const (
	boardTransDur      = 220 * time.Millisecond
	boardDragPillSlotH = 88
)

// tryGPUBoard renders Local Dashboards (live view, on-device edit mode, and More-Info popups) via
// the 4-ItemSet GPU pipeline:
// Base(t0 or blurred t8) + Set 0(fxProgBoardSurface + t9) + Set 1(t1 scroll ring or t4 popup FG)
// + Set 2(t6 docks/edit chrome/live % glyphs or t3 view trans or SDF popup sliders) + Set 3(Mode B).
func (d *Display) tryGPUBoard(s scene, now time.Time, openingDash bool) (time.Duration, bool) {
	lb := s.drawn.Local
	if lb == nil || lb.Doc == nil {
		d.gpuUI.resetBoard(d.dev)
		return 0, false
	}
	if s.dashClimate != nil || s.dashAlarm != nil || s.dashVacuum != nil || s.dashMedia != nil ||
		s.appsPop || s.volSlider.open || s.showDrawer || gpuTakeoverBlocked(s) || s.ytapp != nil ||
		s.showCamera || s.showAlert || s.showCalendar || s.addonPage != nil ||
		s.custom.name != "" || s.showCast || s.showDeck || s.showRadar || s.showWeather || s.eq != nil {
		return 0, false
	}
	gen := d.gpuUI.ensureBoardSurfaceProgram(d.dev)
	if gen == 0 {
		return 0, false
	}
	if !d.gpuUI.ensureExtraQuadsV2(d.dev) {
		return 0, false
	}

	r := d.r
	r.useFont()
	area := r.dst.Rect
	states := boards.Get().EntitiesStore().Snapshot()
	th := resolveBoardTheme(lb.Doc.Theme(), nil, boardSystemDark())
	useGPUBlur := th.Glass && d.gpuUI.ensureBlurV2(d.dev) == gen
	var bg, blurred *image.RGBA
	if useGPUBlur {
		// Skip the ~84 ms CPU blurQuarterRes on GPU v2; t0 -> t7 -> t9 Kawase blur runs in <1 ms!
		bg = getBoardWallpaper(area.Dx(), area.Dy(), th)
		blurred = bg
	} else {
		bg, blurred = getBoardBackdrop(area.Dx(), area.Dy(), th)
	}
	if bg == nil {
		return 0, false
	}

	bs := &d.gpuUI.board
	bgKey := th.backdropKey(r.w, r.h)
	popupRefresh := false
	// GPU More-Info Popup path: renders Kawase-blurred frozen board (t8) + GPU Glass modal surface
	// (Set 0 fxProgBoardSurface) + cached panel-sized transparent popup foreground + glyph atlas (t4)
	// + 60 fps zero-repaint GPU sliders (Set 2 fxProgQuadSDF).
	if !lb.Editing && boardPopupVisible(now) {
		if bs.bgGen == gen && bs.bgKey == bgKey &&
			d.gpuUI.lastLive.valid && d.gpuUI.lastLive.gen == gen && d.gpuUI.lastLive.source == "board" &&
			d.gpuUI.texOwner[fxSlotPage] == fxOwnerBoard && d.gpuUI.texOwner[fxSlotStrip] == fxOwnerBoard {
			if next, ok := d.tryGPUBoardPopup(s, gen, lb, area, th, bg, blurred, useGPUBlur, states, now); ok {
				return next, true
			}
			// Only fall back to CPU if the popup is still genuinely active (e.g. cold t3 snapshot).
			// When the close animation finishes at p<=0.01, proceed straight to the live GPU board.
			if boardPopupVisible(now) {
				return 0, false
			}
		} else {
			// Theme/backdrop changed (or board textures were displaced) while the popup is open:
			// rebuild t0/t9/t1/t6 + lastLive offscreen first, then composite the popup in one frame.
			popupRefresh = true
		}
	}
	if !popupRefresh {
		d.gpuUI.resetBoardPopupCache(d.dev)
	}

	var sel dashdoc.Selection
	if lb.Editing && lb.Session != nil {
		sel = lb.Session.Selection()
	}
	plan := layoutBoard(lb.Doc, lb.ViewPath, area, th, blurred, states, lb.Editing, lb.Editing, now)
	if plan == nil {
		return 0, false
	}

	// Detect same-board view switch (not opening a different board or editing) and trigger a 60 fps directional slide + t3 fade.
	curViewIdx := 0
	for i, v := range lb.Doc.Views() {
		if v.Path() == plan.ViewPath {
			curViewIdx = i
			break
		}
	}
	curViewKey := lb.Doc.ID() + "/" + plan.ViewPath
	if !lb.Editing && !openingDash && !popupRefresh && bs.docID == lb.Doc.ID() && bs.viewKey != "" && bs.viewKey != curViewKey {
		if key, ok := d.snapshotLivePageToT3(gen, "board"); ok {
			dir := float32(1)
			if curViewIdx < bs.viewIdx {
				dir = -1
			}
			bs.transGen = gen
			bs.transAt = now
			bs.transKey = key
			bs.transDir = dir
			bs.transLive = true
		}
	} else if lb.Editing || openingDash || popupRefresh || bs.docID != lb.Doc.ID() {
		bs.transLive = false
		bs.transDir = 0
	}
	bs.docID = lb.Doc.ID()
	bs.viewKey = curViewKey
	bs.viewIdx = curViewIdx
	boardSyncViewTracker(lb.Doc.ID(), plan.ViewPath, curViewIdx)

	// 1. Upload full-res wallpaper to t0 (fxSlotPage) once per backdrop key.
	if bs.bgGen != gen || bs.bgKey != bgKey || d.gpuUI.texOwner[fxSlotPage] != fxOwnerBoard {
		var btop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerBoard, r.w, r.h, area, false, true, func(dst *image.RGBA) (int, int, bool) {
			draw.Draw(dst, dst.Rect, bg, image.Point{}, draw.Src)
			btop = brightestRGBAFast(dst)
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu board: wallpaper upload failed", "err", err)
			return 0, false
		}
		bs.bgGen, bs.bgKey, bs.bgTop = gen, bgKey, btop
	}

	// 2. Populate 1/4-res blurred wallpaper in t9 (fxSlotAux) once per Glass backdrop key.
	// On GPU v2, run 2-pass Kawase blur t0 -> t7 -> t9 in <1 ms instead of 84 ms CPU blur!
	surfReads := uint32(0)
	hasGlassBlur := false
	if th.Glass {
		if bs.blurGen != gen || bs.blurKey != bgKey || d.gpuUI.texOwner[fxSlotAux] != fxOwnerBoard {
			if useGPUBlur && d.gpuUI.prepareKawaseBlurToSlot(d.dev, fxSlotAux, fxOwnerBoard, 1.0, 1<<fxSlotPage, r.w, r.h, 1.0) {
				bs.blurGen, bs.blurKey = gen, bgKey
			} else {
				_, cpuBlurred := getBoardBackdrop(area.Dx(), area.Dy(), th)
				if cpuBlurred != nil {
					bw, bh := cpuBlurred.Rect.Dx(), cpuBlurred.Rect.Dy()
					err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotAux, fxOwnerBoard, bw, bh, cpuBlurred.Rect, true, true, func(dst *image.RGBA) (int, int, bool) {
						draw.Draw(dst, dst.Rect, cpuBlurred, image.Point{}, draw.Src)
						return 0, 0, true
					})
					if err != nil {
						slog.Warn("gpu board: blurred backdrop upload failed", "err", err)
						return 0, false
					}
					bs.blurGen, bs.blurKey = gen, bgKey
				}
			}
		}
		if bs.blurGen == gen && bs.blurKey == bgKey && d.gpuUI.texOwner[fxSlotAux] == fxOwnerBoard {
			surfReads = 1 << fxSlotAux
			hasGlassBlur = true
		}
	}

	// 3. Collect interactive touch zones (zero pixels) + build Set 0 surface quads.
	geomKey := boardGeomKey(lb.Doc.ID(), lb.Doc.Rev(), plan.ViewPath, r.w, r.h, plan.ContentH, th, lb.Editing)
	maxScroll := max(plan.ContentH-plan.ContentRect.Dy(), 0)
	scroll := min(max(s.dashScroll, 0), maxScroll)
	fingerDown := s.press.down || d.edgeSwipe.isFingerDown()
	fromScroll, scrollDur, everyMs, untilMs := bs.anim.step(geomKey, scroll, fingerDown, now, 70)
	if openingDash {
		bs.anim.snap(scroll)
		fromScroll, scrollDur, everyMs, untilMs = float64(scroll), 0, 0, 0
	}

	m := newBoardMetrics(area, th)
	liveAdj := !lb.Editing && !bs.transLive && s.dashAdjust.entity != "" && boardPlanHasSliderCard(plan, s.dashAdjust.entity)

	var tiles []dashTile
	optsBase := boardRenderOpts{
		Scroll:          scroll,
		Adjust:          s.dashAdjust,
		EditMode:        lb.Editing,
		OnDeviceEditBar: lb.Editing,
		Selected:        sel,
		Now:             now,
		States:          states,
		FGOnly:          true,
		Unreachable:     lb.Unreachable,
		GPUAdjustLive:   liveAdj,
		GPUDragGhost:    lb.Editing,
		PrePlan:         plan,
		PreTheme:        &th,
	}
	if !lb.Editing {
		optsZones := optsBase
		optsZones.ZonesOnly = true
		_, tiles = r.renderBoard(lb.Doc, lb.ViewPath, area, optsZones)
	}

	// Build Set 0 surface quads: scrolling card surfaces + pinned dock backing surfaces
	// + live 60 fps card slider tracks/fills + edit drop-target breathing highlight.
	sc := func(px int) int { return scaleBoardPx(px, area, th.UIScale) }
	rad := float32(sc(int(th.CornerRad)))
	glassFlag := uint32(0)
	if th.Glass && hasGlassBlur {
		glassFlag = boardSurfGlass
	}
	shadowPad := float32(0)
	if th.ShadowAlpha > 0 {
		shadowPad = 8
	}
	botShade := boardBotShadeScale(th)

	set0Quads := make([][12]float32, 0, len(plan.ScrollCards)+len(plan.Docks)*2+8)
	tintAmt := boardActiveTint(th)
	var liveAdjLightQuads []boardLiveAdjLabel
	for _, card := range plan.ScrollCards {
		if !card.HasSurface {
			continue
		}
		fill := th.CardFill
		if card.Active {
			ac := th.Active
			if card.ActiveColor.A > 0 {
				ac = card.ActiveColor
			}
			fill = lerp(fill, ac, tintAmt)
		}
		alpha := float32(card.GlassAlpha)
		if lb.Editing && card.Dimmed {
			alpha *= 0.55
		}
		if !th.Glass {
			alpha = 1.0
		}
		rc := card.Rect.Add(image.Pt(0, plan.ContentRect.Min.Y))
		set0Quads = append(set0Quads, [12]float32{
			float32(rc.Min.X), float32(rc.Min.Y), float32(rc.Max.X), float32(rc.Max.Y),
			float32(fill.R) / 255, float32(fill.G) / 255, float32(fill.B) / 255, alpha,
			rad, float32(boardSurfScroll | boardSurfSlide | glassFlag), shadowPad, botShade,
		})
		if liveAdj && dashdoc.CardEntityID(card.Raw) == s.dashAdjust.entity {
			if geom, ok := r.boardCardSliderGeom(rc, card, m, th, optsBase); ok {
				set0Quads = appendBoardSliderSet0Quads(set0Quads, geom.trackR, clamp01(s.dashAdjust.value/100.0), geom.accent, th, boardSurfScroll|boardSurfSlide)
				if geom.hasPct {
					liveAdjLightQuads = append(liveAdjLightQuads, boardLiveAdjLabel{
						x: geom.pctX, baseY: geom.pctBaseY - scroll, clip: plan.ContentRect,
						centered: geom.pctCentered, rightAlign: geom.pctRightAlign,
						text: fmt.Sprintf("%d%%", int(math.Round(clamp01(s.dashAdjust.value/100.0)*100))),
					})
				}
			}
		}
	}
	// Pinned dock surfaces + per-card dock surfaces (doScroll=0 so they never move with scrolling!).
	for _, dk := range plan.Docks {
		dkRad := rad
		if dk.Style == "flat" {
			dkRad = 0
		}
		dkTh := th
		dkTh.CardFill = th.DockFill
		dkAlpha := float32(boardCardMinAlpha(blurred, area.Dx(), area.Dy(), dk.Rect, dkTh))
		if !th.Glass {
			dkAlpha = 1.0
		}
		set0Quads = append(set0Quads, [12]float32{
			float32(dk.Rect.Min.X), float32(dk.Rect.Min.Y), float32(dk.Rect.Max.X), float32(dk.Rect.Max.Y),
			float32(th.DockFill.R) / 255, float32(th.DockFill.G) / 255, float32(th.DockFill.B) / 255, dkAlpha,
			dkRad, float32(glassFlag), shadowPad, 1.0,
		})
		for _, card := range dk.Cards {
			if card.HasSurface {
				fill := th.CardFill
				if card.Active {
					ac := th.Active
					if card.ActiveColor.A > 0 {
						ac = card.ActiveColor
					}
					fill = lerp(fill, ac, tintAmt)
				}
				alpha := float32(card.GlassAlpha)
				if !th.Glass {
					alpha = 1.0
				}
				set0Quads = append(set0Quads, [12]float32{
					float32(card.Rect.Min.X), float32(card.Rect.Min.Y), float32(card.Rect.Max.X), float32(card.Rect.Max.Y),
					float32(fill.R) / 255, float32(fill.G) / 255, float32(fill.B) / 255, alpha,
					rad * 0.75, float32(glassFlag), 0, botShade,
				})
			}
			// Always render live slider quads even on flat/single-card docks where card.HasSurface is false!
			if liveAdj && dashdoc.CardEntityID(card.Raw) == s.dashAdjust.entity {
				if geom, ok := r.boardCardSliderGeom(card.Rect, card, m, th, optsBase); ok {
					set0Quads = appendBoardSliderSet0Quads(set0Quads, geom.trackR, clamp01(s.dashAdjust.value/100.0), geom.accent, th, 0)
					if geom.hasPct {
						liveAdjLightQuads = append(liveAdjLightQuads, boardLiveAdjLabel{
							x: geom.pctX, baseY: geom.pctBaseY, clip: dk.Rect,
							centered: geom.pctCentered, rightAlign: geom.pctRightAlign,
							text: fmt.Sprintf("%d%%", int(math.Round(clamp01(s.dashAdjust.value/100.0)*100))),
						})
					}
				}
			}
		}
	}

	// Edit mode zero-repaint breathing drop-target highlight + crisp accent outline in Set 0.
	dragCard, dragPt, dragActive := boardEditDragOverlay()
	if lb.Editing && dragActive && dragCard != nil {
		if tgt, ok := findBoardDropTarget(plan, dragCard, dragPt.X, dragPt.Y, scroll); ok && !tgt.rect.Empty() {
			pulse := float32(0.22 + 0.10*math.Sin(float64(now.UnixMilli()%900)*2*math.Pi/900.0))
			tr := tgt.rect
			radT := float32(m.sc(14))
			bw := max(2, m.sc(3))
			ar, ag, ab := float32(th.Accent.R)/255, float32(th.Accent.G)/255, float32(th.Accent.B)/255
			// Crisp outer accent border ring (drawn behind interior fill via slightly larger quad + inset fill,
			// or 4 thin edge bars on empty slots so drop targets read unmistakably).
			set0Quads = append(set0Quads,
				[12]float32{float32(tr.Min.X), float32(tr.Min.Y), float32(tr.Max.X), float32(tr.Max.Y), ar, ag, ab, pulse, radT, 0, 0, -1.0},
				[12]float32{float32(tr.Min.X), float32(tr.Min.Y), float32(tr.Max.X), float32(tr.Min.Y + bw), ar, ag, ab, 0.90, float32(bw) / 2, 0, 0, -1.0},
				[12]float32{float32(tr.Min.X), float32(tr.Max.Y - bw), float32(tr.Max.X), float32(tr.Max.Y), ar, ag, ab, 0.90, float32(bw) / 2, 0, 0, -1.0},
				[12]float32{float32(tr.Min.X), float32(tr.Min.Y), float32(tr.Min.X + bw), float32(tr.Max.Y), ar, ag, ab, 0.90, float32(bw) / 2, 0, 0, -1.0},
				[12]float32{float32(tr.Max.X - bw), float32(tr.Min.Y), float32(tr.Max.X), float32(tr.Max.Y), ar, ag, ab, 0.90, float32(bw) / 2, 0, 0, -1.0},
			)
		}
	}

	// Tactile tap/drop pulse or instant press highlight: in normal mode render directly in Set 0
	// (0 Mode B CPU paints and 0 canvas_tex uploads across the 180 ms decay). In edit mode, the
	// bottom bar and selection toolbar live in t6 above Set 0 (and outside ContentRect), so route
	// edit-mode pulses to Mode B where they appear cleanly over the toolbar buttons.
	pulseR, pulseRad, pulseCol, pulseAlpha, pulseRem := boardPulseState(now)
	if pulseR.Empty() && s.press.on && !lb.Editing {
		for _, t := range tiles {
			if s.press.at.In(t.r) {
				pulseR, pulseRad, pulseCol, pulseAlpha = t.r, float64(scaleBoardPx(int(th.CornerRad), area, th.UIScale)), th.Text, pressTint
				break
			}
		}
	}
	var modeBPulseR image.Rectangle
	pulseQuadCount := 0
	if !pulseR.Empty() && pulseAlpha > 0.005 {
		if lb.Editing {
			modeBPulseR = pulseR
		} else {
			pr := pulseR
			ctr := image.Pt((pr.Min.X+pr.Max.X)/2, (pr.Min.Y+pr.Max.Y)/2)
			inDock := false
			for _, dk := range plan.Docks {
				if ctr.In(dk.Rect) {
					inDock = true
					break
				}
			}
			if !inDock {
				pr = pr.Intersect(plan.ContentRect)
			}
			if !pr.Empty() {
				set0Quads = append(set0Quads, [12]float32{
					float32(pr.Min.X), float32(pr.Min.Y), float32(pr.Max.X), float32(pr.Max.Y),
					float32(pulseCol.R) / 255, float32(pulseCol.G) / 255, float32(pulseCol.B) / 255, float32(pulseAlpha),
					float32(pulseRad), 0, 0, -1.0,
				})
				pulseQuadCount = 1
			}
		}
	}

	glassOn := float32(0)
	if glassFlag != 0 {
		glassOn = 1
	}
	sheen := float32(boardSheen(th))
	bScale := math.Sqrt(float64(area.Dx()*area.Dy())) / math.Sqrt(1280.0*800.0)
	bScale = min(max(bScale, 0.72), 1.45) * th.UIScale
	var slideDistX, slideDur, slideElapsed float32
	if bs.transLive && bs.transGen == gen && now.Sub(bs.transAt) < boardTransDur {
		slideDistX = bs.transDir * 56
		slideDur = float32(boardTransDur.Seconds())
		slideElapsed = float32(now.Sub(bs.transAt).Seconds())
	}
	slideParam := [4]float32{slideDistX, slideDur, slideElapsed, 0}
	set0Params := [][4]float32{
		{float32(fromScroll), float32(scroll), scrollDur, float32(maxScroll)},
		{float32(plan.ContentRect.Min.Y), float32(plan.ContentRect.Max.Y), glassOn, 0},
		{float32(th.RimLight.R) / 255, float32(th.RimLight.G) / 255, float32(th.RimLight.B) / 255, float32(th.RimLight.A) / 255},
		{float32(th.RimDark.R) / 255, float32(th.RimDark.G) / 255, float32(th.RimDark.B) / 255, float32(th.RimDark.A) / 255},
		{sheen, float32(th.ShadowAlpha), float32(max(1.2, bScale*1.5)), 4.5},
		slideParam,
	}

	// 4. Sync transparent foreground scroll ring (t1, fxSlotStrip) using per-tile entity hashing
	// and exact per-tile vertical clipping so a single HA sensor tick repaints only 1 tile (~4 ms)
	// and never invalidates unrelated tiles or docks!
	styleKey := boardStyleKey(lb, plan, th, bgKey, r.font, r.fontGen, r.textSize, lb.Editing)
	ringH := max(plan.ContentH, plan.ContentRect.Dy())
	prefTileH, maxTex := preferredRingTileH(d.dev)
	tileH, _, _ := ringGeometry(plan.ContentRect.Dy(), ringH, prefTileH, maxTex)
	tileHash := func(tileK int) uint64 {
		cY0 := tileK * tileH
		cY1 := min(cY0+tileH, ringH)
		return hashBoardTileWithAdj(styleKey, plan, states, s.drawn.Version, s.dashAdjust, liveAdj, sel, lb.Editing, now, tileK, cY0, cY1)
	}
	paintTile := func(tileDst *image.RGBA, tileK, cY0, cY1 int) {
		savedDst := r.dst
		r.dst = tileDst
		tileOpts := optsBase
		// tileDst.Rect is in content Y coordinates [cY0..cY1]; setting Scroll=ContentRect.Min.Y
		// aligns item.Rect directly into tileDst, and clipping strictly to [cY0..cY1] skips every
		// card outside this tile band (5x faster single-tile repaints!).
		tileOpts.Scroll = plan.ContentRect.Min.Y
		tileOpts.SkipDocks = true
		tileOpts.NoCull = true
		tileOpts.ClipRect = image.Rect(plan.ContentRect.Min.X, cY0, plan.ContentRect.Max.X, cY1)
		r.renderBoard(lb.Doc, lb.ViewPath, image.Rect(0, 0, r.w, r.h), tileOpts)
		r.dst = savedDst
	}
	snapped, ok := bs.ring.sync(d, gen, fxSlotStrip, fxOwnerBoard, geomKey, 0, r.w, plan.ContentRect.Dy(), ringH, int(fromScroll), scroll, tileHash, paintTile)
	if !ok {
		return 0, false
	}
	if snapped {
		bs.anim.snap(scroll)
		fromScroll, scrollDur, everyMs, untilMs = float64(scroll), 0, 0, 0
		set0Params[0][0], set0Params[0][2] = float32(fromScroll), 0
	}
	ringList := image.Rect(0, plan.ContentRect.Min.Y, r.w, plan.ContentRect.Max.Y)
	ringQuads := bs.ring.tileQuads(ringList, fromScroll, float64(scroll), fxQuadFlagScroll|fxQuadFlagSlide)

	// 5. Pinned dock foregrounds (+ edit chrome/toolbar/bottom bar + pre-painted drag pill in t6,
	// OR live % glyph atlas during card slider drags in t6, OR 60 fps outgoing view transition in t3).
	var set2Prog, set2Reads uint32
	var set2Quads [][12]float32
	var set2Params [][4]float32
	set2TexW, set2TexH := r.w, r.h
	if !lb.Editing && bs.transLive && bs.transGen == gen && now.Sub(bs.transAt) < boardTransDur && d.gpuUI.texOwner[fxSlotFrozen] == fxOwnerFreeze {
		elapsed := float64(now.Sub(bs.transAt)) / float64(boardTransDur)
		t := clamp01(elapsed)
		inv := 1.0 - t
		ease := 1.0 - inv*inv*inv
		alpha := float32(1.0 - ease)
		shiftX := float32(-float64(bs.transDir) * 32.0 * ease)
		set2Prog = fxProgQuadT3
		set2Reads = 1 << fxSlotFrozen
		set2Quads = make([][12]float32, 0, 1+len(plan.Docks))
		set2Quads = append(set2Quads, [12]float32{
			float32(plan.ContentRect.Min.X) + shiftX, float32(plan.ContentRect.Min.Y), float32(plan.ContentRect.Max.X) + shiftX, float32(plan.ContentRect.Max.Y),
			float32(plan.ContentRect.Min.X), float32(plan.ContentRect.Min.Y), float32(plan.ContentRect.Max.X), float32(plan.ContentRect.Max.Y),
			0, alpha, 0, 0,
		})
		for _, dk := range plan.Docks {
			set2Quads = append(set2Quads, [12]float32{
				float32(dk.Rect.Min.X), float32(dk.Rect.Min.Y), float32(dk.Rect.Max.X), float32(dk.Rect.Max.Y),
				float32(dk.Rect.Min.X), float32(dk.Rect.Min.Y), float32(dk.Rect.Max.X), float32(dk.Rect.Max.Y),
				0, 1.0, 0, 0,
			})
		}
		set2Params = [][4]float32{
			{0, 0, 0, 0},
			{0, 0, 0, 0},
			{0, float32(r.h), float32(r.w), float32(r.h)},
		}
		everyMs = fxScrollStepMs
		untilMs = max(untilMs, uint32(boardTransDur.Milliseconds()))
	} else {
		bs.transLive = false
		needRegularAtlas, needCompactAtlas := false, false
		if liveAdj {
			for _, lbl := range liveAdjLightQuads {
				if lbl.rightAlign {
					needCompactAtlas = true
				} else {
					needRegularAtlas = true
				}
			}
		}
		needAdjAtlas := needRegularAtlas || needCompactAtlas
		if len(plan.Docks) > 0 || lb.Editing || needAdjAtlas {
			dockKey := hashBoardDocksKeyWithAdj(styleKey, plan, states, s.drawn.Version, s.dashAdjust, liveAdj, needRegularAtlas, needCompactAtlas, sel, lb.Editing, scroll, dragCard, dragActive, now, r.w, r.h)
			if bs.dockGen != gen || bs.dockKey != dockKey || d.gpuUI.texOwner[fxSlotModal] != fxOwnerBoard {
				var dtop int
				var regAtlas, cmpAtlas *gpuGlyphAtlas
				regAtlasY, cmpAtlasY := 0, 0
				t6W, t6H := r.w, r.h
				dockRect := image.Rectangle{}
				dockOrigin := image.Point{}
				pillW, pillH, pillPad := 0, 0, 0
				if needRegularAtlas {
					vf := r.boardTextFace(optsBase, true, m.fontPx(16))
					regAtlas = buildGPUGlyphAtlas(vf, th.Text, min(r.w, 320), "0123456789%")
				}
				if needCompactAtlas {
					vf := r.boardTextFace(optsBase, true, m.fontPx(14))
					cmpAtlas = buildGPUGlyphAtlas(vf, th.Text, min(r.w, 320), "0123456789%")
				}
				if len(plan.Docks) == 0 && !lb.Editing && (regAtlas != nil || cmpAtlas != nil) {
					t6W, t6H = 0, 0
					if regAtlas != nil {
						regAtlasY = t6H
						t6W = max(t6W, regAtlas.texW)
						t6H += regAtlas.texH
					}
					if cmpAtlas != nil {
						cmpAtlasY = t6H
						t6W = max(t6W, cmpAtlas.texW)
						t6H += cmpAtlas.texH
					}
				} else if lb.Editing {
					t6H = r.h + boardDragPillSlotH
				} else {
					for _, dk := range plan.Docks {
						dockRect = dockRect.Union(dk.Rect)
					}
					dockRect = dockRect.Intersect(area)
					if dockRect.Empty() {
						dockRect = area
					}
					dockOrigin = dockRect.Min
					t6W = dockRect.Dx()
					if regAtlas != nil && regAtlas.texW > t6W {
						t6W = regAtlas.texW
					}
					if cmpAtlas != nil && cmpAtlas.texW > t6W {
						t6W = cmpAtlas.texW
					}
					curY := dockRect.Dy()
					if regAtlas != nil {
						regAtlasY = curY
						curY += regAtlas.texH
					}
					if cmpAtlas != nil {
						cmpAtlasY = curY
						curY += cmpAtlas.texH
					}
					t6H = curY
				}
				err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotModal, fxOwnerBoard, t6W, t6H, image.Rect(0, 0, t6W, t6H), false, true, func(dst *image.RGBA) (int, int, bool) {
					clear(dst.Pix)
					savedDst := r.dst
					if lb.Editing {
						r.dst = dst.SubImage(image.Rect(0, 0, r.w, r.h)).(*image.RGBA)
						dockOpts := optsBase
						dockOpts.OnlyDocks = true
						r.renderBoard(lb.Doc, lb.ViewPath, area, dockOpts)
						dtop = brightestRGBAFast(r.dst)
					} else if len(plan.Docks) > 0 {
						// Paint docks directly into the tight union rect in screen coordinates
						// (avoiding a 4 MB full-screen texture when only a narrow dock bar exists).
						dockDst := &image.RGBA{
							Pix:    dst.Pix[:dockRect.Dy()*dst.Stride],
							Stride: dst.Stride,
							Rect:   dockRect,
						}
						r.dst = dockDst
						dockOpts := optsBase
						dockOpts.OnlyDocks = true
						r.renderBoard(lb.Doc, lb.ViewPath, area, dockOpts)
						dtop = brightestRGBAFast(dockDst)
					}
					if lb.Editing && dragActive && dragCard != nil {
						pillSub := dst.SubImage(image.Rect(0, r.h, r.w, t6H)).(*image.RGBA)
						r.dst = pillSub
						pillW, pillH, pillPad = r.paintBoardDragPill(dragCard, r.h, optsBase, th, m)
					}
					if regAtlas != nil {
						regAtlas.paintInto(dst, regAtlasY)
					}
					if cmpAtlas != nil {
						cmpAtlas.paintInto(dst, cmpAtlasY)
					}
					r.dst = savedDst
					return 0, 0, true
				})
				if err != nil {
					slog.Warn("gpu board: dock foreground upload failed", "err", err)
					return 0, false
				}
				bs.dockGen, bs.dockKey, bs.dockTop = gen, dockKey, dtop
				bs.dockTexW, bs.dockTexH, bs.dockOrigin = t6W, t6H, dockOrigin
				bs.dockAtlas, bs.dockAtlasY = regAtlas, regAtlasY
				bs.dockCompactAtlas, bs.dockCompactAtlasY = cmpAtlas, cmpAtlasY
				bs.dragPillW, bs.dragPillH, bs.dragPillPad = pillW, pillH, pillPad
			}
			set2Prog = fxProgQuadT6
			set2Reads = 1 << fxSlotModal
			set2TexW, set2TexH = bs.dockTexW, bs.dockTexH
			if lb.Editing {
				// Edit mode overlays (bottom bar, floating toolbar) + zero-repaint moving drag pill!
				set2Quads = append(set2Quads, [12]float32{
					0, 0, float32(r.w), float32(r.h),
					0, 0, float32(r.w), float32(r.h),
					0, 1.0, 0, 0,
				})
				if dragActive && dragCard != nil && bs.dragPillW > 0 && bs.dragPillH > 0 {
					lift := boardDragLiftProgress(now)
					scale := 0.88 + 0.16*lift
					srcW := bs.dragPillW + 2*bs.dragPillPad
					srcH := bs.dragPillH + 2*bs.dragPillPad
					dstW := float64(srcW) * scale
					dstH := float64(srcH) * scale
					dx0 := float32(float64(dragPt.X) - dstW/2)
					dy0 := float32(float64(dragPt.Y) - dstH/2)
					dx1 := dx0 + float32(dstW)
					dy1 := dy0 + float32(dstH)
					set2Quads = append(set2Quads, [12]float32{
						dx0, dy0, dx1, dy1,
						0, float32(r.h), float32(srcW), float32(r.h + srcH),
						0, 1.0, 0, 0,
					})
				}
			} else {
				ox, oy := bs.dockOrigin.X, bs.dockOrigin.Y
				for _, dk := range plan.Docks {
					dr := dk.Rect.Intersect(area)
					if dr.Empty() {
						continue
					}
					set2Quads = append(set2Quads, [12]float32{
						float32(dr.Min.X), float32(dr.Min.Y), float32(dr.Max.X), float32(dr.Max.Y),
						float32(dr.Min.X - ox), float32(dr.Min.Y - oy), float32(dr.Max.X - ox), float32(dr.Max.Y - oy),
						0, 1.0, 0, 0,
					})
				}
				if needAdjAtlas {
					for _, lbl := range liveAdjLightQuads {
						switch {
						case lbl.rightAlign:
							if bs.dockCompactAtlas != nil {
								set2Quads = bs.dockCompactAtlas.emitRightAlignedQuads(lbl.text, lbl.x, lbl.baseY, bs.dockCompactAtlasY, lbl.clip, 1.0, set2Quads)
							}
						case lbl.centered:
							if bs.dockAtlas != nil {
								set2Quads = bs.dockAtlas.emitCenteredQuads(lbl.text, lbl.x, lbl.baseY, bs.dockAtlasY, lbl.clip, 1.0, set2Quads)
							}
						default:
							if bs.dockAtlas != nil {
								set2Quads = bs.dockAtlas.emitQuads(lbl.text, lbl.x, lbl.baseY, bs.dockAtlasY, lbl.clip, 1.0, set2Quads)
							}
						}
					}
				}
			}
			set2Params = [][4]float32{
				{0, 0, 0, 0},
				{0, 0, 0, 0},
				{0, float32(r.h), float32(max(set2TexW, 1)), float32(max(set2TexH, 1))},
			}
		} else {
			bs.dockTop = 0
		}
	}

	snapSrc := "board"
	if bs.transLive || lb.Editing || liveAdj {
		snapSrc = ""
	}
	toastMsg, toastRem := boardEditToastRemaining(now)
	extraModeB := dashExtraModeB{
		handle:           !s.dashHide,
		pressRect:        modeBPulseR,
		pressCol:         pulseCol,
		pressRad:         pulseRad,
		pressAlpha:       pulseAlpha,
		boardUnreachable: lb.Unreachable,
		boardToast:       toastMsg,
		boardEditing:     lb.Editing,
		boardUIScale:     th.UIScale,
		boardTextScale:   th.TextScale,
	}
	layerFrame := gpuLayerFrame{
		baseMode:             fxBaseModeT0,
		baseReads:            1 << fxSlotPage,
		dim0:                 1,
		dim1:                 1,
		list:                 plan.ContentRect,
		fromScroll:           fromScroll,
		toScroll:             scroll,
		scrollDur:            scrollDur,
		maxScroll:            maxScroll,
		slideDistX:           slideDistX,
		slideDur:             slideDur,
		slideElapsed:         slideElapsed,
		set0Prog:             fxProgBoardSurface,
		set0Reads:            surfReads,
		set0Params:           set0Params,
		set0Quads:            set0Quads,
		set1Prog:             fxProgQuadT1,
		set1Reads:            1 << fxSlotStrip,
		set1TexW:             bs.ring.texW,
		set1TexH:             bs.ring.texH,
		set1Quads:            ringQuads,
		set2Prog:             set2Prog,
		set2Reads:            set2Reads,
		set2TexW:             set2TexW,
		set2TexH:             set2TexH,
		set2Params:           set2Params,
		set2Quads:            set2Quads,
		everyMs:              everyMs,
		untilMs:              untilMs,
		baseTop:              max(bs.bgTop, max(bs.ring.top, bs.dockTop)),
		portalPill:           image.Rectangle{},
		clearAlerts:          true,
		forceHeader:          s.headerShown(),
		extraModeB:           extraModeB,
		snapshotSource:       snapSrc,
		snapshotDropSet0Tail: pulseQuadCount,
		animTarget:           animTargetDash,
	}
	if popupRefresh {
		snap := layerFrame
		snap.fromScroll = float64(layerFrame.toScroll)
		snap.scrollDur = 0
		snap.slideDistX = 0
		snap.slideDur = 0
		snap.slideElapsed = 0
		snap.dim0 = 1
		snap.dim1 = 1
		snap.dimDur = 0
		snap.set0Params = append([][4]float32(nil), layerFrame.set0Params...)
		keepSet0 := len(layerFrame.set0Quads) - pulseQuadCount
		if keepSet0 > 0 {
			snap.set0Quads = append([][12]float32(nil), layerFrame.set0Quads[:keepSet0]...)
		} else {
			snap.set0Quads = nil
		}
		snap.set1Quads = append([][12]float32(nil), layerFrame.set1Quads...)
		snap.set2Params = append([][4]float32(nil), layerFrame.set2Params...)
		snap.set2Quads = append([][12]float32(nil), layerFrame.set2Quads...)
		d.gpuUI.lastLiveSeq++
		d.gpuUI.lastLive = gpuLastLiveFrame{
			valid:  true,
			seq:    d.gpuUI.lastLiveSeq,
			gen:    gen,
			source: "board",
			frame:  snap,
		}
		if next, ok := d.tryGPUBoardPopup(s, gen, lb, area, th, bg, blurred, useGPUBlur, states, now); ok {
			return next, true
		}
		if boardPopupVisible(now) {
			return 0, false
		}
		d.gpuUI.resetBoardPopupCache(d.dev)
	}
	nextCap, ok := d.presentGPULayerFrame(s, gen, layerFrame)
	if !ok {
		return 0, false
	}

	r.setDash(tiles, plan.ContentH+(r.h-plan.ContentRect.Dy()))
	r.setBoardPlan(plan)

	// Smart idle sleep: sleep until the next minute boundary when nothing is animating and no
	// clock card shows seconds (entity/touch/media changes still wake immediately via d.wake()),
	// cutting idle GPU flips and fbdev copies by 60x!
	hasSec := boardPlanHasSeconds(plan)
	var next time.Duration
	switch {
	case scrollDur > 0 || bs.transLive || pulseRem > 0 || boardAnyLevelAnimating(now) || (lb.Editing && dragActive) || liveAdj:
		next = 16 * time.Millisecond
	case hasSec || len(nowPlayingTimers(s)) > 0:
		next = now.Truncate(time.Second).Add(time.Second).Sub(now)
		if next < 50*time.Millisecond {
			next = 50 * time.Millisecond
		}
	default:
		next = now.Truncate(time.Minute).Add(time.Minute).Sub(now)
		if next < 50*time.Millisecond {
			next = 50 * time.Millisecond
		}
		if next > time.Minute {
			next = time.Minute
		}
	}
	if s.press.on && next > 500*time.Millisecond {
		next = 500 * time.Millisecond
	}
	if toastRem > 0 && toastRem < next {
		next = toastRem
	}
	if optRem := boardOptimisticLevelRemaining(now); optRem > 0 && optRem < next {
		next = optRem
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	return next, true
}

// tryGPUBoardPopup composites the Local Dashboard More-Info popup on GPU:
//   - Base: 1/4-res Kawase-blurred frozen board (t8, or frozen t3) dimmed smoothly by (1 - dimA).
//   - Set 0: fxProgBoardSurface drawing the frosted Glass modal card (eliminating ~445 ms CPU drawBoardSurface!).
//   - Set 1: fxProgQuadT4 drawing the panel-sized transparent popup foreground + embedded GPU glyph
//     atlas for live numeric slider readouts (zero t4 repaints during 60 fps slider drags!).
//   - Set 2: fxProgQuadSDF drawing live capsule fills and circular gradient thumbs at 60 fps!
//   - Set 3: Mode B overlays (edge handle, HA unreachable pill, header/timers/privacy).
func (d *Display) tryGPUBoardPopup(s scene, gen uint64, lb *dashboard.LocalBoard, area image.Rectangle, th boardTheme, bg, blurred *image.RGBA, useGPUBlur bool, states map[string]boards.EntityRecord, now time.Time) (time.Duration, bool) {
	r := d.r
	m := newBoardMetrics(area, th)
	opts := boardRenderOpts{
		Now:           now,
		States:        states,
		Unreachable:   lb.Unreachable,
		GPUSliderLive: true,
	}
	info, ok := r.computeBoardPopupLayout(area, th, m, opts)
	if !ok || info.panel.Empty() {
		return 0, false
	}

	snapKey, ok := d.snapshotLivePageToT3(gen, "board")
	if !ok {
		return 0, false
	}

	// Pin frozen backdrop (t3), Kawase blur targets (t7/t8), and Glass blur (t9) across t4 upload.
	defer d.gpuUI.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB) | (1 << fxSlotAux))()

	baseProg := fxProgBaseT3
	if !d.gpuUI.ensureSpecializedBaseV2(d.dev) {
		baseProg = fxProgLayerBase
	}
	baseMode := fxBaseModeT3
	baseReads := uint32(1 << fxSlotFrozen)
	if d.gpuUI.prepareKawaseBlur(d.dev, "bpop|"+snapKey, 4.0, 1<<fxSlotFrozen, r.w, r.h, 1.0) {
		baseProg = fxProgBlurBase
		baseReads = 1 << fxSlotBlurB
	}
	if (baseReads&(1<<fxSlotBlurB)) != 0 && d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		return 0, false
	}
	if (baseReads&(1<<fxSlotFrozen)) != 0 && d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return 0, false
	}

	bs := &d.gpuUI.board
	// Ensure t9 holds blurred wallpaper for the Glass modal card surface.
	surfReads := uint32(0)
	glassFlag := uint32(0)
	if th.Glass {
		bgKey := th.backdropKey(r.w, r.h)
		if bs.blurGen != gen || bs.blurKey != bgKey || d.gpuUI.texOwner[fxSlotAux] != fxOwnerBoard {
			if useGPUBlur && d.gpuUI.texOwner[fxSlotPage] == fxOwnerBoard && bs.bgGen == gen && bs.bgKey == bgKey &&
				d.gpuUI.prepareKawaseBlurToSlot(d.dev, fxSlotAux, fxOwnerBoard, 1.0, 1<<fxSlotPage, r.w, r.h, 1.0) {
				bs.blurGen, bs.blurKey = gen, bgKey
			} else {
				_, cpuBlurred := getBoardBackdrop(area.Dx(), area.Dy(), th)
				if cpuBlurred != nil {
					bw, bh := cpuBlurred.Rect.Dx(), cpuBlurred.Rect.Dy()
					err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotAux, fxOwnerBoard, bw, bh, cpuBlurred.Rect, true, true, func(dst *image.RGBA) (int, int, bool) {
						draw.Draw(dst, dst.Rect, cpuBlurred, image.Point{}, draw.Src)
						return 0, 0, true
					})
					if err != nil {
						return 0, false
					}
					bs.blurGen, bs.blurKey = gen, bgKey
				}
			}
		}
		if bs.blurGen == gen && bs.blurKey == bgKey && d.gpuUI.texOwner[fxSlotAux] == fxOwnerBoard {
			surfReads = 1 << fxSlotAux
			glassFlag = boardSurfGlass
		}
	}

	// Cache the settled transparent popup foreground + compact glyph atlas in t4.
	// Slider drag/optimistic values are excluded from popKey so dragging runs at 60 fps with ZERO t4 repaints!
	popKey := boardPopupFGKey(info, th, r.font, r.fontGen, r.textSize)
	pw, ph := info.panel.Dx(), info.panel.Dy()
	if bs.popGen != gen || bs.popKey != popKey || bs.popPanel != info.panel || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerBoard {
		var ptop int
		var zones []popupZone
		var sliders []popupSliderSpec
		valFace := r.boardTextFace(opts, false, m.fontPx(14))
		atlas := buildGPUGlyphAtlas(valFace, th.Text, pw, gpuGlyphDigitsCharset)
		atlasH := 0
		if atlas != nil {
			atlasH = atlas.texH
		}
		t4H := ph + atlasH
		dstRect := image.Rect(info.panel.Min.X, info.panel.Min.Y, info.panel.Max.X, info.panel.Min.Y+t4H)
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerBoard, pw, t4H, dstRect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			savedDst := r.dst
			r.dst = dst.SubImage(info.panel).(*image.RGBA)
			paintOpts := opts
			paintOpts.PopupSliders = &sliders
			zones = r.drawBoardPopupForeground(info.panel, info, th, m, paintOpts)
			ptop = brightestRGBAFast(r.dst)
			if atlas != nil && len(sliders) > 0 {
				atlas.paintInto(dst, ph)
			}
			r.dst = savedDst
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu board: popup foreground upload failed", "err", err)
			return 0, false
		}
		bs.popGen, bs.popKey, bs.popTop, bs.popTexH = gen, popKey, ptop, t4H
		bs.popAtlas, bs.popAtlasY = atlas, ph
		bs.popSliders, bs.popZones, bs.popPanel = sliders, zones, info.panel
	}

	// Shift cached settled zones by live slideY so taps hit exact on-screen positions mid-animation.
	livePanel := info.panel.Add(image.Pt(0, info.slideY))
	liveZones := make([]popupZone, len(bs.popZones))
	for i, z := range bs.popZones {
		z.r = z.r.Add(image.Pt(0, info.slideY))
		liveZones[i] = z
	}
	boardPopupPublishState(livePanel, liveZones, info.maxScr, info.scr)

	// Set 0: GPU Glass modal card surface (eliminates 445 ms CPU drawBoardSurface!).
	popTh := info.popTh
	botShade := boardBotShadeScale(popTh)
	sheen := float32(boardSheen(popTh))
	bScale := math.Sqrt(float64(area.Dx()*area.Dy())) / math.Sqrt(1280.0*800.0)
	bScale = min(max(bScale, 0.72), 1.45) * popTh.UIScale
	glassOn := float32(0)
	if glassFlag != 0 {
		glassOn = 1
	}
	set0Quads := [][12]float32{{
		float32(livePanel.Min.X), float32(livePanel.Min.Y), float32(livePanel.Max.X), float32(livePanel.Max.Y),
		float32(popTh.CardFill.R) / 255, float32(popTh.CardFill.G) / 255, float32(popTh.CardFill.B) / 255, float32(0.94 * info.p),
		float32(info.rad), float32(glassFlag), 8, botShade,
	}}
	set0Params := [][4]float32{
		{0, 0, 0, 0},
		{0, float32(r.h), glassOn, 0},
		{float32(popTh.RimLight.R) / 255, float32(popTh.RimLight.G) / 255, float32(popTh.RimLight.B) / 255, float32(popTh.RimLight.A) / 255},
		{float32(popTh.RimDark.R) / 255, float32(popTh.RimDark.G) / 255, float32(popTh.RimDark.B) / 255, float32(popTh.RimDark.A) / 255},
		{sheen, float32(popTh.ShadowAlpha), float32(max(1.2, bScale*1.5)), 4.5},
		{0, 0, 0, 0},
	}

	// Set 1: cached transparent popup foreground shifted vertically by slideY + live numeric glyph quads!
	t4H := max(bs.popTexH, ph)
	set1Quads := make([][12]float32, 0, 1+len(bs.popSliders)*6)
	set1Quads = append(set1Quads, [12]float32{
		float32(livePanel.Min.X), float32(livePanel.Min.Y), float32(livePanel.Max.X), float32(livePanel.Max.Y),
		0, 0, float32(pw), float32(ph),
		0, float32(info.p), 0, 0,
	})
	set1Params := [][4]float32{
		{0, 0, 0, 0},
		{0, 0, 0, 0},
		{0, float32(r.h), float32(pw), float32(t4H)},
	}

	// Set 2: live 60 fps SDF slider fills & circular gradient thumbs, clipped strictly to liveBodyClip!
	liveBodyClip := image.Rect(livePanel.Min.X+info.pad, livePanel.Min.Y+info.pad+info.hdrH+info.divGap, livePanel.Max.X-info.pad, livePanel.Max.Y-info.pad)
	var sdfQuads [][12]float32
	for _, sp := range bs.popSliders {
		frac := sp.frac
		liveVal := sp.minV + frac*(sp.maxV-sp.minV)
		if info.dragging && info.dragKind == sp.kind {
			liveVal = info.dragVal
			frac = clamp01((liveVal - sp.minV) / max(1e-6, sp.maxV-sp.minV))
		} else if info.optActive && info.optKind == sp.kind {
			liveVal = info.optVal
			frac = clamp01((liveVal - sp.minV) / max(1e-6, sp.maxV-sp.minV))
		}
		// Emit live numeric value text via embedded glyph atlas in Set 1 (t4).
		if sp.valUnit != "" && bs.popAtlas != nil {
			var txt string
			switch sp.valUnit {
			case "%":
				if sp.maxV <= 1.01 {
					txt = fmt.Sprintf("%d%%", int(math.Round(clamp01(liveVal)*100)))
				} else {
					txt = fmt.Sprintf("%d%%", int(math.Round(liveVal)))
				}
			case "K":
				txt = fmt.Sprintf("%dK", int(math.Round(liveVal)))
			}
			set1Quads = bs.popAtlas.emitRightAlignedQuads(txt, sp.valRightX, sp.valBaseY+info.slideY, bs.popAtlasY, liveBodyClip, float32(info.p), set1Quads)
		}
		barR := sp.barR.Add(image.Pt(0, info.slideY))
		if !barR.Overlaps(liveBodyClip) {
			continue
		}
		if sp.isGradient {
			w := barR.Dx()
			kx := barR.Min.X + int(math.Round(clamp01(frac)*float64(max(1, w-barR.Dy())))) + barR.Dy()/2
			kr := max(6, barR.Dy()/2-3)
			thumb := image.Rect(kx-kr, barR.Min.Y+barR.Dy()/2-kr, kx+kr, barR.Min.Y+barR.Dy()/2+kr)
			if thumb.Overlaps(liveBodyClip) {
				// Use fxSDFFlagClipY so partially scrolled thumbs clip cleanly in the shader instead of vanishing!
				ring := thumb.Inset(-2)
				sdfQuads = append(sdfQuads,
					sdfRectItem(ring, color.RGBA{0, 0, 0, 255}, float32(0.62*info.p), float32(kr+2), fxSDFFlagClipY),
					sdfRectItem(thumb, color.RGBA{255, 255, 255, 255}, float32(0.95*info.p), float32(kr), fxSDFFlagClipY),
				)
			}
		} else {
			fw := int(math.Round(float64(barR.Dx()) * clamp01(frac)))
			if fw > 2 {
				// Keep the original unclipped capsule rect & radius and clip Y in fxQuadSDFShader so a
				// partially scrolled bar never distorts into a thin pill!
				fill := image.Rect(barR.Min.X, barR.Min.Y, barR.Min.X+fw, barR.Max.Y)
				radF := float32(barR.Dy()) / 2
				if fw < barR.Dy() {
					radF = float32(fw) / 2
				}
				sdfQuads = append(sdfQuads, sdfRectItem(fill, sp.fillCol, float32(0.88*info.p), radF, fxSDFFlagClipY))
			}
		}
	}

	dimK := float32(clamp01(1.0 - info.dimA))
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseProg:     baseProg,
		baseMode:     baseMode,
		baseReads:    baseReads,
		dim0:         dimK,
		dim1:         dimK,
		list:         liveBodyClip,
		set0Prog:     fxProgBoardSurface,
		set0Reads:    surfReads,
		set0Params:   set0Params,
		set0Quads:    set0Quads,
		set1Prog:     fxProgQuadT4,
		set1Reads:    1 << fxSlotDrawer,
		set1TexW:     pw,
		set1TexH:     t4H,
		set1Params:   set1Params,
		set1Quads:    set1Quads,
		sdfQuads:     sdfQuads,
		baseTop:      max(d.gpuUI.freeze.top, bs.popTop),
		portalPill:   image.Rectangle{},
		clearAlerts:  true,
		forceHeader:  s.headerShown(),
		preserveLive: true,
		extraModeB: dashExtraModeB{
			handle:           !s.dashHide,
			boardUnreachable: lb.Unreachable,
			boardUIScale:     th.UIScale,
			boardTextScale:   th.TextScale,
		},
	})
	if !ok {
		return 0, false
	}

	next := 500 * time.Millisecond
	if boardPopupAnimating(now) || info.dragging {
		next = 16 * time.Millisecond
	} else if info.optActive {
		if rem := info.optUntil.Sub(now); rem > 0 && rem < next {
			next = rem
		}
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	return next, true
}

func boardPopupFGKey(info boardPopupLayoutInfo, th boardTheme, fontName string, fontGen uint64, textSize int) string {
	h := newFNV64()
	h.str(info.entity)
	h.str(info.name)
	h.str(info.dom)
	h.u64(uint64(info.panel.Dx()))
	h.u64(uint64(info.panel.Dy()))
	h.u64(uint64(info.scr))
	// Note: dragging/dragVal and optActive/optVal are intentionally excluded because GPU Set 2
	// (fxProgQuadSDF) + Set 1 glyph atlas render live slider fills/thumbs/numbers at 60 fps with
	// zero CPU t4 repaints!
	h.str(info.optTempKey)
	h.str(th.SkinID)
	h.bool(th.Dark)
	h.str(th.paletteSig())
	h.u64(math.Float64bits(th.UIScale))
	h.u64(math.Float64bits(th.TextScale))
	h.str(fontName)
	h.u64(fontGen)
	h.u64(uint64(textSize))
	h.str(screenLang())
	hashBoardEntityRecord(&h, info.rec)
	if info.dom == "sensor" {
		hashBoardHistory(&h, boards.Get().History(info.entity))
	} else if info.dom == "weather" {
		hashBoardForecast(&h, boards.Get().Forecast(info.entity))
	}
	return fmt.Sprintf("bpop|%x", h.h)
}

func hashBoardHistory(h *fnv64, pts []boards.HistoryPoint) {
	h.u64(uint64(len(pts)))
	if len(pts) == 0 {
		return
	}
	mn, mx := pts[0].Value, pts[0].Value
	for _, pt := range pts {
		if pt.Value < mn {
			mn = pt.Value
		}
		if pt.Value > mx {
			mx = pt.Value
		}
	}
	h.u64(math.Float64bits(pts[0].Value))
	h.u64(math.Float64bits(pts[len(pts)/2].Value))
	h.u64(math.Float64bits(pts[len(pts)-1].Value))
	h.u64(uint64(pts[len(pts)-1].At.Unix()))
	h.u64(math.Float64bits(mn))
	h.u64(math.Float64bits(mx))
}

func hashBoardForecast(h *fnv64, fc []hass.Day) {
	h.u64(uint64(len(fc)))
	for _, day := range fc {
		h.u64(uint64(day.When.Unix()))
		h.str(day.Condition)
		h.u64(math.Float64bits(day.High))
		h.u64(math.Float64bits(day.Low))
		h.u64(uint64(day.Rain))
	}
}

func boardPlanHasSeconds(plan *boardPlan) bool {
	if plan == nil {
		return false
	}
	check := func(c boardCardItem) bool {
		if c.Type == "clock" {
			ss, _ := c.Raw["show_seconds"].(bool)
			return ss
		}
		return false
	}
	for _, c := range plan.ScrollCards {
		if check(c) {
			return true
		}
	}
	for _, dk := range plan.Docks {
		for _, c := range dk.Cards {
			if check(c) {
				return true
			}
		}
	}
	return false
}

func boardStyleKey(lb *dashboard.LocalBoard, plan *boardPlan, th boardTheme, bgKey, fontName string, fontGen uint64, textSize int, editing bool) string {
	return fmt.Sprintf("%s|%s|%s|%.2f|%.2f|%s|%s:%d:%d|%s|%t",
		lb.Doc.ID(), lb.Doc.Rev(), bgKey, th.UIScale, th.TextScale, plan.ViewPath, fontName, fontGen, textSize, screenLang(), editing)
}

func hashBoardEntityRecord(h *fnv64, rec boards.EntityRecord) {
	h.str(rec.EntityID)
	h.str(rec.State)
	h.bool(rec.Confirmed)
	h.u64(uint64(rec.LastChanged.UnixNano()))
	if len(rec.Attributes) > 0 {
		if raw, err := json.Marshal(rec.Attributes); err == nil {
			h.str(string(raw))
		}
	}
}

func boardCardEntityIDs(c boardCardItem) []string {
	var out []string
	add := func(s string) {
		if s != "" {
			out = append(out, s)
		}
	}
	// Use dashdoc.CardEntityID so direct-only LAN devices (virtual direct.* IDs) are always hashed.
	add(dashdoc.CardEntityID(c.Raw))
	add(strAny(c.Raw, "temperature_sensor"))
	add(strAny(c.Raw, "temperature_entity"))
	add(strAny(c.Raw, "humidity_sensor"))
	add(strAny(c.Raw, "humidity_entity"))
	if rawList, ok := c.Raw["entities"].([]any); ok {
		for _, it := range rawList {
			switch tv := it.(type) {
			case string:
				add(tv)
			case map[string]any:
				add(dashdoc.CardEntityID(tv))
			}
		}
	}
	return out
}

func hashBoardCardInto(h *fnv64, c boardCardItem, states map[string]boards.EntityRecord, ver uint64, adj dashAdjusting, liveAdj bool, now time.Time) {
	h.str(c.ID)
	h.str(c.Type)
	// Hash card geometry so conditional card shifts at constant ContentH always repaint affected tiles.
	h.u64(uint64(c.Rect.Min.X))
	h.u64(uint64(c.Rect.Min.Y))
	h.u64(uint64(c.Rect.Max.X))
	h.u64(uint64(c.Rect.Max.Y))
	h.bool(c.Active)
	h.bool(c.Dimmed)
	h.rgba(c.ActiveColor)
	eids := boardCardEntityIDs(c)
	for _, eid := range eids {
		if rec, ok := states[eid]; ok {
			hashBoardEntityRecord(h, rec)
		} else {
			h.str(eid)
			h.byte(0)
		}
		if adj.entity == eid {
			h.byte(1)
			if liveAdj && boardCardHasCapsuleSlider(c) {
				// GPU Set 0 + Set 2 glyph atlas render the live bar & % at 60 fps with zero tile repaints!
				h.byte(0xaa)
			} else {
				h.u64(math.Float64bits(math.Round(adj.value*10) / 10))
			}
		}
		if optV, ok := boardOptimisticLevelFor(eid, now); ok {
			h.byte(2)
			h.u64(math.Float64bits(math.Round(optV*100) / 100))
		}
	}
	switch c.Type {
	case "clock":
		if ss, _ := c.Raw["show_seconds"].(bool); ss {
			h.str(now.Format("20060102150405"))
		} else {
			h.str(now.Format("200601021504"))
		}
	case "clock-weather":
		h.str(now.Format("200601021504"))
		if len(eids) > 0 {
			hashBoardForecast(h, boards.Get().Forecast(eids[0]))
		}
	case "sensor", "mini-graph":
		if len(eids) > 0 {
			hashBoardHistory(h, boards.Get().History(eids[0]))
		}
	case "mini-media-player":
		if strAny(c.Raw, "entity") == "" {
			t, a, _ := media.Get().Track()
			pl, pa := media.Get().Playing()
			h.str(t)
			h.str(a)
			h.bool(pl)
			h.bool(pa)
		}
	case "template", "markdown":
		// Templates may reference arbitrary entities; fall back to global version for this tile only.
		h.u64(ver)
	}
}

// hashBoardTile hashes ONLY the cards intersecting [cY0, cY1] so an unrelated Home Assistant
// sensor tick leaves all other ring tiles untouched (0 ms repaint, 0 bytes uploaded).
func hashBoardTile(styleKey string, plan *boardPlan, states map[string]boards.EntityRecord, ver uint64, adj dashAdjusting, sel dashdoc.Selection, editing bool, now time.Time, tileK, cY0, cY1 int) uint64 {
	return hashBoardTileWithAdj(styleKey, plan, states, ver, adj, false, sel, editing, now, tileK, cY0, cY1)
}

func hashBoardTileWithAdj(styleKey string, plan *boardPlan, states map[string]boards.EntityRecord, ver uint64, adj dashAdjusting, liveAdj bool, sel dashdoc.Selection, editing bool, now time.Time, tileK, cY0, cY1 int) uint64 {
	h := newFNV64()
	h.str(styleKey)
	h.u64(uint64(tileK))
	for _, c := range plan.ScrollCards {
		if c.Rect.Max.Y <= cY0-4 || c.Rect.Min.Y >= cY1+4 {
			continue
		}
		hashBoardCardInto(&h, c, states, ver, adj, liveAdj, now)
		if editing && sel.Kind == "card" && sel.ID == c.ID {
			h.byte(9)
		}
	}
	if editing && sel.Kind == "section" {
		h.str("sel-sec")
		h.u64(uint64(sel.Section))
		h.str(sel.View)
	}
	if h.h == 0 {
		return 1
	}
	return h.h
}

func hashBoardDocksKey(styleKey string, plan *boardPlan, states map[string]boards.EntityRecord, ver uint64, adj dashAdjusting, sel dashdoc.Selection, editing bool, scroll int, dragCard *dashdoc.CardRect, _ image.Point, dragActive bool, now time.Time, w, hgt int) string {
	return hashBoardDocksKeyWithAdj(styleKey, plan, states, ver, adj, false, false, false, sel, editing, scroll, dragCard, dragActive, now, w, hgt)
}

func hashBoardDocksKeyWithAdj(styleKey string, plan *boardPlan, states map[string]boards.EntityRecord, ver uint64, adj dashAdjusting, liveAdj, needAdjAtlas, compactAdj bool, sel dashdoc.Selection, editing bool, scroll int, dragCard *dashdoc.CardRect, dragActive bool, now time.Time, w, hgt int) string {
	h := newFNV64()
	h.str("dock")
	h.str(styleKey)
	h.u64(uint64(w))
	h.u64(uint64(hgt))
	h.bool(needAdjAtlas)
	h.bool(compactAdj)
	for _, dk := range plan.Docks {
		h.str(dk.ID)
		h.str(dk.Edge)
		h.str(dk.Style)
		h.u64(uint64(dk.Rect.Min.X))
		h.u64(uint64(dk.Rect.Min.Y))
		h.u64(uint64(dk.Rect.Max.X))
		h.u64(uint64(dk.Rect.Max.Y))
		for _, c := range dk.Cards {
			hashBoardCardInto(&h, c, states, ver, adj, liveAdj, now)
		}
	}
	if editing {
		h.str(sel.Kind)
		h.str(sel.ID)
		h.str(sel.View)
		h.u64(uint64(sel.Section))
		h.u64(uint64(sel.Dock))
		h.u64(uint64(scroll))
		h.bool(dragActive)
		// dragPt and animation phase are intentionally excluded: the pre-painted drag pill is
		// translated/scaled live in GPU Set 2 and the breathing drop glow is in Set 0!
		if dragActive && dragCard != nil {
			h.str(dragCard.ID)
			h.str(dragCard.Type)
		}
	}
	return fmt.Sprintf("dk|%x", h.h)
}

type boardLiveAdjLabel struct {
	x          int
	baseY      int
	clip       image.Rectangle
	centered   bool
	rightAlign bool
	text       string
}

type boardCardSliderGeometry struct {
	trackR        image.Rectangle
	accent        color.RGBA
	hasPct        bool
	pctX          int
	pctBaseY      int
	pctCentered   bool
	pctRightAlign bool
}

func boardPlanHasSliderCard(plan *boardPlan, entity string) bool {
	if plan == nil || entity == "" {
		return false
	}
	for _, c := range plan.ScrollCards {
		if dashdoc.CardEntityID(c.Raw) == entity && boardCardHasCapsuleSlider(c) {
			return true
		}
	}
	for _, dk := range plan.Docks {
		for _, c := range dk.Cards {
			if dashdoc.CardEntityID(c.Raw) == entity && boardCardHasCapsuleSlider(c) {
				return true
			}
		}
	}
	return false
}

func (r *paint) boardCardSliderGeom(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) (boardCardSliderGeometry, bool) {
	accent := item.ActiveColor
	if accent.A == 0 {
		accent = th.Active
	}
	if item.Type == "light" {
		if b.Dy() < m.sc(104) {
			// Compact dock light card geometry matching drawBoardLight.
			pad := m.sc(6)
			trackH := min(m.sc(12), max(m.sc(8), b.Dy()/5))
			trackR := image.Rect(b.Min.X+pad, b.Max.Y-pad-trackH, b.Max.X-pad, b.Max.Y-pad)
			headArea := image.Rect(b.Min.X+pad, b.Min.Y+pad, b.Max.X-pad, max(b.Min.Y+pad+m.sc(20), trackR.Min.Y-m.sc(4)))
			valFace := r.boardTextFace(opts, true, m.fontPx(14))
			hasPct, pctBaseY := false, 0
			if valFace != nil {
				pctBaseY = textBaselineCenter(valFace, headArea.Min.Y, headArea.Max.Y)
				hasPct = true
			}
			return boardCardSliderGeometry{trackR: trackR, accent: accent, hasPct: hasPct, pctX: headArea.Max.X, pctBaseY: pctBaseY, pctRightAlign: true}, true
		}
		pad := m.sc(16)
		if b.Dx() < m.sc(230) {
			pad = m.sc(12)
		}
		rowH := min(m.touchMin(), max(m.sc(34), b.Dy()/2-pad))
		sliderRow := image.Rect(b.Min.X+pad, b.Max.Y-pad-rowH, b.Max.X-pad, b.Max.Y-pad)
		trackH := min(m.sc(24), sliderRow.Dy())
		ty := sliderRow.Min.Y + (sliderRow.Dy()-trackH)/2
		trackR := image.Rect(sliderRow.Min.X, ty, sliderRow.Max.X, ty+trackH)

		// Compute exact percentage text baseline matching drawBoardLight.
		headArea := image.Rect(b.Min.X+pad, b.Min.Y+pad, b.Max.X-pad, max(b.Min.Y+pad+m.sc(44), sliderRow.Min.Y-m.sc(8)))
		badgeSz := min(m.sc(46), headArea.Dy())
		if b.Dx() < m.sc(230) {
			badgeSz = min(m.sc(38), headArea.Dy())
		}
		tx := headArea.Min.X + badgeSz + m.sc(10)
		tw := max(20, headArea.Max.X-tx)
		ent := dashdoc.CardEntityID(item.Raw)
		name := boardEntityName(item.Raw, ent, opts.States)
		nameFace := r.boardTextFace(opts, true, m.fontPx(18))
		valFace := r.boardTextFace(opts, true, m.fontPx(16))
		hasPct, pctBaseY := false, 0
		if nameFace != nil && valFace != nil {
			lines := r.wrapLines(nameFace, name, tw)
			if len(lines) > 2 {
				lines = lines[:2]
			}
			lineH := max(m.sc(20), nameFace.Metrics().Height.Ceil())
			valH := max(m.sc(18), valFace.Metrics().Height.Ceil())
			totH := len(lines)*lineH + valH + m.sc(2)
			y := headArea.Min.Y + max(0, (headArea.Dy()-totH)/2) + len(lines)*lineH + m.sc(2)
			pctBaseY = textBaselineCenter(valFace, y, y+valH)
			hasPct = true
		}
		return boardCardSliderGeometry{trackR: trackR, accent: accent, hasPct: hasPct, pctX: tx, pctBaseY: pctBaseY}, true
	}
	if item.Type == "tile" && boardCardHasCapsuleSlider(item) {
		featR := tileFeatureRect(b, m)
		trackH := min(m.sc(20), featR.Dy())
		ty := featR.Min.Y + (featR.Dy()-trackH)/2
		trackR := image.Rect(featR.Min.X, ty, featR.Max.X, ty+trackH)

		pad := m.sc(12)
		topArea := b
		topArea.Max.Y = max(b.Min.Y+m.sc(44), featR.Min.Y-m.sc(8))
		badgeSz := m.sc(44)
		if topArea.Dy() < m.sc(66) {
			badgeSz = max(m.sc(30), topArea.Dy()-m.sc(16))
		}
		subFace := r.boardTextFace(opts, false, m.fontPx(16))
		vertical, _ := item.Raw["vertical"].(bool)
		hasPct, pctX, pctBaseY, pctCentered := false, 0, 0, false
		if subFace != nil {
			if vertical {
				yText := topArea.Min.Y + pad + badgeSz + m.sc(8)
				pctX = topArea.Min.X + topArea.Dx()/2
				pctBaseY = textBaselineCenter(subFace, yText+m.sc(26), yText+m.sc(46))
				pctCentered = true
			} else {
				mid := (topArea.Min.Y + topArea.Max.Y) / 2
				pctX = topArea.Min.X + pad + badgeSz + m.sc(12)
				pctBaseY = textBaselineCenter(subFace, mid+m.sc(3), mid+m.sc(24))
			}
			hasPct = true
		}
		return boardCardSliderGeometry{trackR: trackR, accent: accent, hasPct: hasPct, pctX: pctX, pctBaseY: pctBaseY, pctCentered: pctCentered}, true
	}
	return boardCardSliderGeometry{}, false
}

func appendBoardSliderSet0Quads(dst [][12]float32, trackR image.Rectangle, frac float64, accent color.RGBA, th boardTheme, flags uint32) [][12]float32 {
	if trackR.Empty() {
		return dst
	}
	rad := float32(trackR.Dy()) / 2
	// Empty capsule track (flat SDF: a2.w = -1 skips bevel rim & drop shadow).
	trackCol, trackA := boardSliderTrackStyle(th)
	dst = append(dst, [12]float32{
		float32(trackR.Min.X), float32(trackR.Min.Y), float32(trackR.Max.X), float32(trackR.Max.Y),
		float32(trackCol.R) / 255, float32(trackCol.G) / 255, float32(trackCol.B) / 255, float32(trackA),
		rad, float32(flags), 0, -1.0,
	})
	fw := int(math.Round(float64(trackR.Dx()) * clamp01(frac)))
	if fw > 2 {
		fillRad := rad
		if fw < trackR.Dy() {
			fillRad = float32(fw) / 2
		}
		dst = append(dst, [12]float32{
			float32(trackR.Min.X), float32(trackR.Min.Y), float32(trackR.Min.X + fw), float32(trackR.Max.Y),
			float32(accent.R) / 255, float32(accent.G) / 255, float32(accent.B) / 255, 0.88,
			fillRad, float32(flags), 0, -1.0,
		})
	}
	return dst
}

// paintBoardDragPill pre-paints the floating edit-mode drag pill once into the extra strip at
// originY of t6 so dragging moves & scales it on GPU at 60 fps with zero CPU repaints.
func (r *paint) paintBoardDragPill(src *dashdoc.CardRect, originY int, opts boardRenderOpts, th boardTheme, m boardMetrics) (pillW, pillH, pad int) {
	if src == nil {
		return 0, 0, 0
	}
	lbl := strings.Title(strings.ReplaceAll(src.Type, "-", " "))
	if lbl == "" {
		lbl = tr("board_card")
	}
	face := r.boardTextFace(opts, true, m.fontPx(13))
	icPx := m.sc(18)
	pillW = m.sc(128)
	if face != nil {
		pillW = min(m.sc(188), max(m.sc(104), icPx+m.sc(26)+r.width(face, lbl)))
	}
	pillH = m.sc(38)
	pad = m.sc(10)
	if pillH+2*pad > boardDragPillSlotH {
		pad = max(2, (boardDragPillSlotH-pillH)/2)
	}
	ghost := image.Rect(pad, originY+pad, pad+pillW, originY+pad+pillH)
	rad := float64(pillH) / 2
	shOff := m.sc(4)
	shExp := m.sc(4)
	r.roundBlend(ghost.Add(image.Pt(0, shOff)).Inset(-shExp), rad+float64(shExp), color.RGBA{0, 0, 0, 255}, 0.34)
	r.roundBlend(ghost, rad, th.Accent, 0.94)
	fg := boardOnColor(th.Accent)
	if face != nil {
		txt := r.fit(face, lbl, pillW-icPx-m.sc(20))
		tot := icPx + m.sc(6) + r.width(face, txt)
		sx := ghost.Min.X + (pillW-tot)/2
		r.boardIconInPx(opts, "drag", image.Rect(sx, ghost.Min.Y, sx+icPx, ghost.Max.Y), icPx, fg)
		r.text(face, txt, sx+icPx+m.sc(6), textBaselineCenter(face, ghost.Min.Y, ghost.Max.Y), fg)
	} else {
		r.boardIconInPx(opts, "drag", ghost, icPx, fg)
	}
	return pillW, pillH, pad
}

func boardGeomKey(id, rev, view string, w, h, contentH int, th boardTheme, editing bool) [32]byte {
	s := fmt.Sprintf("board|%s|%s|%s|%dx%d|%d|%s|%t|%s|%.2f|%.2f|%t", id, rev, view, w, h, contentH, th.SkinID, th.Dark, th.paletteSig(), th.UIScale, th.TextScale, editing)
	return sha256.Sum256([]byte(s))
}

func cutDomain(entityID string) (string, string, bool) {
	for i := 0; i < len(entityID); i++ {
		if entityID[i] == '.' {
			return entityID[:i], entityID[i+1:], true
		}
	}
	return "", entityID, false
}
