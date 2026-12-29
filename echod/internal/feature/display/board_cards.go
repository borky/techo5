//go:build !dot

package display

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/locale"
	"github.com/HuskerMinion/techo5/echod/internal/lib/mdi"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
)

// boardFaceCache holds private, goroutine-isolated text & icon font faces for offscreen renderers
// (such as PreviewHost) so they never race with the device display goroutine on opentype.Face.
type boardFaceCache struct {
	iconOnce sync.Once
	iconFont *opentype.Font
	icons    map[int]font.Face
	text     map[textKey]font.Face
}

func (c *boardFaceCache) iconFacePx(px int) font.Face {
	c.iconOnce.Do(func() {
		if f, err := opentype.Parse(mdi.Font); err == nil {
			c.iconFont = f
		}
	})
	if c.iconFont == nil {
		return nil
	}
	if c.icons == nil {
		c.icons = map[int]font.Face{}
	}
	if fc, ok := c.icons[px]; ok {
		return fc
	}
	fc, err := opentype.NewFace(c.iconFont, &opentype.FaceOptions{Size: float64(px), DPI: 72, Hinting: font.HintingNone})
	if err != nil {
		return nil
	}
	c.icons[px] = fc
	return fc
}

func (c *boardFaceCache) textFacePx(fk fontKey, bold bool, px int) font.Face {
	key := textKey{fk, bold, px}
	if c.text == nil {
		c.text = map[textKey]font.Face{}
	}
	if fc, ok := c.text[key]; ok {
		return fc
	}
	fc := key.font.face(bold, float64(px))
	if fc == nil {
		return nil
	}
	for k := range c.text {
		if k.font.name != key.font.name || k.font.gen != key.font.gen {
			delete(c.text, k)
		}
	}
	c.text[key] = fc
	return fc
}

// boardMetrics carries the single shared 1280x800-referenced geometry scale used by layout,
// card rendering, edit chrome, and touch hit-testing so cards never drift across resolutions.
type boardMetrics struct {
	area image.Rectangle
	th   boardTheme
}

func newBoardMetrics(area image.Rectangle, th boardTheme) boardMetrics {
	return boardMetrics{area: area, th: th}
}

func (m boardMetrics) sc(px int) int {
	return scaleBoardPx(px, m.area, m.th.UIScale)
}

func (m boardMetrics) touchMin() int {
	return max(44, m.sc(44))
}

func (m boardMetrics) fontPx(basePx int) int {
	base := math.Sqrt(float64(m.area.Dx()*m.area.Dy())) / math.Sqrt(1280.0*800.0)
	// Show 5 (960x480) has nearly the same PPI as Show 8 (1280x800), so keep a 0.90 floor on font
	// scaling so text stays comfortably legible even as card geometry compacts.
	fScale := min(max(base, 0.90), 1.45) * m.th.UIScale * m.th.TextScale
	return max(12, int(math.Round(float64(basePx)*fScale)))
}

// boardReadableIconColor ensures an active entity icon keeps at least ~3.2:1 contrast against
// th.CardFill on both light and dark themes (e.g. bright white/green/yellow lamps on light cards
// or deep blue lamps on dark cards).
func boardReadableIconColor(accent color.RGBA, th boardTheme) color.RGBA {
	if accent.A == 0 {
		accent = th.Active
	}
	lum := func(c color.RGBA) float64 {
		lin := func(u uint8) float64 {
			v := float64(u) / 255.0
			if v <= 0.03928 {
				return v / 12.92
			}
			return math.Pow((v+0.055)/1.055, 2.4)
		}
		return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
	}
	bgL := lum(th.CardFill)
	ratio := func(c color.RGBA) float64 {
		l1, l2 := lum(c), bgL
		if l1 < l2 {
			l1, l2 = l2, l1
		}
		return (l1 + 0.05) / (l2 + 0.05)
	}
	if ratio(accent) >= 3.2 {
		return accent
	}
	target := th.Text
	for step := 1; step <= 10; step++ {
		cand := lerp(accent, target, float64(step)*0.1)
		if ratio(cand) >= 3.2 {
			return cand
		}
	}
	return target
}

func (r *paint) boardTextFace(opts boardRenderOpts, bold bool, px int) font.Face {
	if opts.Faces != nil {
		return opts.Faces.textFacePx(r.faceKey(), bold, px)
	}
	return r.textFacePx(bold, px)
}

func (r *paint) boardIconFacePx(opts boardRenderOpts, px int) font.Face {
	if px < 8 {
		px = 8
	}
	if opts.Faces != nil {
		return opts.Faces.iconFacePx(px)
	}
	return iconFacePx(px)
}

// boardIconInPx draws an MDI glyph of exact pixel size centered horizontally & vertically inside b
// using the glyph's actual ink bounds.
func (r *paint) boardIconInPx(opts boardRenderOpts, name string, b image.Rectangle, px int, c color.RGBA) {
	face := r.boardIconFacePx(opts, px)
	g, ok := mdi.Rune(name)
	if face == nil || !ok {
		return
	}
	bounds, _, ok := face.GlyphBounds(g)
	if !ok {
		return
	}
	midX := ((bounds.Min.X + bounds.Max.X) / 2).Round()
	midY := ((bounds.Min.Y + bounds.Max.Y) / 2).Round()
	r.text(face, string(g), b.Min.X+b.Dx()/2-midX, b.Min.Y+b.Dy()/2-midY, c)
}

// textBaselineCenter returns the baseline Y that optically centers face's text inside [y0, y1].
func textBaselineCenter(face font.Face, y0, y1 int) int {
	met := face.Metrics()
	asc := met.Ascent.Round()
	desc := met.Descent.Round()
	return (y0+y1)/2 + (asc-desc)/2
}

// boardRenderOpts configures a CPU or foreground-only GPU render of a local dashboard.
type boardRenderOpts struct {
	Scroll          int
	Adjust          dashAdjusting
	EditMode        bool
	OnDeviceEditBar bool // draw floating bottom action bar, selection capsule, and toast (device only)
	Selected        dashdoc.Selection
	DarkOverride    *bool
	Now             time.Time
	States          map[string]boards.EntityRecord
	Faces           *boardFaceCache // optional private face cache (PreviewHost) to avoid sharing opentype.Face across goroutines
	FGOnly          bool            // skip wallpaper & card surfaces (used when GPU Set 0 draws surfaces)
	OnlyDocks       bool            // draw only pinned dock foregrounds (for GPU t6)
	SkipDocks       bool            // draw only scrollable content (for GPU t1 ring)
	ZonesOnly       bool            // measure layout & collect touch zones without painting pixels
	ClipRect        image.Rectangle // optional scroll clip override (used by GPU ring tile paints)
	NoCull          bool            // skip r.visible() check when painting into an offscreen ring tile
	Unreachable     bool
	GPUSliderLive   bool               // GPU More-Info popup: leave slider fill/thumb & live numeric text to GPU SDF + glyph atlas
	PopupSliders    *[]popupSliderSpec // optional collector for live GPU popup slider geometry
	GPUAdjustLive   bool               // GPU live card slider drag: skip dragged card's capsule bar & % text (GPU draws at 60 fps)
	GPUDragGhost    bool               // GPU edit drag: skip drag overlay in t6 (GPU moves pre-painted pill + drop glow at 60 fps)
	PrePlan         *boardPlan         // optional precomputed boardPlan (avoids redundant layoutBoard across GPU zones/tiles/docks)
	PreTheme        *boardTheme        // optional precomputed boardTheme (paired with PrePlan)
}

// boardPage is the entry point called from drawn_cards.go when v.Local != nil.
func (r *paint) boardPage(lb *dashboard.LocalBoard, scroll int, adj dashAdjusting, area image.Rectangle) {
	if lb == nil || lb.Doc == nil {
		return
	}
	if r.round {
		r.boardSpotFallback(lb, scroll, adj, area)
		return
	}
	var sel dashdoc.Selection
	if lb.Editing && lb.Session != nil {
		sel = lb.Session.Selection()
	}
	opts := boardRenderOpts{
		Scroll:          scroll,
		Adjust:          adj,
		EditMode:        lb.Editing,
		OnDeviceEditBar: lb.Editing,
		Selected:        sel,
		Now:             time.Now(),
		States:          boards.Get().EntitiesStore().Snapshot(),
		Unreachable:     lb.Unreachable,
	}
	plan, tiles := r.renderBoard(lb.Doc, lb.ViewPath, area, opts)
	if plan != nil {
		// Record total scrollable height relative to ContentRect so Display scroll clamps accurately.
		r.setDash(tiles, plan.ContentH+(r.h-plan.ContentRect.Dy()))
		r.setBoardPlan(plan)
	}
}

// renderBoard lays out and paints doc/viewPath into r.dst within area, returning the shared
// boardPlan (with EditCanvasReport) and interactive touch zones.
func (r *paint) renderBoard(doc *dashdoc.Doc, viewPath string, area image.Rectangle, opts boardRenderOpts) (*boardPlan, []dashTile) {
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.States == nil {
		opts.States = map[string]boards.EntityRecord{}
	}
	var th boardTheme
	if opts.PreTheme != nil {
		th = *opts.PreTheme
	} else {
		th = resolveBoardTheme(doc.Theme(), opts.DarkOverride, boardSystemDark())
	}
	var bg, blurred *image.RGBA
	needFullBackdrop := !opts.FGOnly && !opts.OnlyDocks && !opts.ZonesOnly
	if needFullBackdrop {
		bg, blurred = getBoardBackdrop(area.Dx(), area.Dy(), th)
	}
	plan := opts.PrePlan
	if plan == nil {
		if blurred == nil && th.Glass {
			_, blurred = getBoardBackdrop(area.Dx(), area.Dy(), th)
		}
		plan = layoutBoard(doc, viewPath, area, th, blurred, opts.States, opts.EditMode, opts.OnDeviceEditBar, opts.Now)
	}
	if plan == nil {
		return nil, nil
	}

	var tiles []dashTile
	m := newBoardMetrics(area, th)
	rad := float64(m.sc(int(th.CornerRad)))

	// Fast path while More-Info popup is visible on live CPU: reuse cached background dashboard frame
	// so popup entrance/exit and slider drag animate smoothly in ~10ms instead of repainting all cards.
	popupLive := opts.Faces == nil && !opts.FGOnly && !opts.OnlyDocks && !opts.ZonesOnly && !opts.EditMode && boardPopupVisible(opts.Now)
	popupBgKey := ""
	if popupLive && doc != nil {
		popupBgKey = fmt.Sprintf("%s|%s|%s|%d|%dx%d|%t|%s|%s", doc.ID(), doc.Rev(), plan.ViewPath, opts.Scroll, area.Dx(), area.Dy(), th.Dark, th.paletteSig(), opts.Now.Format("1504"))
		if boardPopupUseCachedBackdrop(popupBgKey, r.dst) {
			r.drawBoardPopup(plan.Area, blurred, th, m, opts)
			return plan, nil
		}
	}

	// 1. Wallpaper backdrop (skipped in FGOnly or ZonesOnly mode).
	if !opts.FGOnly && !opts.OnlyDocks && !opts.ZonesOnly && bg != nil {
		draw.Draw(r.dst, area, bg, image.Point{}, draw.Src)
	}

	// 2. Scrollable content cards, clipped strictly to plan.ContentRect (or opts.ClipRect for ring tiles).
	if !opts.OnlyDocks {
		clip := plan.ContentRect
		if !opts.ClipRect.Empty() {
			clip = opts.ClipRect
		}
		viewSlideX := 0
		if opts.Faces == nil && !opts.FGOnly && !opts.ZonesOnly && !opts.EditMode && doc != nil {
			vIdx := 0
			for i, v := range doc.Views() {
				if v.Path() == plan.ViewPath {
					vIdx = i
					break
				}
			}
			if dx, sliding := boardViewSlideOffset(doc.ID(), plan.ViewPath, vIdx, opts.Now); sliding {
				viewSlideX = dx
			}
		}
		if opts.EditMode && opts.OnDeviceEditBar && !opts.ZonesOnly {
			r.drawBoardEditChromeBack(plan, opts, clip, th, m)
		}
		for _, item := range plan.ScrollCards {
			screenR := item.Rect.Add(image.Pt(viewSlideX, plan.ContentRect.Min.Y-opts.Scroll))
			if opts.ZonesOnly {
				if screenR.Overlaps(clip) {
					r.collectAllBoardCardZones(&tiles, screenR, clip, item, plan, m, opts)
				}
				continue
			}
			if (!opts.NoCull && !r.visible(screenR.Min.Y, screenR.Max.Y)) || !screenR.Overlaps(clip) {
				continue
			}
			if !opts.FGOnly && item.HasSurface {
				alpha := item.GlassAlpha
				if opts.EditMode && item.Dimmed {
					alpha *= 0.55
				}
				r.drawBoardSurfaceClipped(screenR, clip, rad, blurred, th, item.ActiveColor, item.Active, alpha)
			}
			r.drawBoardCardContent(screenR, clip, item, plan, m, th, opts)
			r.collectAllBoardCardZones(&tiles, screenR, clip, item, plan, m, opts)
			if opts.EditMode {
				if item.Dimmed {
					r.drawBoardHiddenBadge(screenR, clip, opts, th, m)
				}
				if opts.OnDeviceEditBar {
					r.drawBoardCardEditBadge(screenR, clip, rad, item, opts.Selected, th, m)
				}
			}
		}
		if opts.EditMode && opts.OnDeviceEditBar && !opts.ZonesOnly {
			r.drawBoardEditSlots(plan, opts, clip, th, m)
		}
	}

	// 3. Pinned non-scrolling docks.
	if !opts.SkipDocks {
		for _, dk := range plan.Docks {
			if !opts.ZonesOnly && !opts.FGOnly {
				dkRad := rad
				if dk.Style == "flat" {
					dkRad = 0
				}
				dkTh := th
				dkTh.CardFill = th.DockFill
				dkTh.CardFillBot = th.DockFill
				dkAlpha := boardCardMinAlpha(blurred, area.Dx(), area.Dy(), dk.Rect, dkTh)
				r.drawBoardSurface(dk.Rect, dkRad, blurred, dkTh, color.RGBA{}, false, dkAlpha)
			}
			for _, card := range dk.Cards {
				if opts.ZonesOnly {
					r.collectAllBoardCardZones(&tiles, card.Rect, dk.Rect, card, plan, m, opts)
					continue
				}
				if !opts.FGOnly && card.HasSurface {
					r.drawBoardSurface(card.Rect, rad*0.75, blurred, th, card.ActiveColor, card.Active, card.GlassAlpha)
				}
				r.drawBoardCardContent(card.Rect, dk.Rect, card, plan, m, th, opts)
				r.collectAllBoardCardZones(&tiles, card.Rect, dk.Rect, card, plan, m, opts)
				if opts.EditMode && opts.OnDeviceEditBar {
					r.drawBoardCardEditBadge(card.Rect, dk.Rect, rad*0.75, card, opts.Selected, th, m)
				}
			}
			if opts.EditMode && opts.OnDeviceEditBar && !opts.ZonesOnly {
				r.drawBoardEditDockChrome(plan, dk, opts, th, m)
			}
		}
	}

	// 4. On-device edit chrome ONLY (never painted into browser PreviewHost JPEGs!).
	// Drawn on CPU full frames AND in GPU OnlyDocks (t6) overlay pass, never inside SkipDocks (t1).
	if opts.EditMode && opts.OnDeviceEditBar && !opts.SkipDocks && !opts.ZonesOnly {
		dragCard, dragPt, dragActive := boardEditDragOverlay()
		if dragActive {
			if !opts.GPUDragGhost {
				r.drawBoardDragOverlay(plan, dragCard, dragPt, opts, th, m)
			}
		} else if tb, ok := selectedToolbarLayout(plan, opts.Selected, opts.Scroll, m); ok {
			r.drawSelectedToolbarCapsule(tb, opts, th, m)
		}
		r.drawBoardEditBar(plan, opts, th, m)
	}

	// Transient visual tap/drop pulse animation on CPU path (GPU renders this via Mode B Set 3).
	// Skip when capturing a popup backdrop so a press flash is never frozen behind the popup.
	if opts.Faces == nil && !opts.FGOnly && !opts.OnlyDocks && !opts.ZonesOnly && !popupLive {
		if pr, prad, pcol, pa, _ := boardPulseState(opts.Now); !pr.Empty() && pa > 0.005 {
			r.roundBlend(pr, prad, pcol, pa)
		}
		if msg := boardEditToast(opts.Now); msg != "" {
			r.drawBoardEditToast(plan.Area, msg, opts, th, m)
		}
	}

	// 5. "Home Assistant unreachable" status pill (5s grace / immediate on socket tap failure).
	if opts.Unreachable && !opts.FGOnly && !opts.OnlyDocks && !opts.ZonesOnly {
		r.drawBoardUnreachablePillWith(area, opts, th, m.sc)
	}

	// 6. Rich capability-driven More-Info popup card (live device screen only, never in edit mode).
	if popupLive {
		boardPopupSaveBackdrop(popupBgKey, r.dst)
		r.drawBoardPopup(plan.Area, blurred, th, m, opts)
	}

	return plan, tiles
}

func (r *paint) drawBoardSurfaceClipped(b, clip image.Rectangle, rad float64, blurred *image.RGBA, th boardTheme, activeColor color.RGBA, active bool, alpha float64) {
	sub := b.Intersect(clip).Intersect(r.dst.Rect)
	if sub.Empty() {
		return
	}
	if b.In(clip) {
		r.drawBoardSurface(b, rad, blurred, th, activeColor, active, alpha)
		return
	}
	orig := r.dst
	r.dst = orig.SubImage(sub).(*image.RGBA)
	r.drawBoardSurface(b, rad, blurred, th, activeColor, active, alpha)
	r.dst = orig
}

func (r *paint) drawBoardCardContent(b, clip image.Rectangle, item boardCardItem, plan *boardPlan, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	// Always clip card foreground painting to card ∩ clip ∩ dst so text/controls never bleed out.
	sub := b.Intersect(clip).Intersect(r.dst.Rect)
	if sub.Empty() {
		return
	}
	orig := r.dst
	r.dst = orig.SubImage(sub).(*image.RGBA)
	defer func() { r.dst = orig }()

	switch item.Type {
	case "heading":
		r.drawBoardHeading(b, item, m, th, opts)
	case "tile":
		r.drawBoardTile(b, item, m, th, opts)
	case "light":
		r.drawBoardLight(b, item, m, th, opts)
	case "thermostat":
		r.drawBoardThermostat(b, item, m, th, opts)
	case "cover":
		r.drawBoardCover(b, item, m, th, opts)
	case "button":
		r.drawBoardButton(b, item, m, th, opts)
	case "sensor":
		r.drawBoardSensor(b, item, m, th, opts)
	case "mini-graph":
		r.drawBoardMiniGraph(b, item, m, th, opts)
	case "clock-weather":
		r.drawBoardClockWeather(b, item, m, th, opts)
	case "clock":
		r.drawBoardClock(b, item, m, th, opts)
	case "mini-media-player":
		r.drawBoardMiniMedia(b, item, m, th, opts)
	case "navigation":
		r.drawBoardNavigation(b, item, plan, m, th, opts)
	case "badges":
		r.drawBoardBadges(b, item, m, th, opts)
	case "entities":
		r.drawBoardEntities(b, item, m, th, opts)
	case "glance":
		r.drawBoardGlance(b, item, m, th, opts)
	case "picture-entity", "picture":
		r.drawBoardPicture(b, item, m, th, opts)
	case "markdown":
		r.drawBoardMarkdown(b, item, m, th, opts)
	case "template":
		r.drawBoardTemplate(b, item, m, th, opts)
	default:
		r.drawBoardUnknown(b, item, m, th, opts)
	}
}

// collectAllBoardCardZones emits every interactive touch zone (both inner buttons/rows/pills and
// the outer card zone) clipped strictly to card ∩ clip, shared identically between CPU draw and GPU ZonesOnly.
func (r *paint) collectAllBoardCardZones(tiles *[]dashTile, b, clip image.Rectangle, item boardCardItem, plan *boardPlan, m boardMetrics, opts boardRenderOpts) {
	if opts.EditMode {
		return
	}
	cardClip := b.Intersect(clip)
	if cardClip.Empty() {
		return
	}
	appendClipped := func(t dashTile) {
		cr := t.r.Intersect(cardClip)
		if cr.Empty() {
			return
		}
		t.r = cr
		*tiles = append(*tiles, t)
	}

	ent := dashdoc.CardEntityID(item.Raw)
	switch item.Type {
	case "heading", "clock", "badges", "markdown":
		return
	case "tile":
		feats, _ := item.Raw["features"].([]any)
		if len(feats) > 0 {
			if fm, ok := feats[0].(map[string]any); ok {
				ft := strAny(fm, "type")
				if ft == "cover-open-close" || ft == "cover-tilt" {
					featR := tileFeatureRect(b, m)
					for _, bt := range coverButtonSpecs(featR, ent, m) {
						if bt.tile.action != nil {
							appendClipped(bt.tile)
						}
					}
				}
			}
		}
	case "thermostat":
		rec := opts.States[ent]
		tgtTemp, hasTgt := toFloatAny(rec.Attributes["temperature"])
		minT, okMin := toFloatAny(rec.Attributes["min_temp"])
		if !okMin {
			minT = 10
		}
		maxT, okMax := toFloatAny(rec.Attributes["max_temp"])
		if !okMax {
			maxT = 30
		}
		step, okStep := toFloatAny(rec.Attributes["target_temp_step"])
		if !okStep || step <= 0 {
			step = 0.5
		}
		if ent != "" && opts.Adjust.entity == ent {
			tgtTemp, hasTgt = opts.Adjust.value, true
		}
		if ent != "" && hasTgt {
			name := boardEntityName(item.Raw, ent, opts.States)
			tl := computeThermostatLayout(b, m)
			if tgtTemp > minT+1e-6 {
				appendClipped(dashTile{r: tl.minusR, entity: ent, name: name, action: &dashboard.Action{
					Entity: ent, Service: "climate.set_temperature",
					Data: map[string]any{"entity_id": ent, "temperature": max(minT, tgtTemp-step)},
				}})
			}
			if tgtTemp < maxT-1e-6 {
				appendClipped(dashTile{r: tl.plusR, entity: ent, name: name, action: &dashboard.Action{
					Entity: ent, Service: "climate.set_temperature",
					Data: map[string]any{"entity_id": ent, "temperature": min(maxT, tgtTemp+step)},
				}})
			}
		}
	case "cover":
		cl := computeCoverLayout(b, m)
		for _, bt := range coverButtonSpecs(cl.btnArea, ent, m) {
			if bt.tile.action != nil {
				appendClipped(bt.tile)
			}
		}
	case "mini-media-player":
		for _, c := range miniMediaButtonSpecs(b, item, opts.States, m) {
			if c.action != nil {
				appendClipped(dashTile{r: c.rect, entity: ent, name: boardEntityName(item.Raw, ent, opts.States), action: c.action})
			} else if c.link != "" {
				appendClipped(dashTile{r: c.rect, action: &dashboard.Action{View: c.link}})
			}
		}
		// When linked to a Home Assistant media_player entity, tapping or holding the card body
		// outside the transport buttons opens the full Media Player sheet (volume, source, groups).
		if ent != "" && strings.HasPrefix(ent, "media_player.") {
			appendClipped(dashTile{r: b, entity: ent, name: boardEntityName(item.Raw, ent, opts.States)})
		}
		return
	case "navigation":
		boardPath := ""
		if plan != nil && plan.Doc != nil {
			boardPath = plan.Doc.Path()
		} else if activeBoard, _ := boards.Get().Active(); activeBoard != nil {
			boardPath = activeBoard.Path()
		}
		if boardPath != "" {
			for _, e := range navigationPillSpecs(b, item, plan, m) {
				appendClipped(dashTile{
					r:      e.rect,
					action: &dashboard.Action{View: "techo5://dashboard/" + boardPath + "/" + e.path},
				})
			}
		}
		return
	case "entities":
		for _, row := range entitiesRowSpecs(b, item, m, opts.States) {
			act := boardCardAction(row.raw, row.ent, opts.States)
			if act != nil || row.ent != "" {
				appendClipped(dashTile{r: row.rect, entity: row.ent, name: row.name, action: act})
			}
		}
		return
	case "glance":
		for _, cell := range glanceCellSpecs(b, item, m, opts.States) {
			act := boardCardAction(cell.raw, cell.ent, opts.States)
			if act != nil || cell.ent != "" {
				appendClipped(dashTile{r: cell.rect, entity: cell.ent, name: cell.name, action: act})
			}
		}
		return
	}

	act := boardCardAction(item.Raw, ent, opts.States)
	adj := boardCardAdjust(item.Raw, ent, opts.States)
	if act != nil || adj != nil || ent != "" {
		appendClipped(dashTile{
			r:      b,
			action: act,
			adjust: adj,
			entity: ent,
			name:   boardEntityName(item.Raw, ent, opts.States),
		})
	}
}

// --- Card Renderers (all sized through boardMetrics m.sc) ---

func (r *paint) drawBoardHeading(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	title := firstStrCard(item.Raw, "heading", "title")
	sub := strAny(item.Raw, "subtitle")
	icon := strAny(item.Raw, "icon")
	pad := m.sc(6)
	x := b.Min.X + pad
	titleBand := b
	if sub != "" {
		titleBand = image.Rect(b.Min.X, b.Min.Y+m.sc(2), b.Max.X, min(b.Max.Y, b.Min.Y+m.sc(36)))
	}
	headText := th.BgText
	if headText.A == 0 {
		headText = th.Text
	}
	headSub := th.BgSub
	if headSub.A == 0 {
		headSub = th.Sub
	}
	headAccent := th.Accent
	for _, bg := range []color.RGBA{th.BgTop, th.BgMid, th.BgBottom} {
		headAccent = boardEnsureContrast(headAccent, bg, 3.2, headText)
	}
	if icon != "" {
		icBox := image.Rect(x, titleBand.Min.Y, x+m.sc(28), titleBand.Max.Y)
		r.boardIconInPx(opts, trimMDI(icon), icBox, m.sc(26), headAccent)
		x += m.sc(34)
	}
	headFace := r.boardTextFace(opts, true, m.fontPx(26))
	subFace := r.boardTextFace(opts, false, m.fontPx(16))
	if sub == "" {
		if headFace != nil {
			r.text(headFace, r.fit(headFace, title, b.Max.X-x-pad), x, textBaselineCenter(headFace, titleBand.Min.Y, titleBand.Max.Y), headText)
		}
		return
	}
	if headFace != nil {
		r.text(headFace, r.fit(headFace, title, b.Max.X-x-pad), x, textBaselineCenter(headFace, titleBand.Min.Y, titleBand.Max.Y), headText)
	}
	if subFace != nil {
		r.text(subFace, r.fit(subFace, sub, b.Max.X-x-pad), x, textBaselineCenter(subFace, titleBand.Max.Y+m.sc(2), b.Max.Y-m.sc(2)), headSub)
	}
}

func boardCardHasCapsuleSlider(c boardCardItem) bool {
	if c.Type == "light" {
		return true
	}
	if c.Type == "tile" {
		if feats, ok := c.Raw["features"].([]any); ok && len(feats) > 0 {
			if fm, ok := feats[0].(map[string]any); ok {
				ft := strAny(fm, "type")
				return ft != "cover-open-close" && ft != "cover-tilt"
			}
		}
	}
	return false
}

func tileFeatureRect(b image.Rectangle, m boardMetrics) image.Rectangle {
	pad := m.sc(12)
	rowH := min(m.touchMin(), max(m.sc(34), b.Dy()/2-pad))
	return image.Rect(b.Min.X+pad, b.Max.Y-pad-rowH, b.Max.X-pad, b.Max.Y-pad)
}

func (r *paint) drawBoardTile(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	ent := dashdoc.CardEntityID(item.Raw)
	name := boardEntityName(item.Raw, ent, opts.States)
	stateStr := boardEntityStateText(ent, opts.States)
	icon := boardEntityIcon(item.Raw, ent, opts.States)
	vertical, _ := item.Raw["vertical"].(bool)
	feats, _ := item.Raw["features"].([]any)

	pad := m.sc(12)
	topArea := b
	var featR image.Rectangle
	if len(feats) > 0 {
		featR = tileFeatureRect(b, m)
		topArea.Max.Y = max(b.Min.Y+m.sc(44), featR.Min.Y-m.sc(8))
	}

	badgeSz := m.sc(44)
	if topArea.Dy() < m.sc(66) {
		badgeSz = max(m.sc(30), topArea.Dy()-m.sc(16))
	}
	accent := item.ActiveColor
	if accent.A == 0 {
		accent = th.Active
	}
	badgeBg, badgeAlpha, iconCol := th.Sub, 0.12, th.Sub
	if item.Active {
		iconCol = boardReadableIconColor(accent, th)
		badgeBg, badgeAlpha = iconCol, 0.22
	}

	nameFace := r.boardTextFace(opts, true, m.fontPx(19))
	subFace := r.boardTextFace(opts, false, m.fontPx(16))

	hideTileState := opts.GPUAdjustLive && opts.Adjust.entity != "" && opts.Adjust.entity == ent && len(feats) > 0 && boardCardHasCapsuleSlider(item)
	if vertical {
		bx := topArea.Min.X + (topArea.Dx()-badgeSz)/2
		by := topArea.Min.Y + pad
		badgeR := image.Rect(bx, by, bx+badgeSz, by+badgeSz)
		r.roundBlend(badgeR, float64(badgeSz)/2, badgeBg, badgeAlpha)
		r.boardIconInPx(opts, trimMDI(icon), badgeR, m.sc(25), iconCol)
		yText := badgeR.Max.Y + m.sc(8)
		if nameFace != nil {
			nf := r.fit(nameFace, name, topArea.Dx()-2*pad)
			r.text(nameFace, nf, topArea.Min.X+(topArea.Dx()-r.width(nameFace, nf))/2, textBaselineCenter(nameFace, yText, yText+m.sc(24)), th.Text)
		}
		if subFace != nil && stateStr != "" && !hideTileState {
			sf := r.fit(subFace, stateStr, topArea.Dx()-2*pad)
			r.text(subFace, sf, topArea.Min.X+(topArea.Dx()-r.width(subFace, sf))/2, textBaselineCenter(subFace, yText+m.sc(26), yText+m.sc(46)), th.Sub)
		}
	} else {
		by := topArea.Min.Y + (topArea.Dy()-badgeSz)/2
		badgeR := image.Rect(topArea.Min.X+pad, by, topArea.Min.X+pad+badgeSz, by+badgeSz)
		r.roundBlend(badgeR, float64(badgeSz)/2, badgeBg, badgeAlpha)
		r.boardIconInPx(opts, trimMDI(icon), badgeR, m.sc(25), iconCol)
		tx := badgeR.Max.X + m.sc(12)
		tw := max(20, topArea.Max.X-tx-pad)
		if stateStr == "" {
			if nameFace != nil {
				r.text(nameFace, r.fit(nameFace, name, tw), tx, textBaselineCenter(nameFace, topArea.Min.Y, topArea.Max.Y), th.Text)
			}
		} else {
			mid := (topArea.Min.Y + topArea.Max.Y) / 2
			if nameFace != nil {
				r.text(nameFace, r.fit(nameFace, name, tw), tx, textBaselineCenter(nameFace, mid-m.sc(24), mid+m.sc(1)), th.Text)
			}
			if subFace != nil && !hideTileState {
				r.text(subFace, r.fit(subFace, stateStr, tw), tx, textBaselineCenter(subFace, mid+m.sc(3), mid+m.sc(24)), th.Sub)
			}
		}
	}

	if len(feats) > 0 && !featR.Empty() {
		if fm, ok := feats[0].(map[string]any); ok {
			ft := strAny(fm, "type")
			switch ft {
			case "cover-open-close", "cover-tilt":
				r.drawInlineCoverButtons(featR, ent, m, th, opts)
			default:
				if !(opts.GPUAdjustLive && opts.Adjust.entity != "" && opts.Adjust.entity == ent) {
					frac := boardAnimatedLevelFrac(ent, opts)
					trackH := min(m.sc(20), featR.Dy())
					ty := featR.Min.Y + (featR.Dy()-trackH)/2
					trackR := image.Rect(featR.Min.X, ty, featR.Max.X, ty+trackH)
					r.drawCapsuleBar(trackR, frac, accent, th)
				}
			}
		}
	}
}

func (r *paint) drawBoardLight(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	ent := dashdoc.CardEntityID(item.Raw)
	name := boardEntityName(item.Raw, ent, opts.States)
	if ent == "" && name == "" {
		name = tr("board_select_entity")
	}
	icon := boardEntityIcon(item.Raw, ent, opts.States)
	accent := item.ActiveColor
	if accent.A == 0 {
		accent = th.Active
	}
	frac := boardAnimatedLevelFrac(ent, opts)
	pct := ""
	if ent != "" {
		if item.Active {
			pct = fmt.Sprintf("%d%%", int(math.Round(frac*100)))
		} else {
			if s, ok := locale.State(screenLang(), "light", "off"); ok {
				pct = s
			} else {
				pct = "Off"
			}
		}
	}

	if b.Dy() < m.sc(104) {
		// Compact single-row + slim slider layout for default-height horizontal docks so icons,
		// labels, and slider tracks never collide.
		pad := m.sc(6)
		trackH := min(m.sc(12), max(m.sc(8), b.Dy()/5))
		trackR := image.Rect(b.Min.X+pad, b.Max.Y-pad-trackH, b.Max.X-pad, b.Max.Y-pad)
		headArea := image.Rect(b.Min.X+pad, b.Min.Y+pad, b.Max.X-pad, max(b.Min.Y+pad+m.sc(20), trackR.Min.Y-m.sc(4)))
		badgeSz := min(m.sc(28), headArea.Dy())
		by := headArea.Min.Y + (headArea.Dy()-badgeSz)/2
		badgeR := image.Rect(headArea.Min.X, by, headArea.Min.X+badgeSz, by+badgeSz)
		bgCol, bgA, icCol := th.Sub, 0.12, th.Sub
		if item.Active {
			icCol = boardReadableIconColor(accent, th)
			bgCol, bgA = icCol, 0.22
		}
		r.roundBlend(badgeR, float64(badgeSz)/2, bgCol, bgA)
		r.boardIconInPx(opts, trimMDI(icon), badgeR, max(m.sc(14), badgeSz-m.sc(8)), icCol)
		nameFace := r.boardTextFace(opts, true, m.fontPx(15))
		valFace := r.boardTextFace(opts, true, m.fontPx(14))
		pctW := 0
		if valFace != nil && pct != "" {
			pctW = r.width(valFace, "100%") + m.sc(6)
			if !(opts.GPUAdjustLive && opts.Adjust.entity != "" && opts.Adjust.entity == ent) {
				vc := th.Sub
				if item.Active {
					vc = th.Text
				}
				r.text(valFace, pct, headArea.Max.X-r.width(valFace, pct), textBaselineCenter(valFace, headArea.Min.Y, headArea.Max.Y), vc)
			}
		}
		tx := badgeR.Max.X + m.sc(8)
		tw := max(20, headArea.Max.X-pctW-tx)
		if nameFace != nil {
			r.text(nameFace, r.fit(nameFace, name, tw), tx, textBaselineCenter(nameFace, headArea.Min.Y, headArea.Max.Y), th.Text)
		}
		if !(opts.GPUAdjustLive && opts.Adjust.entity != "" && opts.Adjust.entity == ent) {
			r.drawCapsuleBar(trackR, frac, accent, th)
		}
		return
	}

	pad := m.sc(16)
	if b.Dx() < m.sc(230) {
		pad = m.sc(12)
	}
	rowH := min(m.touchMin(), max(m.sc(34), b.Dy()/2-pad))
	sliderRow := image.Rect(b.Min.X+pad, b.Max.Y-pad-rowH, b.Max.X-pad, b.Max.Y-pad)
	headArea := image.Rect(b.Min.X+pad, b.Min.Y+pad, b.Max.X-pad, max(b.Min.Y+pad+m.sc(44), sliderRow.Min.Y-m.sc(8)))

	badgeSz := min(m.sc(46), headArea.Dy())
	if b.Dx() < m.sc(230) {
		badgeSz = min(m.sc(38), headArea.Dy())
	}
	by := headArea.Min.Y + (headArea.Dy()-badgeSz)/2
	badgeR := image.Rect(headArea.Min.X, by, headArea.Min.X+badgeSz, by+badgeSz)
	bgCol, bgA, icCol := th.Sub, 0.12, th.Sub
	if item.Active {
		icCol = boardReadableIconColor(accent, th)
		bgCol, bgA = icCol, 0.22
	}
	r.roundBlend(badgeR, float64(badgeSz)/2, bgCol, bgA)
	r.boardIconInPx(opts, trimMDI(icon), badgeR, min(m.sc(26), badgeSz-m.sc(10)), icCol)

	nameFace := r.boardTextFace(opts, true, m.fontPx(18))
	valFace := r.boardTextFace(opts, true, m.fontPx(16))
	tx := badgeR.Max.X + m.sc(10)
	tw := max(20, headArea.Max.X-tx)
	// Wrap long light names onto up to 2 lines so similar lights stay distinguishable on narrow cards.
	if nameFace != nil {
		lines := r.wrapLines(nameFace, name, tw)
		if len(lines) > 2 {
			lines = lines[:2]
			lines[1] = r.fit(nameFace, lines[1]+"…", tw)
		}
		lineH := max(m.sc(20), nameFace.Metrics().Height.Ceil())
		valH := 0
		if valFace != nil && pct != "" {
			valH = max(m.sc(18), valFace.Metrics().Height.Ceil())
		}
		totH := len(lines)*lineH + valH
		if valH > 0 {
			totH += m.sc(2)
		}
		y := headArea.Min.Y + max(0, (headArea.Dy()-totH)/2)
		for _, ln := range lines {
			r.text(nameFace, ln, tx, textBaselineCenter(nameFace, y, y+lineH), th.Text)
			y += lineH
		}
		if valFace != nil && pct != "" {
			y += m.sc(2)
			if !(opts.GPUAdjustLive && opts.Adjust.entity != "" && opts.Adjust.entity == ent) {
				vc := th.Sub
				if item.Active {
					vc = th.Text
				}
				r.text(valFace, pct, tx, textBaselineCenter(valFace, y, y+valH), vc)
			}
		}
	}

	if !(opts.GPUAdjustLive && opts.Adjust.entity != "" && opts.Adjust.entity == ent) {
		trackH := min(m.sc(24), sliderRow.Dy())
		ty := sliderRow.Min.Y + (sliderRow.Dy()-trackH)/2
		trackR := image.Rect(sliderRow.Min.X, ty, sliderRow.Max.X, ty+trackH)
		r.drawCapsuleBar(trackR, frac, accent, th)
	}
}

// thermostatLayout computes disjoint regions for name, 270° dial, status line, and -/+ steppers,
// or a clean single-row horizontal strip inside compact docks (dockRow == true).
type thermostatLayout struct {
	dockRow    bool
	compact    bool
	nameRect   image.Rectangle
	dialCenter image.Point
	dialRadius float64
	dialStroke float64
	statusRect image.Rectangle
	minusR     image.Rectangle
	plusR      image.Rectangle
}

func computeThermostatLayout(b image.Rectangle, m boardMetrics) thermostatLayout {
	// Compact single-row layout for short dock cards so text and steppers never collide.
	if b.Dy() < m.sc(140) {
		pad := m.sc(8)
		btnSz := min(m.sc(36), max(m.sc(24), b.Dy()-pad))
		btnGap := m.sc(6)
		by := b.Min.Y + (b.Dy()-btnSz)/2
		plusX := b.Max.X - pad - btnSz
		minusX := plusX - btnGap - btnSz
		textMaxX := max(b.Min.X+pad, minusX-m.sc(8))
		return thermostatLayout{
			dockRow:  true,
			compact:  true,
			nameRect: image.Rect(b.Min.X+pad, b.Min.Y+m.sc(2), textMaxX, b.Max.Y-m.sc(2)),
			minusR:   image.Rect(minusX, by, minusX+btnSz, by+btnSz),
			plusR:    image.Rect(plusX, by, plusX+btnSz, by+btnSz),
		}
	}

	pad := m.sc(14)
	btnSz := min(m.touchMin(), max(m.sc(34), (b.Dx()-2*pad-m.sc(16))/2))
	btnY := b.Max.Y - m.sc(12) - btnSz
	btnGap := m.sc(16)
	pairW := 2*btnSz + btnGap
	px0 := b.Min.X + (b.Dx()-pairW)/2

	tl := thermostatLayout{
		nameRect: image.Rect(b.Min.X+pad, b.Min.Y+m.sc(10), b.Max.X-pad, b.Min.Y+m.sc(36)),
		minusR:   image.Rect(px0, btnY, px0+btnSz, btnY+btnSz),
		plusR:    image.Rect(px0+btnSz+btnGap, btnY, px0+pairW, btnY+btnSz),
	}
	statusH := m.sc(24)
	tl.statusRect = image.Rect(b.Min.X+pad, btnY-m.sc(6)-statusH, b.Max.X-pad, btnY-m.sc(6))

	availTop := tl.nameRect.Max.Y + m.sc(4)
	availBot := tl.statusRect.Min.Y - m.sc(4)
	availH := availBot - availTop
	availW := b.Dx() - 2*pad
	stroke := float64(max(5, m.sc(9)))
	// 270° arc (135°..405°) spans 1.0*R above center and sin(45°)*R = 0.7071*R below center -> 1.7071*R + stroke.
	maxRFromH := (float64(availH) - stroke) / 1.7071
	maxRFromW := (float64(availW) - stroke) / 2.0
	rad := min(float64(m.sc(60)), min(maxRFromH, maxRFromW))
	if availW < m.sc(150) || rad < float64(m.sc(32)) {
		tl.compact = true
		tl.dialCenter = image.Pt(b.Min.X+b.Dx()/2, (availTop+availBot)/2)
		return tl
	}
	tl.dialStroke = stroke
	tl.dialRadius = rad
	cy := availTop + int(math.Round(rad+stroke/2))
	tl.dialCenter = image.Pt(b.Min.X+b.Dx()/2, cy)
	return tl
}

func (r *paint) drawBoardThermostat(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	ent := strAny(item.Raw, "entity")
	name := boardEntityName(item.Raw, ent, opts.States)
	rec := opts.States[ent]
	curTemp, hasCur := toFloatAny(rec.Attributes["current_temperature"])
	tgtTemp, hasTgt := toFloatAny(rec.Attributes["temperature"])
	minT, okMin := toFloatAny(rec.Attributes["min_temp"])
	if !okMin {
		minT = 10
	}
	maxT, okMax := toFloatAny(rec.Attributes["max_temp"])
	if !okMax {
		maxT = 30
	}
	if ent != "" && opts.Adjust.entity == ent {
		tgtTemp, hasTgt = opts.Adjust.value, true
	}

	tl := computeThermostatLayout(b, m)
	minusOn := ent != "" && hasTgt && tgtTemp > minT+1e-6
	plusOn := ent != "" && hasTgt && tgtTemp < maxT-1e-6
	drawStep := func(rect image.Rectangle, icon string, enabled bool, icPx int) {
		bgA := 0.22
		icCol := th.Text
		if !enabled {
			bgA = 0.08
			icCol = th.Sub
		}
		r.roundBlend(rect, float64(min(rect.Dx(), rect.Dy()))/2, th.Sub, bgA)
		r.boardIconInPx(opts, icon, rect, icPx, icCol)
	}

	mainTxt := "--°"
	if hasTgt {
		mainTxt = fmt.Sprintf("%.1f°", tgtTemp)
	} else if hasCur {
		mainTxt = fmt.Sprintf("%.1f°", curTemp)
	}

	if tl.dockRow {
		valFace := r.boardTextFace(opts, true, m.fontPx(16))
		subFace := r.boardTextFace(opts, false, m.fontPx(12))
		tx := tl.nameRect.Min.X
		tw := tl.nameRect.Dx()
		if tw >= m.sc(44) && valFace != nil {
			if tl.nameRect.Dy() >= m.sc(34) && subFace != nil {
				mid := (tl.nameRect.Min.Y + tl.nameRect.Max.Y) / 2
				r.text(valFace, r.fit(valFace, mainTxt, tw), tx, textBaselineCenter(valFace, tl.nameRect.Min.Y, mid+m.sc(2)), th.Text)
				lbl := name
				if ent == "" {
					lbl = tr("board_select_entity")
				}
				r.text(subFace, r.fit(subFace, lbl, tw), tx, textBaselineCenter(subFace, mid+m.sc(2), tl.nameRect.Max.Y), th.Sub)
			} else {
				r.text(valFace, r.fit(valFace, mainTxt, tw), tx, textBaselineCenter(valFace, tl.nameRect.Min.Y, tl.nameRect.Max.Y), th.Text)
			}
		}
		icPx := min(m.sc(18), tl.minusR.Dy()-m.sc(6))
		drawStep(tl.minusR, "minus", minusOn, icPx)
		drawStep(tl.plusR, "plus", plusOn, icPx)
		return
	}

	// 1. Centered name header.
	nameFace := r.boardTextFace(opts, true, m.fontPx(18))
	if nameFace != nil {
		nf := r.fit(nameFace, name, tl.nameRect.Dx())
		r.text(nameFace, nf, tl.nameRect.Min.X+(tl.nameRect.Dx()-r.width(nameFace, nf))/2, textBaselineCenter(nameFace, tl.nameRect.Min.Y, tl.nameRect.Max.Y), th.Text)
	}

	// 2. Smooth 270° circular dial arc (when not compact).
	arcCol := color.RGBA{255, 128, 64, 255} // warm heating orange
	switch strings.ToLower(rec.State) {
	case "cool":
		arcCol = color.RGBA{56, 189, 248, 255}
	case "off", "unavailable", "unknown", "":
		arcCol = th.Sub
	}
	if !tl.compact {
		r.drawBoardArcSmooth(tl.dialCenter.X, tl.dialCenter.Y, tl.dialRadius, tl.dialStroke, 135, 405, th.Sub, 0.22)
		if hasTgt && maxT > minT {
			frac := clamp01((tgtTemp - minT) / (maxT - minT))
			if frac > 0.005 {
				r.drawBoardArcSmooth(tl.dialCenter.X, tl.dialCenter.Y, tl.dialRadius, tl.dialStroke, 135, 135+270*frac, arcCol, 0.95)
			}
		}
	}

	// 3. Target temperature centered inside the dial (auto-scaled 38→22px to never collide with arc).
	innerMaxW := tl.nameRect.Dx()
	if !tl.compact {
		innerMaxW = max(m.sc(52), int(math.Floor((tl.dialRadius-tl.dialStroke)*1.65)))
	}
	var bigFace font.Face
	for _, sz := range []int{38, 34, 30, 26, 22} {
		fc := r.boardTextFace(opts, true, m.fontPx(sz))
		if fc != nil && r.width(fc, mainTxt) <= innerMaxW {
			bigFace = fc
			break
		}
		bigFace = fc
	}
	if bigFace != nil {
		tw := r.width(bigFace, mainTxt)
		r.text(bigFace, mainTxt, tl.dialCenter.X-tw/2, textBaselineCenter(bigFace, tl.dialCenter.Y-m.sc(20), tl.dialCenter.Y+m.sc(20)), th.Text)
	}

	// 4. Dedicated full-width status line cleanly BELOW the dial arc.
	subFace := r.boardTextFace(opts, false, m.fontPx(16))
	if subFace != nil {
		lang := screenLang()
		stLower := strings.ToLower(strings.TrimSpace(rec.State))
		modeStr := ""
		if stLower != "" && stLower != "unavailable" && stLower != "unknown" {
			modeStr = boardClimateWord(lang, stLower)
		}
		sub := modeStr
		if ent == "" {
			sub = tr("board_select_entity")
		} else if hasCur && hasTgt {
			if modeStr != "" {
				sub = fmt.Sprintf(tr("board_now_temp_mode"), curTemp, modeStr)
			} else {
				sub = fmt.Sprintf(tr("board_now_temp"), curTemp)
			}
		} else if !hasCur && !hasTgt && modeStr == "" {
			sub = tr("board_unavailable")
		}
		sf := r.fit(subFace, sub, tl.statusRect.Dx())
		r.text(subFace, sf, tl.statusRect.Min.X+(tl.statusRect.Dx()-r.width(subFace, sf))/2, textBaselineCenter(subFace, tl.statusRect.Min.Y, tl.statusRect.Max.Y), th.Sub)
	}

	// 5. Centered pair of 44×44 circular stepper buttons (with disabled state at limits or no target).
	drawStep(tl.minusR, "minus", minusOn, m.sc(22))
	drawStep(tl.plusR, "plus", plusOn, m.sc(22))
}

// coverLayout computes non-overlapping header and 3-button control area for cover cards,
// or a compact horizontal strip inside short docks (dockRow == true).
type coverLayout struct {
	dockRow   bool
	nameRect  image.Rectangle
	stateRect image.Rectangle
	btnArea   image.Rectangle
}

func computeCoverLayout(b image.Rectangle, m boardMetrics) coverLayout {
	if b.Dy() < m.sc(96) {
		pad := m.sc(8)
		btnH := min(m.sc(38), max(m.sc(24), b.Dy()-pad))
		by := b.Min.Y + (b.Dy()-btnH)/2
		btnsW := min(b.Dx()-2*pad, max(m.sc(96), btnH*3+m.sc(12)))
		if b.Dx() < m.sc(180) {
			return coverLayout{
				dockRow: true,
				btnArea: image.Rect(b.Min.X+pad, by, b.Max.X-pad, by+btnH),
			}
		}
		btnX := b.Max.X - pad - btnsW
		textMaxX := max(b.Min.X+pad, btnX-m.sc(8))
		mid := (b.Min.Y + b.Max.Y) / 2
		return coverLayout{
			dockRow:   true,
			nameRect:  image.Rect(b.Min.X+pad, b.Min.Y+m.sc(2), textMaxX, mid),
			stateRect: image.Rect(b.Min.X+pad, mid, textMaxX, b.Max.Y-m.sc(2)),
			btnArea:   image.Rect(btnX, by, b.Max.X-pad, by+btnH),
		}
	}
	pad := m.sc(12)
	btnH := min(m.touchMin(), max(m.sc(34), b.Dy()-pad*2-m.sc(54)))
	btnY := b.Max.Y - pad - btnH
	return coverLayout{
		nameRect:  image.Rect(b.Min.X+pad, b.Min.Y+pad, b.Max.X-pad, b.Min.Y+pad+m.sc(26)),
		stateRect: image.Rect(b.Min.X+pad, b.Min.Y+pad+m.sc(28), b.Max.X-pad, min(btnY-m.sc(8), b.Min.Y+pad+m.sc(48))),
		btnArea:   image.Rect(b.Min.X+pad, btnY, b.Max.X-pad, b.Max.Y-pad),
	}
}

func (r *paint) drawBoardCover(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	ent := strAny(item.Raw, "entity")
	name := boardEntityName(item.Raw, ent, opts.States)
	stateStr := boardEntityStateText(ent, opts.States)
	cl := computeCoverLayout(b, m)

	namePx, subPx := 20, 16
	if cl.dockRow {
		namePx, subPx = 15, 13
	}
	nameFace := r.boardTextFace(opts, true, m.fontPx(namePx))
	subFace := r.boardTextFace(opts, false, m.fontPx(subPx))
	if nameFace != nil && !cl.nameRect.Empty() {
		r.text(nameFace, r.fit(nameFace, name, cl.nameRect.Dx()), cl.nameRect.Min.X, textBaselineCenter(nameFace, cl.nameRect.Min.Y, cl.nameRect.Max.Y), th.Text)
	}
	if subFace != nil && cl.stateRect.Dy() >= m.sc(12) && !cl.stateRect.Empty() {
		r.text(subFace, r.fit(subFace, stateStr, cl.stateRect.Dx()), cl.stateRect.Min.X, textBaselineCenter(subFace, cl.stateRect.Min.Y, cl.stateRect.Max.Y), th.Sub)
	}
	r.drawInlineCoverButtons(cl.btnArea, ent, m, th, opts)
}

type boardCoverButtonSpec struct {
	icon  string
	label string
	rect  image.Rectangle
	tile  dashTile
}

func coverButtonSpecs(area image.Rectangle, ent string, m boardMetrics) []boardCoverButtonSpec {
	if area.Empty() {
		return nil
	}
	gap := m.sc(8)
	bw := (area.Dx() - 2*gap) / 3
	if bw < m.sc(24) {
		gap = m.sc(4)
		bw = max(1, (area.Dx()-2*gap)/3)
	}
	btns := []struct {
		icon  string
		label string
		svc   string
	}{
		{"arrow-up", tr("board_cover_open"), "cover.open_cover"},
		{"stop", tr("board_cover_stop"), "cover.stop_cover"},
		{"arrow-down", tr("board_cover_close"), "cover.close_cover"},
	}
	out := make([]boardCoverButtonSpec, 0, 3)
	for i, bt := range btns {
		x0 := area.Min.X + i*(bw+gap)
		x1 := x0 + bw
		if i == len(btns)-1 {
			x1 = area.Max.X // absorb integer rounding on last button
		}
		br := image.Rect(x0, area.Min.Y, max(x0+1, x1), area.Max.Y)
		spec := boardCoverButtonSpec{icon: bt.icon, label: bt.label, rect: br}
		if ent != "" {
			spec.tile = dashTile{
				r:      br,
				entity: ent,
				action: &dashboard.Action{Entity: ent, Service: bt.svc, Data: map[string]any{"entity_id": ent}},
			}
		}
		out = append(out, spec)
	}
	return out
}

func (r *paint) drawInlineCoverButtons(area image.Rectangle, ent string, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	specs := coverButtonSpecs(area, ent, m)
	rad := float64(min(m.sc(12), min(area.Dx(), area.Dy())/3))
	lblFace := r.boardTextFace(opts, true, m.fontPx(15))
	icPx := min(m.sc(22), max(m.sc(14), area.Dy()-m.sc(8)))
	// Uniform labeling policy: show text labels on all 3 buttons only if ALL 3 fit cleanly.
	allLabelsFit := lblFace != nil && area.Dy() >= m.sc(32)
	if allLabelsFit {
		for _, bt := range specs {
			tot := icPx + m.sc(5) + r.width(lblFace, bt.label)
			if tot > bt.rect.Dx()-m.sc(10) {
				allLabelsFit = false
				break
			}
		}
	}
	for _, bt := range specs {
		r.roundBlend(bt.rect, rad, th.Sub, 0.20)
		if allLabelsFit {
			lw := r.width(lblFace, bt.label)
			tot := icPx + m.sc(5) + lw
			sx := bt.rect.Min.X + (bt.rect.Dx()-tot)/2
			icR := image.Rect(sx, bt.rect.Min.Y, sx+icPx, bt.rect.Max.Y)
			r.boardIconInPx(opts, bt.icon, icR, icPx, th.Text)
			r.text(lblFace, bt.label, sx+icPx+m.sc(5), textBaselineCenter(lblFace, bt.rect.Min.Y, bt.rect.Max.Y), th.Text)
			continue
		}
		r.boardIconInPx(opts, bt.icon, bt.rect, icPx, th.Text)
	}
}

func (r *paint) drawBoardButton(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	ent := dashdoc.CardEntityID(item.Raw)
	name := boardEntityName(item.Raw, ent, opts.States)
	icon := boardEntityIcon(item.Raw, ent, opts.States)
	icCol := th.Text
	if item.Active {
		icCol = item.ActiveColor
	}
	face := r.boardTextFace(opts, true, m.fontPx(16))
	if b.Dy() < m.sc(52) || name == "" || face == nil {
		r.boardIconInPx(opts, trimMDI(icon), b, min(m.sc(26), b.Dy()-m.sc(8)), icCol)
		return
	}
	icSz := m.sc(30)
	gap := m.sc(6)
	totH := icSz + gap + m.sc(22)
	top := b.Min.Y + (b.Dy()-totH)/2
	icR := image.Rect(b.Min.X, top, b.Max.X, top+icSz)
	r.boardIconInPx(opts, trimMDI(icon), icR, icSz, icCol)
	lbl := r.fit(face, name, b.Dx()-m.sc(14))
	r.text(face, lbl, b.Min.X+(b.Dx()-r.width(face, lbl))/2, textBaselineCenter(face, icR.Max.Y+gap, icR.Max.Y+gap+m.sc(22)), th.Text)
}

func (r *paint) drawBoardSensor(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	ent := strAny(item.Raw, "entity")
	name := boardEntityName(item.Raw, ent, opts.States)
	val := boardEntityStateText(ent, opts.States)
	icon := boardEntityIcon(item.Raw, ent, opts.States)
	pad := m.sc(14)

	icSz := m.sc(24)
	icR := image.Rect(b.Max.X-pad-icSz, b.Min.Y+pad, b.Max.X-pad, b.Min.Y+pad+icSz)
	r.boardIconInPx(opts, trimMDI(icon), icR, icSz, th.Accent)

	subFace := r.boardTextFace(opts, false, m.fontPx(16))
	valFace := r.boardTextFace(opts, true, m.fontPx(34))
	mid := (b.Min.Y + b.Max.Y) / 2
	if subFace != nil {
		r.text(subFace, r.fit(subFace, name, b.Dx()-2*pad-icSz-m.sc(8)), b.Min.X+pad, textBaselineCenter(subFace, mid-m.sc(32), mid-m.sc(8)), th.Sub)
	}
	if valFace != nil {
		r.text(valFace, r.fit(valFace, val, b.Dx()-2*pad), b.Min.X+pad, textBaselineCenter(valFace, mid-m.sc(2), mid+m.sc(36)), th.Text)
	}
}

func (r *paint) drawBoardMiniGraph(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	ent := strAny(item.Raw, "entity")
	name := boardEntityName(item.Raw, ent, opts.States)
	val := boardEntityStateText(ent, opts.States)
	pad := m.sc(14)

	subFace := r.boardTextFace(opts, false, m.fontPx(16))
	valFace := r.boardTextFace(opts, true, m.fontPx(28))
	if subFace != nil {
		r.text(subFace, r.fit(subFace, name, b.Dx()-2*pad), b.Min.X+pad, textBaselineCenter(subFace, b.Min.Y+pad, b.Min.Y+pad+m.sc(22)), th.Sub)
	}
	if valFace != nil {
		r.text(valFace, r.fit(valFace, val, b.Dx()-2*pad), b.Min.X+pad, textBaselineCenter(valFace, b.Min.Y+pad+m.sc(24), b.Min.Y+pad+m.sc(56)), th.Text)
	}

	pts := boards.Get().History(ent)
	plot := image.Rect(b.Min.X+pad, b.Min.Y+pad+m.sc(60), b.Max.X-pad, b.Max.Y-pad)
	if len(pts) < 2 || plot.Dx() <= 12 || plot.Dy() <= 16 {
		if subFace != nil && plot.Dy() >= m.sc(20) {
			msg := tr("board_collecting_history")
			r.text(subFace, msg, plot.Min.X+(plot.Dx()-r.width(subFace, msg))/2, textBaselineCenter(subFace, plot.Min.Y, plot.Max.Y), th.Sub)
		}
		return
	}
	lo, hi := pts[0].Value, pts[0].Value
	for _, p := range pts {
		lo = min(lo, p.Value)
		hi = max(hi, p.Value)
	}
	if hi-lo < 1e-6 {
		hi = lo + 1
	}
	lineCol := th.Accent
	if item.ActiveColor.A > 0 {
		lineCol = item.ActiveColor
	}
	prevX, prevY := 0, 0
	for i, p := range pts {
		px := plot.Min.X + i*(plot.Dx()-1)/(len(pts)-1)
		frac := (p.Value - lo) / (hi - lo)
		py := plot.Max.Y - int(math.Round(frac*float64(plot.Dy()-4))) - 2
		if i > 0 {
			startX := prevX
			if i > 1 && px > prevX {
				startX = prevX + 1
			}
			for x := startX; x <= px; x++ {
				t := 0.0
				if px > prevX {
					t = float64(x-prevX) / float64(px-prevX)
				}
				y := int(math.Round(float64(prevY)*(1-t) + float64(py)*t))
				r.blendSpanVert(x, y, plot.Max.Y, lineCol, 0.13)
			}
			r.drawLineAA(prevX, prevY, px, py, lineCol, max(2, m.sc(2)))
		}
		prevX, prevY = px, py
	}
}

func (r *paint) drawBoardClockWeather(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	pad := m.sc(16)
	ent := strAny(item.Raw, "entity")
	tempEnt := strAny(item.Raw, "temperature_sensor")
	rec := opts.States[ent]

	clockFace := r.boardTextFace(opts, true, m.fontPx(52))
	dateFace := r.boardTextFace(opts, false, m.fontPx(18))
	tempFace := r.boardTextFace(opts, true, m.fontPx(34))
	subFace := r.boardTextFace(opts, false, m.fontPx(15))

	lang := screenLang()
	clockStr := opts.Now.Format("15:04")
	dateStr := locale.Weekday(opts.Now, lang) + ", " + locale.MonthDay(opts.Now, lang)

	cond := rec.State
	if cond == "" {
		cond = "partlycloudy"
	}
	tempStr := ""
	if tempEnt != "" {
		tempStr = boardEntityStateText(tempEnt, opts.States)
	}
	if tempStr == "" {
		if tv, ok := toFloatAny(rec.Attributes["temperature"]); ok {
			tempStr = fmt.Sprintf("%.0f°", tv)
		}
	}

	clockH := m.sc(52)
	if clockFace != nil {
		clockH = max(clockH, clockFace.Metrics().Height.Ceil())
		r.text(clockFace, clockStr, b.Min.X+pad, textBaselineCenter(clockFace, b.Min.Y+pad, b.Min.Y+pad+clockH), th.Text)
	}
	if dateFace != nil {
		dateH := max(m.sc(22), dateFace.Metrics().Height.Ceil())
		dateY := b.Min.Y + pad + clockH + m.sc(4)
		r.text(dateFace, r.fit(dateFace, dateStr, max(m.sc(120), b.Dx()*58/100)), b.Min.X+pad, textBaselineCenter(dateFace, dateY, dateY+dateH), th.Sub)
	}

	icSz := m.sc(42)
	icR := image.Rect(b.Max.X-pad-icSz, b.Min.Y+pad+m.sc(4), b.Max.X-pad, b.Min.Y+pad+m.sc(4)+icSz)
	r.boardIconInPx(opts, dashboard.WeatherIcon(cond), icR, icSz, th.Accent)
	if tempFace != nil && tempStr != "" {
		tw := r.width(tempFace, tempStr)
		r.text(tempFace, tempStr, icR.Min.X-m.sc(10)-tw, textBaselineCenter(tempFace, icR.Min.Y, icR.Max.Y), th.Text)
	}

	maxRows := 4
	if fr, ok := toFloatAny(item.Raw["forecast_rows"]); ok {
		maxRows = int(fr)
	}
	days := boards.Get().Forecast(ent)
	if maxRows > 0 && len(days) > 0 && b.Dy() >= m.sc(148) {
		n := min(len(days), min(maxRows, max(1, (b.Dx()-2*pad)/max(1, m.sc(84)))))
		colW := (b.Dx() - 2*pad) / n
		fy := b.Max.Y - pad - m.sc(42)
		for i := 0; i < n; i++ {
			fx := b.Min.X + pad + i*colW
			d := days[i]
			if subFace != nil {
				r.text(subFace, locale.ShortWeekday(d.When, lang), fx, textBaselineCenter(subFace, fy, fy+m.sc(18)), th.Sub)
				r.text(subFace, r.fit(subFace, fmt.Sprintf("%.0f°/%.0f°", d.High, d.Low), colW-m.sc(4)), fx, textBaselineCenter(subFace, fy+m.sc(20), fy+m.sc(40)), th.Text)
			}
		}
	}
}

func (r *paint) drawBoardClock(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	showSec, _ := item.Raw["show_seconds"].(bool)
	showDate := true
	if v, ok := item.Raw["show_date"].(bool); ok {
		showDate = v
	}
	fmtStr := "15:04"
	if showSec {
		fmtStr = "15:04:05"
	}
	txt := opts.Now.Format(fmtStr)
	var clockFace font.Face
	for _, sz := range []int{52, 44, 36, 28, 22} {
		fc := r.boardTextFace(opts, true, m.fontPx(sz))
		if fc != nil && r.width(fc, txt) <= b.Dx()-m.sc(16) {
			clockFace = fc
			break
		}
		clockFace = fc
	}
	if !showDate {
		if clockFace != nil {
			r.text(clockFace, txt, b.Min.X+(b.Dx()-r.width(clockFace, txt))/2, textBaselineCenter(clockFace, b.Min.Y, b.Max.Y), th.Text)
		}
		return
	}
	df := r.boardTextFace(opts, false, m.fontPx(17))
	clockH := m.sc(36)
	if clockFace != nil {
		clockH = max(m.sc(24), clockFace.Metrics().Height.Ceil())
	}
	dateH := m.sc(18)
	if df != nil {
		dateH = max(m.sc(16), df.Metrics().Height.Ceil())
	}
	gapH := m.sc(4)
	totH := clockH + gapH + dateH
	topY := b.Min.Y + (b.Dy()-totH)/2
	if clockFace != nil {
		r.text(clockFace, txt, b.Min.X+(b.Dx()-r.width(clockFace, txt))/2, textBaselineCenter(clockFace, topY, topY+clockH), th.Text)
	}
	if df != nil {
		lang := screenLang()
		ds := locale.ShortWeekday(opts.Now, lang) + ", " + locale.MonthDay(opts.Now, lang)
		fitDS := r.fit(df, ds, b.Dx()-m.sc(16))
		r.text(df, fitDS, b.Min.X+(b.Dx()-r.width(df, fitDS))/2, textBaselineCenter(df, topY+clockH+gapH, topY+totH), th.Sub)
	}
}

type boardMediaBtnSpec struct {
	icon    string
	link    string
	action  *dashboard.Action
	primary bool
	rect    image.Rectangle
}

func miniMediaButtonSpecs(b image.Rectangle, item boardCardItem, states map[string]boards.EntityRecord, m boardMetrics) []boardMediaBtnSpec {
	pad := m.sc(14)
	btnSz := min(m.touchMin(), max(m.sc(36), b.Dy()/2-pad))
	by := b.Max.Y - pad - btnSz
	artSz := min(m.sc(60), max(m.sc(38), by-b.Min.Y-pad-m.sc(8)))
	startX := b.Min.X + pad + artSz + m.sc(14)
	if b.Dx() < m.sc(250) {
		startX = b.Min.X + pad
	}
	gap := m.sc(10)
	ent := strAny(item.Raw, "entity")
	playIcon := "play"
	if ent != "" {
		if strings.EqualFold(states[ent].State, "playing") {
			playIcon = "pause"
		}
		svcs := []struct {
			icon    string
			svc     string
			primary bool
		}{
			{"skip-previous", "media_player.media_previous_track", false},
			{playIcon, "media_player.media_play_pause", true},
			{"skip-next", "media_player.media_next_track", false},
		}
		out := make([]boardMediaBtnSpec, 0, 3)
		for i, c := range svcs {
			cr := image.Rect(startX+i*(btnSz+gap), by, startX+i*(btnSz+gap)+btnSz, by+btnSz)
			out = append(out, boardMediaBtnSpec{
				icon:    c.icon,
				action:  &dashboard.Action{Entity: ent, Service: c.svc, Data: map[string]any{"entity_id": ent}},
				primary: c.primary,
				rect:    cr,
			})
		}
		return out
	}

	playing, paused := media.Get().Playing()
	if playing && !paused {
		playIcon = "pause"
	}
	ctrls := []struct {
		icon    string
		link    string
		primary bool
	}{
		{"skip-previous", "techo5://player/previous", false},
		{playIcon, "techo5://player/toggle", true},
		{"skip-next", "techo5://player/next", false},
	}
	out := make([]boardMediaBtnSpec, 0, 3)
	for i, c := range ctrls {
		cr := image.Rect(startX+i*(btnSz+gap), by, startX+i*(btnSz+gap)+btnSz, by+btnSz)
		out = append(out, boardMediaBtnSpec{icon: c.icon, link: c.link, primary: c.primary, rect: cr})
	}
	return out
}

func (r *paint) drawBoardMiniMedia(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	pad := m.sc(14)
	ent := strAny(item.Raw, "entity")
	var title, artist string
	if ent != "" {
		rec := opts.States[ent]
		title = strAny(rec.Attributes, "media_title")
		artist = strAny(rec.Attributes, "media_artist")
		if artist == "" {
			artist = strAny(rec.Attributes, "app_name")
		}
		playerName := boardEntityName(item.Raw, ent, opts.States)
		if title == "" {
			title = playerName
			st := boardEntityStateText(ent, opts.States)
			if st != "" && artist == "" {
				artist = st
			}
		} else if artist == "" && playerName != "" {
			artist = playerName
		}
	} else {
		mm := media.Get()
		title, artist, _ = mm.Track()
		if title == "" {
			title = firstStrCard(item.Raw, "name")
			if title == "" {
				title = tr("board_nothing_playing")
			}
		}
	}

	specs := miniMediaButtonSpecs(b, item, opts.States, m)
	btnTop := b.Max.Y - pad - m.touchMin()
	if len(specs) > 0 {
		btnTop = specs[0].rect.Min.Y
	}
	artSz := min(m.sc(60), max(m.sc(38), btnTop-b.Min.Y-pad-m.sc(8)))
	artR := image.Rect(b.Min.X+pad, b.Min.Y+pad, b.Min.X+pad+artSz, b.Min.Y+pad+artSz)
	r.roundBlend(artR, float64(m.sc(12)), th.Accent, 0.22)
	r.boardIconInPx(opts, "music", artR, m.sc(28), th.Accent)

	tx := artR.Max.X + m.sc(14)
	tw := max(20, b.Max.X-tx-pad)
	nameFace := r.boardTextFace(opts, true, m.fontPx(20))
	subFace := r.boardTextFace(opts, false, m.fontPx(16))
	if artist == "" {
		if nameFace != nil {
			r.text(nameFace, r.fit(nameFace, title, tw), tx, textBaselineCenter(nameFace, artR.Min.Y, artR.Max.Y), th.Text)
		}
	} else {
		mid := (artR.Min.Y + artR.Max.Y) / 2
		if nameFace != nil {
			r.text(nameFace, r.fit(nameFace, title, tw), tx, textBaselineCenter(nameFace, mid-m.sc(24), mid+m.sc(1)), th.Text)
		}
		if subFace != nil {
			r.text(subFace, r.fit(subFace, artist, tw), tx, textBaselineCenter(subFace, mid+m.sc(3), mid+m.sc(24)), th.Sub)
		}
	}

	unavail := false
	if ent != "" {
		st := strings.ToLower(opts.States[ent].State)
		unavail = st == "" || st == "unavailable" || st == "unknown"
	}
	for _, c := range specs {
		bg, a, fg := th.Sub, 0.20, th.Text
		if c.primary {
			if unavail {
				bg, a, fg = th.Sub, 0.14, th.Sub
			} else {
				bg, a, fg = th.Accent, 0.88, boardOnColor(th.Accent)
			}
		} else if unavail {
			bg, a, fg = th.Sub, 0.10, th.Sub
		}
		r.roundBlend(c.rect, float64(c.rect.Dx())/2, bg, a)
		r.boardIconInPx(opts, c.icon, c.rect, m.sc(22), fg)
	}
}

type boardNavPillSpec struct {
	path  string
	title string
	icon  string
	rect  image.Rectangle
}

func navigationPillSpecs(b image.Rectangle, item boardCardItem, plan *boardPlan, m boardMetrics) []boardNavPillSpec {
	viewsRaw, _ := item.Raw["views"].([]any)
	type navEntry struct {
		path  string
		title string
		icon  string
	}
	var entries []navEntry
	for _, raw := range viewsRaw {
		switch rv := raw.(type) {
		case string:
			entries = append(entries, navEntry{path: rv, title: strings.Title(rv), icon: "view-dashboard"})
		case map[string]any:
			p := firstStrCard(rv, "path", "view")
			t := firstStrCard(rv, "title", "name")
			if t == "" {
				t = strings.Title(p)
			}
			ic := strAny(rv, "icon")
			if ic == "" {
				ic = "view-dashboard"
			}
			entries = append(entries, navEntry{path: p, title: t, icon: ic})
		}
	}
	// If views list is empty, auto-populate from all views in the dashboard so new navigation cards work immediately.
	if len(entries) == 0 && plan != nil && plan.Doc != nil {
		for _, v := range plan.Doc.Views() {
			ic := v.Icon()
			if ic == "" {
				ic = "view-dashboard"
			}
			entries = append(entries, navEntry{path: v.Path(), title: v.Title(), icon: ic})
		}
	}
	if len(entries) == 0 {
		return nil
	}
	inset := m.sc(2)
	inner := b.Inset(inset)
	if inner.Empty() {
		inner = b
	}
	horiz := inner.Dx() >= inner.Dy()
	gap := m.sc(6)
	out := make([]boardNavPillSpec, 0, len(entries))
	for i, e := range entries {
		var pr image.Rectangle
		if horiz {
			pw := (inner.Dx() - gap*(len(entries)-1)) / len(entries)
			x0 := inner.Min.X + i*(pw+gap)
			x1 := x0 + pw
			if i == len(entries)-1 {
				x1 = inner.Max.X
			}
			pr = image.Rect(x0, inner.Min.Y, max(x0+1, x1), inner.Max.Y)
		} else {
			ph := (inner.Dy() - gap*(len(entries)-1)) / len(entries)
			y0 := inner.Min.Y + i*(ph+gap)
			y1 := y0 + ph
			if i == len(entries)-1 {
				y1 = inner.Max.Y
			}
			pr = image.Rect(inner.Min.X, y0, inner.Max.X, max(y0+1, y1))
		}
		out = append(out, boardNavPillSpec{path: e.path, title: e.title, icon: e.icon, rect: pr})
	}
	return out
}

func (r *paint) drawBoardNavigation(b image.Rectangle, item boardCardItem, plan *boardPlan, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	specs := navigationPillSpecs(b, item, plan, m)
	if len(specs) == 0 {
		return
	}
	face := r.boardTextFace(opts, true, m.fontPx(17))
	activeView := ""
	if plan != nil {
		activeView = plan.ViewPath
	} else {
		_, activeView = boards.Get().Active()
	}
	icPx := m.sc(22)

	for _, e := range specs {
		pr := e.rect
		isActive := e.path == activeView
		if isActive {
			r.roundBlend(pr, float64(min(pr.Dx(), pr.Dy()))/2, th.Accent, 0.28)
		}
		col := th.Sub
		if isActive {
			col = th.Text
		}
		if face != nil && pr.Dx() >= m.sc(76) {
			lbl := r.fit(face, e.title, pr.Dx()-icPx-m.sc(20))
			tw := r.width(face, lbl)
			tot := icPx + m.sc(6) + tw
			sx := pr.Min.X + (pr.Dx()-tot)/2
			icR := image.Rect(sx, pr.Min.Y, sx+icPx, pr.Max.Y)
			r.boardIconInPx(opts, trimMDI(e.icon), icR, icPx, col)
			r.text(face, lbl, sx+icPx+m.sc(6), textBaselineCenter(face, pr.Min.Y, pr.Max.Y), col)
		} else {
			r.boardIconInPx(opts, trimMDI(e.icon), pr, icPx, col)
		}
	}
}

func (r *paint) drawBoardBadges(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	rows, _ := item.Raw["entities"].([]any)
	face := r.boardTextFace(opts, true, m.fontPx(15))
	pad := m.sc(9)
	gap := m.sc(8)
	chipH := min(b.Dy()-pad, m.sc(36))
	x, y := b.Min.X+pad, b.Min.Y+(b.Dy()-chipH)/2
	if b.Dy() >= chipH*2+gap+pad*2 {
		y = b.Min.Y + pad
	}
	var labels []string
	for _, raw := range rows {
		var ent string
		var rm map[string]any
		switch rv := raw.(type) {
		case string:
			ent = rv
		case map[string]any:
			rm = rv
			ent = strAny(rv, "entity")
		}
		if ent == "" {
			continue
		}
		nm := boardEntityName(rm, ent, opts.States)
		st := boardEntityStateText(ent, opts.States)
		if st != "" {
			labels = append(labels, nm+": "+st)
		} else {
			labels = append(labels, nm)
		}
	}
	for i, lbl := range labels {
		w := m.sc(24)
		if face != nil {
			w += r.width(face, lbl)
		}
		maxW := b.Dx() - 2*pad
		if w > maxW {
			w = maxW
		}
		if x+w > b.Max.X-pad {
			x = b.Min.X + pad
			y += chipH + gap
			if y+chipH > b.Max.Y-pad/2 {
				// Show a "+N" overflow indicator if remaining badges don't fit.
				rem := len(labels) - i
				if rem > 0 {
					ov := fmt.Sprintf("+%d", rem)
					ow := m.sc(22)
					if face != nil {
						ow += r.width(face, ov)
					}
					oy := y - chipH - gap
					ox := max(b.Min.X+pad, b.Max.X-pad-ow)
					or := image.Rect(ox, oy, min(b.Max.X-pad, ox+ow), oy+chipH)
					r.roundBlend(or, float64(chipH)/2, th.Sub, 0.32)
					if face != nil {
						r.text(face, ov, or.Min.X+(or.Dx()-r.width(face, ov))/2, textBaselineCenter(face, or.Min.Y, or.Max.Y), th.Text)
					}
				}
				break
			}
		}
		cr := image.Rect(x, y, x+w, y+chipH)
		r.roundBlend(cr, float64(chipH)/2, th.Accent, 0.20)
		if face != nil {
			r.text(face, r.fit(face, lbl, cr.Dx()-m.sc(16)), cr.Min.X+m.sc(10), textBaselineCenter(face, cr.Min.Y, cr.Max.Y), th.Text)
		}
		x += w + gap
	}
}

type boardEntityItemSpec struct {
	ent  string
	raw  map[string]any
	name string
	rect image.Rectangle
}

func entitiesRowSpecs(b image.Rectangle, item boardCardItem, m boardMetrics, states map[string]boards.EntityRecord) []boardEntityItemSpec {
	pad := m.sc(12)
	y := b.Min.Y + pad
	if title := strAny(item.Raw, "title"); title != "" {
		y += m.sc(32)
	}
	rows, _ := item.Raw["entities"].([]any)
	rowH := max(m.sc(46), m.touchMin())
	out := make([]boardEntityItemSpec, 0, len(rows))
	for _, raw := range rows {
		var ent string
		var rm map[string]any
		switch rv := raw.(type) {
		case string:
			ent = rv
		case map[string]any:
			rm = rv
			ent = strAny(rv, "entity")
		}
		if ent == "" || y+rowH/2 > b.Max.Y {
			continue
		}
		rr := image.Rect(b.Min.X+pad, y, b.Max.X-pad, min(y+rowH, b.Max.Y))
		out = append(out, boardEntityItemSpec{
			ent:  ent,
			raw:  rm,
			name: boardEntityName(rm, ent, states),
			rect: rr,
		})
		y += rowH
	}
	return out
}

func (r *paint) drawBoardEntities(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	pad := m.sc(12)
	if title := strAny(item.Raw, "title"); title != "" {
		tf := r.boardTextFace(opts, true, m.fontPx(19))
		if tf != nil {
			r.text(tf, r.fit(tf, title, b.Dx()-2*pad), b.Min.X+pad, textBaselineCenter(tf, b.Min.Y+pad, b.Min.Y+pad+m.sc(26)), th.Text)
		}
	}
	rowFace := r.boardTextFace(opts, false, m.fontPx(17))
	valFace := r.boardTextFace(opts, false, m.fontPx(16))
	icPx := m.sc(22)
	for _, row := range entitiesRowSpecs(b, item, m, opts.States) {
		rr := row.rect
		st := boardEntityStateText(row.ent, opts.States)
		ic := boardEntityIcon(row.raw, row.ent, opts.States)
		icR := image.Rect(rr.Min.X, rr.Min.Y, rr.Min.X+icPx, rr.Max.Y)
		r.boardIconInPx(opts, trimMDI(ic), icR, icPx, th.Accent)
		vw := 0
		if valFace != nil && st != "" {
			stFit := r.fit(valFace, st, rr.Dx()*45/100)
			vw = r.width(valFace, stFit)
			r.text(valFace, stFit, rr.Max.X-vw, textBaselineCenter(valFace, rr.Min.Y, rr.Max.Y), th.Sub)
		}
		if rowFace != nil {
			nameX := rr.Min.X + icPx + m.sc(10)
			nameW := max(20, rr.Max.X-vw-m.sc(8)-nameX)
			r.text(rowFace, r.fit(rowFace, row.name, nameW), nameX, textBaselineCenter(rowFace, rr.Min.Y, rr.Max.Y), th.Text)
		}
	}
}

func glanceCellSpecs(b image.Rectangle, item boardCardItem, m boardMetrics, states map[string]boards.EntityRecord) []boardEntityItemSpec {
	pad := m.sc(12)
	y := b.Min.Y + pad
	if title := strAny(item.Raw, "title"); title != "" {
		y += m.sc(28)
	}
	rows, _ := item.Raw["entities"].([]any)
	if len(rows) == 0 {
		return nil
	}
	cols := max(1, min(len(rows), max(1, (b.Dx()-2*pad)/max(1, m.sc(90)))))
	cols = min(cols, 4)
	cw := (b.Dx() - 2*pad) / cols
	ch := m.sc(72)
	out := make([]boardEntityItemSpec, 0, len(rows))
	for i, raw := range rows {
		var ent string
		var rm map[string]any
		switch rv := raw.(type) {
		case string:
			ent = rv
		case map[string]any:
			rm = rv
			ent = strAny(rv, "entity")
		}
		cx := b.Min.X + pad + (i%cols)*cw
		cy := y + (i/cols)*ch
		out = append(out, boardEntityItemSpec{
			ent:  ent,
			raw:  rm,
			name: boardEntityName(rm, ent, states),
			rect: image.Rect(cx, cy, cx+cw, cy+ch),
		})
	}
	return out
}

func (r *paint) drawBoardGlance(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	pad := m.sc(12)
	if title := strAny(item.Raw, "title"); title != "" {
		tf := r.boardTextFace(opts, true, m.fontPx(18))
		if tf != nil {
			r.text(tf, r.fit(tf, title, b.Dx()-2*pad), b.Min.X+pad, textBaselineCenter(tf, b.Min.Y+pad, b.Min.Y+pad+m.sc(24)), th.Sub)
		}
	}
	nf := r.boardTextFace(opts, false, m.fontPx(14))
	vf := r.boardTextFace(opts, true, m.fontPx(17))
	for _, cell := range glanceCellSpecs(b, item, m, opts.States) {
		cx, cy, cw := cell.rect.Min.X, cell.rect.Min.Y, cell.rect.Dx()
		ic := boardEntityIcon(cell.raw, cell.ent, opts.States)
		r.boardIconInPx(opts, trimMDI(ic), image.Rect(cx, cy, cx+cw, cy+m.sc(30)), m.sc(24), th.Accent)
		st := boardEntityStateText(cell.ent, opts.States)
		if nf != nil {
			s := r.fit(nf, cell.name, cw-m.sc(6))
			r.text(nf, s, cx+(cw-r.width(nf, s))/2, textBaselineCenter(nf, cy+m.sc(32), cy+m.sc(50)), th.Sub)
		}
		if vf != nil {
			s := r.fit(vf, st, cw-m.sc(6))
			r.text(vf, s, cx+(cw-r.width(vf, s))/2, textBaselineCenter(vf, cy+m.sc(52), cy+m.sc(74)), th.Text)
		}
	}
}

func (r *paint) drawBoardPicture(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	ent := strAny(item.Raw, "entity")
	name := boardEntityName(item.Raw, ent, opts.States)
	pad := m.sc(8)
	barH := m.sc(34)
	picArea := image.Rect(b.Min.X, b.Min.Y, b.Max.X, max(b.Min.Y+1, b.Max.Y-barH-pad))
	r.boardIconInPx(opts, "camera", picArea, m.sc(36), th.Sub)
	bar := image.Rect(b.Min.X+pad, b.Max.Y-barH-pad, b.Max.X-pad, b.Max.Y-pad)
	r.roundBlend(bar, float64(m.sc(10)), color.RGBA{0, 0, 0, 255}, 0.48)
	face := r.boardTextFace(opts, true, m.fontPx(15))
	if face != nil && name != "" {
		r.text(face, r.fit(face, name, bar.Dx()-m.sc(20)), bar.Min.X+m.sc(10), textBaselineCenter(face, bar.Min.Y, bar.Max.Y), color.RGBA{245, 248, 252, 255})
	}
}

func (r *paint) drawBoardMarkdown(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	pad := m.sc(14)
	y := b.Min.Y + pad
	if title := strAny(item.Raw, "title"); title != "" {
		tf := r.boardTextFace(opts, true, m.fontPx(20))
		if tf != nil {
			r.text(tf, r.fit(tf, title, b.Dx()-2*pad), b.Min.X+pad, textBaselineCenter(tf, y, y+m.sc(26)), th.Text)
		}
		y += m.sc(32)
	}
	content := resolveBoardTemplateText(strAny(item.Raw, "content"))
	face := r.boardTextFace(opts, false, m.fontPx(16))
	if face == nil {
		return
	}
	lineH := m.sc(24)
	for _, para := range strings.Split(content, "\n") {
		para = strings.TrimSpace(strings.TrimLeft(para, "#-* "))
		if para == "" {
			y += m.sc(8)
			continue
		}
		for _, line := range r.wrapLines(face, para, b.Dx()-2*pad) {
			if y+lineH > b.Max.Y-pad/2 {
				return
			}
			r.text(face, line, b.Min.X+pad, textBaselineCenter(face, y, y+lineH), th.Text)
			y += lineH
		}
	}
}

func (r *paint) drawBoardTemplate(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	primary := resolveBoardTemplateText(strAny(item.Raw, "primary"))
	secondary := resolveBoardTemplateText(strAny(item.Raw, "secondary"))
	icon := resolveBoardTemplateText(strAny(item.Raw, "icon"))
	pad := m.sc(14)
	tx := b.Min.X + pad
	if icon != "" {
		icSz := m.sc(24)
		r.boardIconInPx(opts, trimMDI(icon), image.Rect(tx, b.Min.Y, tx+icSz, b.Max.Y), icSz, th.Accent)
		tx += icSz + m.sc(10)
	}
	pf := r.boardTextFace(opts, true, m.fontPx(19))
	sf := r.boardTextFace(opts, false, m.fontPx(15))
	if secondary == "" {
		if pf != nil {
			r.text(pf, r.fit(pf, primary, b.Max.X-tx-pad), tx, textBaselineCenter(pf, b.Min.Y, b.Max.Y), th.Text)
		}
		return
	}
	mid := (b.Min.Y + b.Max.Y) / 2
	if pf != nil {
		r.text(pf, r.fit(pf, primary, b.Max.X-tx-pad), tx, textBaselineCenter(pf, mid-m.sc(24), mid+m.sc(1)), th.Text)
	}
	if sf != nil {
		r.text(sf, r.fit(sf, secondary, b.Max.X-tx-pad), tx, textBaselineCenter(sf, mid+m.sc(3), mid+m.sc(24)), th.Sub)
	}
}

func (r *paint) drawBoardUnknown(b image.Rectangle, item boardCardItem, m boardMetrics, th boardTheme, opts boardRenderOpts) {
	face := r.boardTextFace(opts, true, m.fontPx(14))
	if face != nil {
		lbl := r.fit(face, item.Type, b.Dx()-m.sc(16))
		r.text(face, lbl, b.Min.X+(b.Dx()-r.width(face, lbl))/2, textBaselineCenter(face, b.Min.Y, b.Max.Y), th.Sub)
	}
}

// --- Smooth Graphics Primitives ---

func (r *paint) drawCapsuleBar(bar image.Rectangle, frac float64, accent color.RGBA, th boardTheme) {
	rad := float64(bar.Dy()) / 2
	trackCol, trackAlpha := boardSliderTrackStyle(th)
	r.roundBlend(bar, rad, trackCol, trackAlpha)
	fw := int(math.Round(float64(bar.Dx()) * clamp01(frac)))
	if fw >= bar.Dy() {
		fill := image.Rect(bar.Min.X, bar.Min.Y, bar.Min.X+fw, bar.Max.Y)
		r.roundBlend(fill, rad, accent, 0.88)
	} else if fw > 2 {
		fill := image.Rect(bar.Min.X, bar.Min.Y, bar.Min.X+fw, bar.Max.Y)
		r.roundBlend(fill, float64(fw)/2, accent, 0.88)
	}
}

// drawBoardArcSmooth renders a clean anti-aliased annular arc with rounded endcaps (no stacked dot artifacts).
func (r *paint) drawBoardArcSmooth(cx, cy int, rad, thick, startDeg, endDeg float64, col color.RGBA, alpha float64) {
	if endDeg <= startDeg || rad <= 0 || thick <= 0 {
		return
	}
	halfT := thick * 0.5
	outer := rad + halfT + 1.5
	box := image.Rect(
		int(math.Floor(float64(cx)-outer)),
		int(math.Floor(float64(cy)-outer)),
		int(math.Ceil(float64(cx)+outer)),
		int(math.Ceil(float64(cy)+outer)),
	).Intersect(r.dst.Rect)
	if box.Empty() {
		return
	}
	sRad := startDeg * math.Pi / 180
	eRad := endDeg * math.Pi / 180
	sweep := eRad - sRad
	sx, sy := float64(cx)+math.Cos(sRad)*rad, float64(cy)+math.Sin(sRad)*rad
	ex, ey := float64(cx)+math.Cos(eRad)*rad, float64(cy)+math.Sin(eRad)*rad

	for y := box.Min.Y; y < box.Max.Y; y++ {
		dy := float64(y) + 0.5 - float64(cy)
		for x := box.Min.X; x < box.Max.X; x++ {
			dx := float64(x) + 0.5 - float64(cx)
			distC := math.Hypot(dx, dy)
			ang := math.Atan2(dy, dx)
			rel := math.Mod(ang-sRad, 2*math.Pi)
			if rel < 0 {
				rel += 2 * math.Pi
			}
			var d float64
			if rel <= sweep {
				d = math.Abs(distC-rad) - halfT
			} else {
				ds := math.Hypot(float64(x)+0.5-sx, float64(y)+0.5-sy) - halfT
				de := math.Hypot(float64(x)+0.5-ex, float64(y)+0.5-ey) - halfT
				d = min(ds, de)
			}
			cov := clamp01(0.5 - d)
			if cov > 0 {
				r.blendAt(x, y, col, cov*alpha)
			}
		}
	}
}

func (r *paint) blendSpanVert(x, y0, y1 int, col color.RGBA, alpha float64) {
	if x < r.dst.Rect.Min.X || x >= r.dst.Rect.Max.X {
		return
	}
	y0 = max(y0, r.dst.Rect.Min.Y)
	y1 = min(y1, r.dst.Rect.Max.Y)
	for y := y0; y < y1; y++ {
		r.blendAt(x, y, col, alpha)
	}
}

func (r *paint) drawLineAA(x0, y0, x1, y1 int, col color.RGBA, thick int) {
	dx, dy := x1-x0, y1-y0
	steps := max(abs(dx), abs(dy))
	if steps == 0 {
		return
	}
	half := max(1, thick/2)
	for i := 0; i <= steps; i++ {
		x := x0 + dx*i/steps
		y := y0 + dy*i/steps
		for oy := -half; oy <= half; oy++ {
			for ox := -half; ox <= half; ox++ {
				r.blendAt(x+ox, y+oy, col, 0.9)
			}
		}
	}
}

func (r *paint) drawBoardUnreachablePill(area image.Rectangle, th boardTheme, sc func(int) int) {
	r.drawBoardUnreachablePillWith(area, boardRenderOpts{}, th, sc)
}

func (r *paint) drawBoardUnreachablePillWith(area image.Rectangle, opts boardRenderOpts, th boardTheme, sc func(int) int) {
	txt := tr("board_ha_unreachable")
	m := newBoardMetrics(area, th)
	face := r.boardTextFace(opts, true, m.fontPx(13))
	if face == nil {
		return
	}
	pw := r.width(face, txt) + sc(26)
	ph := sc(28)
	pill := image.Rect(area.Max.X-pw-sc(12), area.Min.Y+sc(10), area.Max.X-sc(12), area.Min.Y+sc(10)+ph)
	r.roundBlend(pill, float64(ph)/2, color.RGBA{220, 38, 38, 255}, 0.92)
	r.text(face, txt, pill.Min.X+sc(13), textBaselineCenter(face, pill.Min.Y, pill.Max.Y), color.RGBA{255, 255, 255, 255})
}

// --- Professional On-Device Edit Mode Chrome ---

func (r *paint) drawBoardEditChromeBack(plan *boardPlan, opts boardRenderOpts, clip image.Rectangle, th boardTheme, m boardMetrics) {
	scroll := opts.Scroll
	face := r.boardTextFace(opts, true, m.fontPx(13))
	secRad := float64(m.sc(18))

	savedDst := r.dst
	clipSub := clip.Intersect(savedDst.Rect)
	if clipSub.Empty() {
		return
	}
	r.dst = savedDst.SubImage(clipSub).(*image.RGBA)
	defer func() { r.dst = savedDst }()

	for _, sec := range plan.Report.Sections {
		sr := image.Rect(sec.Rect.X, sec.Rect.Y-scroll, sec.Rect.X+sec.Rect.W, sec.Rect.Y+sec.Rect.H-scroll)
		if sr.Overlaps(clipSub) {
			r.roundBlend(sr, secRad, th.Accent, 0.04)
			isSel := opts.Selected.Kind == "section" && opts.Selected.Section == sec.Index && opts.Selected.View == sec.View
			strokeW := float64(max(1, m.sc(1)))
			borderCol := color.RGBA{th.Accent.R, th.Accent.G, th.Accent.B, 255}
			if isSel {
				strokeW = float64(max(2, m.sc(2)))
				r.roundBlend(sr, secRad, th.Accent, 0.08)
				r.roundStroke(sr, secRad, strokeW, borderCol)
			} else {
				r.drawSoftOutline(sr, th.Sub, 0.24)
			}
		}
		tabR := image.Rect(sec.TabRect.X, sec.TabRect.Y-scroll, sec.TabRect.X+sec.TabRect.W, sec.TabRect.Y+sec.TabRect.H-scroll)
		if tabR.Overlaps(clipSub) && tabR.Dy() >= m.sc(16) {
			r.roundBlend(tabR, float64(m.sc(10)), th.Accent, 0.12)
			icR := image.Rect(tabR.Min.X+m.sc(8), tabR.Min.Y, tabR.Min.X+m.sc(26), tabR.Max.Y)
			r.boardIconInPx(opts, "view-grid-outline", icR, m.sc(16), th.Accent)
			if face != nil {
				lbl := fmt.Sprintf(tr("board_section_n"), sec.Index+1)
				r.text(face, lbl, icR.Max.X+m.sc(6), textBaselineCenter(face, tabR.Min.Y, tabR.Max.Y), th.Text)
			}
			editR := image.Rect(tabR.Max.X-m.sc(28), tabR.Min.Y, tabR.Max.X-m.sc(6), tabR.Max.Y)
			r.boardIconInPx(opts, "pencil", editR, m.sc(15), th.Sub)
		}
	}

	// Quiet header/footer band indicators (only in on-device edit mode or when non-empty).
	for _, bnd := range plan.Report.Bands {
		br := image.Rect(bnd.Rect.X, bnd.Rect.Y-scroll, bnd.Rect.X+bnd.Rect.W, bnd.Rect.Y+bnd.Rect.H-scroll)
		if !br.Overlaps(clipSub) {
			continue
		}
		r.roundBlend(br, float64(m.sc(12)), th.Sub, 0.06)
		if face != nil && br.Dy() >= m.sc(20) {
			lbl := tr("board_header_band")
			if bnd.Band == "footer" {
				lbl = tr("board_footer_band")
			}
			r.text(face, lbl, br.Min.X+m.sc(12), textBaselineCenter(face, br.Min.Y, br.Max.Y), th.Sub)
		}
	}
}

func (r *paint) drawBoardEditSlots(plan *boardPlan, opts boardRenderOpts, clip image.Rectangle, th boardTheme, m boardMetrics) {
	scroll := opts.Scroll
	face := r.boardTextFace(opts, true, m.fontPx(14))
	slotRad := float64(m.sc(12))

	savedDst := r.dst
	clipSub := clip.Intersect(savedDst.Rect)
	if clipSub.Empty() {
		return
	}
	r.dst = savedDst.SubImage(clipSub).(*image.RGBA)
	defer func() { r.dst = savedDst }()

	for _, sl := range plan.Report.AddSlots {
		if sl.InDock {
			continue
		}
		sr := image.Rect(sl.Rect.X, sl.Rect.Y-scroll, sl.Rect.X+sl.Rect.W, sl.Rect.Y+sl.Rect.H-scroll)
		if !sr.Overlaps(clipSub) {
			continue
		}
		fillA := 0.09
		icon := "plus"
		lbl := tr("board_add_card")
		col := th.Accent
		if sl.Kind == "add_section" {
			fillA = 0.06
			icon = "view-grid-plus-outline"
			lbl = tr("board_add_section")
			col = th.Sub
		}
		r.roundBlend(sr, slotRad, col, fillA)
		r.drawSoftOutline(sr, col, 0.30)
		if face != nil && sr.Dy() >= m.sc(22) {
			icPx := m.sc(18)
			tw := r.width(face, lbl)
			tot := icPx + m.sc(6) + tw
			sx := sr.Min.X + (sr.Dx()-tot)/2
			r.boardIconInPx(opts, icon, image.Rect(sx, sr.Min.Y, sx+icPx, sr.Max.Y), icPx, col)
			r.text(face, lbl, sx+icPx+m.sc(6), textBaselineCenter(face, sr.Min.Y, sr.Max.Y), col)
		}
	}
}

func (r *paint) drawBoardEditDockChrome(plan *boardPlan, dk boardDockItem, opts boardRenderOpts, th boardTheme, m boardMetrics) {
	var drep *dashdoc.DockRect
	for i := range plan.Report.Docks {
		if plan.Report.Docks[i].Index == dk.Index {
			drep = &plan.Report.Docks[i]
			break
		}
	}
	isSel := opts.Selected.Kind == "dock" && opts.Selected.Dock == dk.Index
	dkRad := float64(m.sc(int(th.CornerRad)))
	if dk.Style == "flat" {
		dkRad = 0
	}
	if isSel {
		r.roundStroke(dk.Rect, dkRad, float64(max(2, m.sc(2))), th.Accent)
	} else {
		r.drawSoftOutline(dk.Rect, th.Accent, 0.30)
	}
	if drep == nil {
		return
	}
	face := r.boardTextFace(opts, true, m.fontPx(12))
	setR := image.Rect(drep.SettingsRect.X, drep.SettingsRect.Y, drep.SettingsRect.X+drep.SettingsRect.W, drep.SettingsRect.Y+drep.SettingsRect.H)
	addR := image.Rect(drep.AddRect.X, drep.AddRect.Y, drep.AddRect.X+drep.AddRect.W, drep.AddRect.Y+drep.AddRect.H)

	// Leading dock identity chip (Edge dock N + pencil).
	if !setR.Empty() {
		bgA := 0.16
		if isSel {
			bgA = 0.34
		}
		r.roundBlend(setR, float64(m.sc(10)), th.Accent, bgA)
		edgeIcon := "dock-" + dk.Edge
		if setR.Dx() >= m.sc(88) && face != nil {
			lbl := fmt.Sprintf("%s %d", strings.Title(dk.Edge), dk.Index+1)
			r.boardIconInPx(opts, edgeIcon, image.Rect(setR.Min.X+m.sc(6), setR.Min.Y, setR.Min.X+m.sc(24), setR.Max.Y), m.sc(16), th.Text)
			r.text(face, r.fit(face, lbl, setR.Dx()-m.sc(44)), setR.Min.X+m.sc(26), textBaselineCenter(face, setR.Min.Y, setR.Max.Y), th.Text)
			r.boardIconInPx(opts, "pencil", image.Rect(setR.Max.X-m.sc(22), setR.Min.Y, setR.Max.X-m.sc(4), setR.Max.Y), m.sc(14), th.Sub)
		} else {
			r.boardIconInPx(opts, edgeIcon, setR, m.sc(18), th.Text)
		}
	}

	// Trailing + Add card button inside dock.
	if !addR.Empty() {
		r.roundBlend(addR, float64(m.sc(10)), th.Accent, 0.22)
		r.boardIconInPx(opts, "plus", addR, m.sc(20), th.Accent)
	}

	// Empty dock hint so both horizontal and vertical empty docks are clearly selectable & removable.
	if len(dk.Cards) == 0 && face != nil {
		if dk.Edge == "left" || dk.Edge == "right" {
			midArea := image.Rect(dk.Rect.Min.X+m.sc(4), setR.Max.Y+m.sc(8), dk.Rect.Max.X-m.sc(4), addR.Min.Y-m.sc(8))
			if midArea.Dy() >= m.sc(40) && midArea.Dx() >= m.sc(28) {
				icR := image.Rect(midArea.Min.X, midArea.Min.Y+(midArea.Dy()-m.sc(34))/2, midArea.Max.X, midArea.Min.Y+(midArea.Dy()-m.sc(34))/2+m.sc(18))
				r.boardIconInPx(opts, "dock-"+dk.Edge, icR, m.sc(18), th.Sub)
				hint := r.fit(face, tr("board_empty"), midArea.Dx())
				r.text(face, hint, midArea.Min.X+(midArea.Dx()-r.width(face, hint))/2, textBaselineCenter(face, icR.Max.Y+m.sc(2), icR.Max.Y+m.sc(18)), th.Sub)
			}
		} else {
			midArea := image.Rect(setR.Max.X+m.sc(8), dk.Rect.Min.Y, addR.Min.X-m.sc(8), dk.Rect.Max.Y)
			if midArea.Dx() >= m.sc(90) {
				hint := r.fit(face, tr("board_empty_dock_hint"), midArea.Dx())
				r.text(face, hint, midArea.Min.X+(midArea.Dx()-r.width(face, hint))/2, textBaselineCenter(face, midArea.Min.Y, midArea.Max.Y), th.Sub)
			}
		}
	}
}

func (r *paint) drawBoardHiddenBadge(b, clip image.Rectangle, opts boardRenderOpts, th boardTheme, m boardMetrics) {
	sz := m.sc(26)
	badge := image.Rect(b.Max.X-sz-m.sc(8), b.Min.Y+m.sc(8), b.Max.X-m.sc(8), b.Min.Y+m.sc(8)+sz).Intersect(clip)
	if badge.Empty() {
		return
	}
	r.roundBlend(badge, float64(sz)/2, color.RGBA{15, 20, 30, 255}, 0.78)
	r.boardIconInPx(opts, "eye-off-outline", badge, m.sc(15), th.Sub)
}

func (r *paint) drawBoardCardEditBadge(b, clip image.Rectangle, rad float64, item boardCardItem, sel dashdoc.Selection, th boardTheme, m boardMetrics) {
	if sel.Kind != "card" || !boardSelectionMatchesCard(sel, item) {
		return
	}
	vis := b.Intersect(clip).Intersect(r.dst.Rect)
	if vis.Empty() {
		return
	}
	orig := r.dst
	r.dst = orig.SubImage(vis).(*image.RGBA)
	defer func() { r.dst = orig }()
	// Soft outer halo + crisp 2px accent ring matching true card radius.
	r.roundStroke(b.Inset(-m.sc(2)), rad+float64(m.sc(2)), float64(m.sc(4)), color.RGBA{th.Accent.R, th.Accent.G, th.Accent.B, 255})
	r.roundStroke(b, rad, float64(max(2, m.sc(2))), th.Accent)
}

func boardSelectionMatchesCard(sel dashdoc.Selection, item boardCardItem) bool {
	if sel.Band == "dock" {
		return item.Band == "dock" && sel.Dock == item.Dock && sel.Index == item.Index
	}
	return item.Band != "dock" && sel.View == item.View && sel.Band == item.Band && sel.Section == item.Section && sel.Index == item.Index
}

// --- Shared Elevated Floating Selection Capsule (Card / Dock / Section) ---

type floatingToolbarButton struct {
	id          string
	icon        string
	label       string
	destructive bool
	disabled    bool
	rect        image.Rectangle
}

type floatingToolbarSpec struct {
	capsule image.Rectangle
	buttons []floatingToolbarButton
}

func selectedToolbarLayout(plan *boardPlan, sel dashdoc.Selection, scroll int, m boardMetrics) (floatingToolbarSpec, bool) {
	if plan == nil || sel.Kind == "" || sel.Kind == "dashboard" || sel.Kind == "view" {
		return floatingToolbarSpec{}, false
	}

	var anchor image.Rectangle
	var dockEdge string
	var btns []floatingToolbarButton

	switch sel.Kind {
	case "card":
		cardR, inDock, ok := findSelectedCardRect(plan, sel, scroll)
		if !ok {
			return floatingToolbarSpec{}, false
		}
		if !inDock && !cardR.Overlaps(plan.ContentRect) {
			return floatingToolbarSpec{}, false
		}
		anchor = cardR
		if !inDock {
			anchor = cardR.Intersect(plan.ContentRect)
		}
		cards := boardCardListForSelection(plan.Doc, sel)
		btns = []floatingToolbarButton{
			{id: "move_prev", icon: "chevron-left", disabled: sel.Index <= 0},
			{id: "move_next", icon: "chevron-right", disabled: sel.Index >= len(cards)-1},
			{id: "duplicate", icon: "content-copy"},
			{id: "remove", icon: "trash-can-outline", destructive: true},
		}
	case "dock":
		var dRect image.Rectangle
		for _, dk := range plan.Docks {
			if dk.Index == sel.Dock {
				dRect = dk.Rect
				dockEdge = dk.Edge
				break
			}
		}
		if dRect.Empty() {
			return floatingToolbarSpec{}, false
		}
		anchor = dRect
		btns = []floatingToolbarButton{
			{id: "dock_add", icon: "plus", label: tr("board_card")},
			{id: "dock_edge", icon: "dock-bottom", label: tr("board_edge")},
			{id: "dock_style", icon: "layers-outline", label: tr("board_style")},
			{id: "dock_remove", icon: "trash-can-outline", label: tr("board_remove"), destructive: true},
		}
	case "section":
		var sRect image.Rectangle
		for _, sec := range plan.Report.Sections {
			if sec.Index == sel.Section && sec.View == sel.View {
				sRect = image.Rect(sec.Rect.X, sec.Rect.Y-scroll, sec.Rect.X+sec.Rect.W, sec.Rect.Y+sec.Rect.H-scroll)
				break
			}
		}
		if sRect.Empty() || !sRect.Overlaps(plan.ContentRect) {
			return floatingToolbarSpec{}, false
		}
		anchor = sRect.Intersect(plan.ContentRect)
		btns = []floatingToolbarButton{
			{id: "sec_add", icon: "plus", label: tr("board_card")},
			{id: "sec_dup", icon: "content-copy", label: tr("board_copy")},
			{id: "sec_remove", icon: "trash-can-outline", label: tr("board_remove"), destructive: true},
		}
	default:
		return floatingToolbarSpec{}, false
	}

	btnH := m.touchMin()
	padX, padY := m.sc(6), m.sc(4)
	gap := m.sc(4)
	hasLabels := btns[0].label != ""
	btnW := btnH
	if hasLabels {
		btnW = max(m.sc(76), btnH+m.sc(24))
	}
	capW := padX*2 + len(btns)*btnW + (len(btns)-1)*gap
	capH := btnH + padY*2

	// Safe vertical area derived directly from editBarMetrics so capsule never collides with edit bar.
	_, barReserve, _ := editBarMetrics(plan.Area, m)
	safeTop := plan.Area.Min.Y + m.sc(8)
	safeBot := plan.Area.Max.Y - barReserve
	safeLeft := plan.Area.Min.X + m.sc(8)
	safeRight := plan.Area.Max.X - m.sc(8)

	var cx, cy int
	switch dockEdge {
	case "left":
		cx = min(anchor.Max.X+m.sc(8), max(safeLeft, safeRight-capW))
		cy = anchor.Min.Y + (anchor.Dy()-capH)/2
	case "right":
		cx = max(safeLeft, anchor.Min.X-capW-m.sc(8))
		cy = anchor.Min.Y + (anchor.Dy()-capH)/2
	default:
		cx = anchor.Min.X + (anchor.Dx()-capW)/2
		cx = min(max(cx, safeLeft), max(safeLeft, safeRight-capW))
		cy = anchor.Min.Y - capH - m.sc(8)
		if cy < safeTop {
			cy = anchor.Max.Y + m.sc(8)
		}
	}
	if cy+capH > safeBot {
		cy = max(safeTop, safeBot-capH)
	}
	if cy < safeTop {
		cy = safeTop
	}

	capR := image.Rect(cx, cy, cx+capW, cy+capH)
	for i := range btns {
		bx := capR.Min.X + padX + i*(btnW+gap)
		btns[i].rect = image.Rect(bx, capR.Min.Y+padY, bx+btnW, capR.Min.Y+padY+btnH)
	}
	return floatingToolbarSpec{capsule: capR, buttons: btns}, true
}

func (r *paint) drawSelectedToolbarCapsule(tb floatingToolbarSpec, opts boardRenderOpts, th boardTheme, m boardMetrics) {
	rad := float64(tb.capsule.Dy()) / 2
	// Subtle 2-step elevation shadow.
	r.roundBlend(tb.capsule.Add(image.Pt(0, m.sc(4))).Inset(-m.sc(4)), rad+float64(m.sc(4)), color.RGBA{0, 0, 0, 255}, 0.28)
	r.roundBlend(tb.capsule.Add(image.Pt(0, m.sc(2))).Inset(-m.sc(1)), rad+float64(m.sc(1)), color.RGBA{0, 0, 0, 255}, 0.22)

	bg := color.RGBA{24, 35, 55, 255}
	fg := color.RGBA{242, 246, 252, 255}
	destr := color.RGBA{255, 133, 133, 255}
	if !th.Dark {
		bg = color.RGBA{248, 250, 252, 255}
		fg = color.RGBA{20, 27, 42, 255}
		destr = color.RGBA{198, 40, 40, 255}
	}
	strokeCol := color.RGBA{255, 255, 255, 255}
	if th.SkinID == "techo5" || th.SkinID == "techo5-glass" {
		bg = th.CardFill
		fg = th.Text
		if !th.Dark {
			strokeCol = th.RimDark
		}
	}
	r.roundBlend(tb.capsule, rad, bg, 0.97)
	r.roundStroke(tb.capsule, rad, 1, strokeCol)

	face := r.boardTextFace(opts, true, m.fontPx(13))
	icPx := m.sc(20)
	for i, bt := range tb.buttons {
		// Subtle vertical divider before destructive button.
		if bt.destructive && i > 0 {
			divX := bt.rect.Min.X - m.sc(2)
			r.blendSpanVert(divX, tb.capsule.Min.Y+m.sc(10), tb.capsule.Max.Y-m.sc(10), th.Sub, 0.28)
		}
		col := fg
		if bt.destructive {
			col = destr
			r.roundBlend(bt.rect, float64(m.sc(14)), destr, 0.14)
		} else if bt.disabled {
			col = th.Sub
		}
		if bt.label != "" && face != nil {
			tw := r.width(face, bt.label)
			tot := icPx + m.sc(5) + tw
			sx := bt.rect.Min.X + (bt.rect.Dx()-tot)/2
			r.boardIconInPx(opts, bt.icon, image.Rect(sx, bt.rect.Min.Y, sx+icPx, bt.rect.Max.Y), icPx, col)
			r.text(face, bt.label, sx+icPx+m.sc(5), textBaselineCenter(face, bt.rect.Min.Y, bt.rect.Max.Y), col)
		} else {
			r.boardIconInPx(opts, bt.icon, bt.rect, m.sc(22), col)
		}
	}
}

func (r *paint) drawBoardDragOverlay(plan *boardPlan, src *dashdoc.CardRect, pt image.Point, opts boardRenderOpts, th boardTheme, m boardMetrics) {
	if src == nil {
		return
	}
	lift := boardDragLiftProgress(opts.Now)
	// Highlight drop target under finger with animated breathing glow.
	if tgt, ok := findBoardDropTarget(plan, src, pt.X, pt.Y, opts.Scroll); ok && !tgt.rect.Empty() {
		pulse := 0.18 + 0.08*math.Sin(float64(opts.Now.UnixMilli()%900)*2*math.Pi/900.0)
		r.roundBlend(tgt.rect, float64(m.sc(14)), th.Accent, pulse)
		r.roundStroke(tgt.rect, float64(m.sc(14)), float64(max(2, m.sc(3))), th.Accent)
	}
	// Identifiable floating drag pill under finger with smooth lift-in scale & shadow bloom.
	lbl := strings.Title(strings.ReplaceAll(src.Type, "-", " "))
	if lbl == "" {
		lbl = tr("board_card")
	}
	face := r.boardTextFace(opts, true, m.fontPx(13))
	icPx := m.sc(18)
	pillW := m.sc(128)
	if face != nil {
		pillW = min(m.sc(188), max(m.sc(104), icPx+m.sc(26)+r.width(face, lbl)))
	}
	pillH := m.sc(38)
	scale := 0.88 + 0.16*lift
	pw := int(math.Round(float64(pillW) * scale))
	ph := int(math.Round(float64(pillH) * scale))
	ghost := image.Rect(pt.X-pw/2, pt.Y-ph/2, pt.X+pw/2, pt.Y+ph/2).Intersect(plan.Area)
	if !ghost.Empty() {
		rad := float64(ghost.Dy()) / 2
		shOff := int(math.Round(float64(m.sc(5)) * lift))
		shExp := int(math.Round(float64(m.sc(4)) * lift))
		r.roundBlend(ghost.Add(image.Pt(0, shOff)).Inset(-shExp), rad+float64(shExp), color.RGBA{0, 0, 0, 255}, 0.34*lift)
		r.roundBlend(ghost, rad, th.Accent, 0.94)
		fg := boardOnColor(th.Accent)
		if face != nil {
			txt := r.fit(face, lbl, ghost.Dx()-icPx-m.sc(20))
			tot := icPx + m.sc(6) + r.width(face, txt)
			sx := ghost.Min.X + (ghost.Dx()-tot)/2
			r.boardIconInPx(opts, "drag", image.Rect(sx, ghost.Min.Y, sx+icPx, ghost.Max.Y), icPx, fg)
			r.text(face, txt, sx+icPx+m.sc(6), textBaselineCenter(face, ghost.Min.Y, ghost.Max.Y), fg)
		} else {
			r.boardIconInPx(opts, "drag", ghost, icPx, fg)
		}
	}
}

// --- Shared Frosted Floating Bottom Action Dock (Device Edit Mode Only) ---

type editBarButtonSpec struct {
	id       string
	icon     string
	label    string
	disabled bool
	primary  bool
	danger   bool
	rect     image.Rectangle
}

// editBarMetrics is the single source of truth for the bottom edit bar's geometry,
// guaranteeing >=44px touch buttons after padding and zero overlap with pinned flat docks.
func editBarMetrics(area image.Rectangle, m boardMetrics) (dock image.Rectangle, reserveH int, pad int) {
	marginX := m.sc(12)
	marginB := m.sc(8)
	pad = m.sc(6)
	btnH := m.touchMin()
	barH := btnH + 2*pad
	dock = image.Rect(area.Min.X+marginX, area.Max.Y-marginB-barH, area.Max.X-marginX, area.Max.Y-marginB)
	reserveH = barH + marginB + m.sc(6)
	return dock, reserveH, pad
}

func editBarLayout(plan *boardPlan, m boardMetrics) (dock image.Rectangle, btns []editBarButtonSpec) {
	var pad int
	dock, _, pad = editBarMetrics(plan.Area, m)

	sess, _ := boards.Get().Editing()
	canUndo := sess != nil && sess.CanUndo()
	canRedo := sess != nil && sess.CanRedo()

	specs := []editBarButtonSpec{
		{id: "add_card", icon: "card-plus-outline", label: tr("board_add_card")},
		{id: "add_section", icon: "view-grid-plus-outline", label: tr("board_section")},
		{id: "next_view", icon: "view-dashboard-outline", label: tr("board_view"), disabled: plan.Doc == nil || len(plan.Doc.Views()) <= 1},
		{id: "undo", icon: "undo", label: tr("board_undo"), disabled: !canUndo},
		{id: "redo", icon: "redo", label: tr("board_redo"), disabled: !canRedo},
		{id: "discard", icon: "close", label: tr("board_discard"), danger: true},
		{id: "done", icon: "check", label: tr("board_done"), primary: true},
	}

	gap := m.sc(6)
	innerW := dock.Dx() - 2*pad - gap*(len(specs)-1)
	bw := max(m.touchMin(), innerW/len(specs))
	for i := range specs {
		x0 := dock.Min.X + pad + i*(bw+gap)
		x1 := x0 + bw
		if i == len(specs)-1 {
			x1 = dock.Max.X - pad
		}
		specs[i].rect = image.Rect(x0, dock.Min.Y+pad, max(x0+1, x1), dock.Max.Y-pad)
	}
	return dock, specs
}

func (r *paint) drawBoardEditBar(plan *boardPlan, opts boardRenderOpts, th boardTheme, m boardMetrics) {
	dock, btns := editBarLayout(plan, m)
	dockRad := float64(m.sc(18))

	// Elevated frosted dock panel.
	r.roundBlend(dock.Add(image.Pt(0, m.sc(3))).Inset(-m.sc(3)), dockRad+float64(m.sc(3)), color.RGBA{0, 0, 0, 255}, 0.30)
	panelBg := color.RGBA{18, 26, 42, 255}
	fg := color.RGBA{242, 246, 252, 255}
	dangerCol := color.RGBA{255, 133, 133, 255}
	if !th.Dark {
		panelBg = color.RGBA{248, 250, 252, 255}
		fg = color.RGBA{20, 27, 42, 255}
		dangerCol = color.RGBA{198, 40, 40, 255}
	}
	if th.SkinID == "techo5" || th.SkinID == "techo5-glass" {
		panelBg = th.DockFill
		fg = th.Text
	}
	r.roundBlend(dock, dockRad, panelBg, 0.96)
	r.drawSoftOutline(dock, th.Sub, 0.25)

	face := r.boardTextFace(opts, true, m.fontPx(13))
	btnRad := float64(m.sc(12))
	icPx := m.sc(20)
	for _, bt := range btns {
		bgCol, bgA, col := th.Sub, 0.14, fg
		switch {
		case bt.primary:
			bgCol, bgA, col = th.Accent, 0.95, boardOnColor(th.Accent)
		case bt.danger:
			bgCol, bgA, col = dangerCol, 0.16, dangerCol
		case bt.disabled:
			bgCol, bgA, col = th.Sub, 0.06, th.Sub
		}
		r.roundBlend(bt.rect, btnRad, bgCol, bgA)

		// Only show label when the full label fits cleanly without awkward truncation (e.g. "Disc…").
		if face != nil {
			tw := r.width(face, bt.label)
			tot := icPx + m.sc(5) + tw
			if tot <= bt.rect.Dx()-m.sc(12) {
				sx := bt.rect.Min.X + (bt.rect.Dx()-tot)/2
				r.boardIconInPx(opts, bt.icon, image.Rect(sx, bt.rect.Min.Y, sx+icPx, bt.rect.Max.Y), icPx, col)
				r.text(face, bt.label, sx+icPx+m.sc(5), textBaselineCenter(face, bt.rect.Min.Y, bt.rect.Max.Y), col)
				continue
			}
		}
		r.boardIconInPx(opts, bt.icon, bt.rect, icPx, col)
	}
}

func (r *paint) drawBoardEditToast(area image.Rectangle, msg string, opts boardRenderOpts, th boardTheme, m boardMetrics) {
	face := r.boardTextFace(opts, true, m.fontPx(13))
	if face == nil {
		return
	}
	bottomMargin := m.sc(18)
	if opts.EditMode && opts.OnDeviceEditBar {
		_, barReserve, _ := editBarMetrics(area, m)
		bottomMargin = barReserve + m.sc(6)
	}
	pw := min(area.Dx()-m.sc(32), r.width(face, msg)+m.sc(32))
	ph := m.sc(36)
	px := area.Min.X + (area.Dx()-pw)/2
	py := area.Max.Y - bottomMargin - ph
	pill := image.Rect(px, py, px+pw, py+ph)
	r.roundBlend(pill, float64(ph)/2, color.RGBA{18, 26, 42, 255}, 0.95)
	txt := r.fit(face, msg, pw-m.sc(24))
	r.text(face, txt, pill.Min.X+(pill.Dx()-r.width(face, txt))/2, textBaselineCenter(face, pill.Min.Y, pill.Max.Y), color.RGBA{255, 255, 255, 255})
}

func (r *paint) drawSoftOutline(rect image.Rectangle, col color.RGBA, alpha float64) {
	if rect.Empty() {
		return
	}
	for x := rect.Min.X; x < rect.Max.X; x++ {
		r.blendAt(x, rect.Min.Y, col, alpha)
		r.blendAt(x, rect.Max.Y-1, col, alpha)
	}
	for y := rect.Min.Y + 1; y < rect.Max.Y-1; y++ {
		r.blendAt(rect.Min.X, y, col, alpha)
		r.blendAt(rect.Max.X-1, y, col, alpha)
	}
}

// --- Entity Formatting & Actions ---

func firstStrCard(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func trimMDI(ic string) string {
	return strings.TrimPrefix(strings.TrimSpace(ic), "mdi:")
}

func boardEntityName(cm map[string]any, ent string, states map[string]boards.EntityRecord) string {
	if cm != nil {
		if n := firstStrCard(cm, "name", "title"); n != "" {
			return n
		}
	}
	if rec, ok := states[ent]; ok {
		if fn, ok := rec.Attributes["friendly_name"].(string); ok && fn != "" {
			return fn
		}
	}
	if _, name, ok := strings.Cut(ent, "."); ok {
		return strings.Title(strings.ReplaceAll(name, "_", " "))
	}
	return ent
}

func boardEntityStateText(ent string, states map[string]boards.EntityRecord) string {
	rec, ok := states[ent]
	if !ok {
		return ""
	}
	dom, _, _ := strings.Cut(ent, ".")
	stLower := strings.ToLower(strings.TrimSpace(rec.State))
	if stLower == "" {
		return ""
	}
	if stLower == "unavailable" {
		return tr("board_unavailable")
	}
	if stLower == "unknown" {
		return tr("board_unknown")
	}
	lang := screenLang()
	if dom == "climate" {
		cur, hasCur := toFloatAny(rec.Attributes["current_temperature"])
		tgt, hasTgt := toFloatAny(rec.Attributes["temperature"])
		mode := boardClimateWord(lang, stLower)
		if hasTgt && hasCur {
			return fmt.Sprintf("%s · %.1f° (%.1f°)", mode, tgt, cur)
		}
		if hasTgt {
			return fmt.Sprintf("%s · %.1f°", mode, tgt)
		}
		if hasCur {
			return fmt.Sprintf("%s · %.1f°", mode, cur)
		}
		return mode
	}
	if dom == "cover" {
		stTxt, ok := locale.State(lang, dom, stLower)
		if !ok {
			stTxt = strings.Title(stLower)
		}
		if pos, ok := toFloatAny(rec.Attributes["current_position"]); ok && (stLower == "open" || stLower == "opening" || stLower == "closing") {
			return fmt.Sprintf("%s · %d%%", stTxt, int(math.Round(pos)))
		}
		return stTxt
	}
	if dom == "binary_sensor" {
		dc := strings.ToLower(strAny(rec.Attributes, "device_class"))
		switch dc {
		case "door", "window", "opening", "garage_door":
			if stLower == "on" {
				if s, ok := locale.State(lang, "cover", "open"); ok {
					return s
				}
				return "Open"
			}
			if stLower == "off" {
				if s, ok := locale.State(lang, "cover", "closed"); ok {
					return s
				}
				return "Closed"
			}
		case "lock":
			if stLower == "on" {
				if s, ok := locale.State(lang, "lock", "unlocked"); ok {
					return s
				}
			} else if stLower == "off" {
				if s, ok := locale.State(lang, "lock", "locked"); ok {
					return s
				}
			}
		case "motion", "occupancy", "presence":
			if stLower == "on" {
				return tr("board_detected")
			}
			if stLower == "off" {
				return tr("board_clear")
			}
		}
	}
	if unit, ok := rec.Attributes["unit_of_measurement"].(string); ok && unit != "" {
		valTxt := rec.State
		if f, err := strconv.ParseFloat(rec.State, 64); err == nil {
			if math.Abs(f-math.Round(f)) < 1e-6 {
				valTxt = fmt.Sprintf("%.0f", f)
			} else {
				valTxt = fmt.Sprintf("%.1f", f)
			}
		}
		return valTxt + " " + unit
	}
	if br, ok := toFloatAny(rec.Attributes["brightness"]); ok && stLower == "on" {
		onWord, ok := locale.State(lang, dom, "on")
		if !ok {
			onWord = "On"
		}
		return fmt.Sprintf("%s · %d%%", onWord, int(math.Round(br*100/255)))
	}
	if s, ok := locale.State(lang, dom, stLower); ok {
		return s
	}
	return strings.Title(strings.ReplaceAll(rec.State, "_", " "))
}

func boardClimateWord(lang, key string) string {
	if s, ok := locale.Climate(lang, key); ok {
		return s
	}
	return strings.Title(strings.ReplaceAll(key, "_", " "))
}

func boardEntityIcon(cm map[string]any, ent string, states map[string]boards.EntityRecord) string {
	if cm != nil {
		if ic := strAny(cm, "icon"); ic != "" {
			return ic
		}
	}
	var devClass string
	if rec, ok := states[ent]; ok {
		if ic, ok := rec.Attributes["icon"].(string); ok && ic != "" {
			return ic
		}
		devClass = strings.ToLower(strAny(rec.Attributes, "device_class"))
	}
	dom, _, _ := strings.Cut(ent, ".")
	switch dom {
	case "light":
		return "lightbulb"
	case "switch", "input_boolean":
		return "toggle-switch"
	case "climate":
		return "thermostat"
	case "fan":
		return "fan"
	case "cover":
		return "window-shutter"
	case "lock":
		return "lock"
	case "camera":
		return "cctv"
	case "media_player":
		return "speaker"
	case "weather":
		return "weather-partly-cloudy"
	case "person":
		return "account"
	case "scene":
		return "palette"
	case "script":
		return "script-text"
	case "sensor", "binary_sensor":
		switch devClass {
		case "temperature":
			return "thermometer"
		case "humidity":
			return "water-percent"
		case "battery":
			return "battery"
		case "power", "energy", "current", "voltage":
			return "flash"
		case "pressure", "atmospheric_pressure":
			return "gauge"
		case "illuminance":
			return "brightness-5"
		case "motion", "occupancy", "presence":
			return "motion-sensor"
		case "door", "window", "opening":
			return "door-open"
		}
		return "gauge"
	default:
		return "eye"
	}
}

func boardEntityLevelFrac(ent string, states map[string]boards.EntityRecord, adj dashAdjusting) float64 {
	if adj.entity == ent && ent != "" {
		return clamp01(adj.value / 100.0)
	}
	rec, ok := states[ent]
	if !ok {
		return 0
	}
	if br, ok := toFloatAny(rec.Attributes["brightness"]); ok {
		if rec.State != "on" {
			return 0
		}
		return clamp01(br / 255.0)
	}
	if pos, ok := toFloatAny(rec.Attributes["current_position"]); ok {
		return clamp01(pos / 100.0)
	}
	if pct, ok := toFloatAny(rec.Attributes["percentage"]); ok {
		return clamp01(pct / 100.0)
	}
	if rec.State == "on" {
		return 1
	}
	return 0
}

// boardAnimatedLevelFrac returns a smoothly interpolated fill fraction (180 ms ease-out) on live
// CPU screens while snapping immediately during finger drag, GPU ring renders, or Studio previews.
func boardAnimatedLevelFrac(ent string, opts boardRenderOpts) float64 {
	target := boardEntityLevelFrac(ent, opts.States, opts.Adjust)
	if opts.Faces != nil || opts.Now.IsZero() {
		return target
	}
	if opts.Adjust.entity != ent {
		if optV, ok := boardOptimisticLevel(ent, target, opts.Now); ok {
			target = optV
		}
	}
	if opts.FGOnly {
		return target
	}
	return boardAnimLevel(ent, target, opts.Now, opts.Adjust.entity == ent)
}

func boardCardAction(cm map[string]any, ent string, states map[string]boards.EntityRecord) *dashboard.Action {
	var ta map[string]any
	if cm != nil {
		ta, _ = cm["tap_action"].(map[string]any)
	}
	if ta == nil {
		ta = dashdoc.DefaultTapAction(ent)
	}
	act := strAny(ta, "action")
	switch act {
	case "none":
		return &dashboard.Action{Service: "none"}
	case "more-info":
		return nil
	case "navigate":
		if nav := strAny(ta, "navigation_path"); nav != "" {
			return &dashboard.Action{View: nav}
		}
	case "toggle":
		if ent == "" {
			return nil
		}
		dom, _, _ := strings.Cut(ent, ".")
		svc := dom + ".toggle"
		if dom == "lock" {
			if states[ent].State == "locked" {
				svc = "lock.unlock"
			} else {
				svc = "lock.lock"
			}
		} else if dom == "media_player" {
			svc = "media_player.media_play_pause"
		}
		return &dashboard.Action{Entity: ent, Service: svc, Data: map[string]any{"entity_id": ent}}
	case "call-service", "perform-action":
		svc := firstStrCard(ta, "perform_action", "service")
		if svc == "" {
			return nil
		}
		data := map[string]any{}
		if sd, ok := ta["service_data"].(map[string]any); ok {
			for k, v := range sd {
				data[k] = v
			}
		}
		if d, ok := ta["data"].(map[string]any); ok {
			for k, v := range d {
				data[k] = v
			}
		}
		if tgt, ok := ta["target"].(map[string]any); ok {
			for k, v := range tgt {
				data[k] = v
			}
		}
		if _, has := data["entity_id"]; !has && ent != "" {
			data["entity_id"] = ent
		}
		return &dashboard.Action{Entity: ent, Service: svc, Data: data}
	}
	return nil
}

func boardCardAdjust(cm map[string]any, ent string, states map[string]boards.EntityRecord) *dashboard.Adjust {
	if ent == "" {
		return nil
	}
	rec, ok := states[ent]
	if !ok {
		return nil
	}
	dom, _, _ := strings.Cut(ent, ".")
	switch dom {
	case "light":
		val := 0.0
		if br, ok := toFloatAny(rec.Attributes["brightness"]); ok && rec.State == "on" {
			val = br * 100 / 255
		}
		return &dashboard.Adjust{Entity: ent, Kind: "brightness", Value: val, Min: 0, Max: 100, Step: 1}
	case "cover":
		if pos, ok := toFloatAny(rec.Attributes["current_position"]); ok {
			return &dashboard.Adjust{Entity: ent, Kind: "position", Value: pos, Min: 0, Max: 100, Step: 1}
		}
	case "climate":
		if t, ok := toFloatAny(rec.Attributes["temperature"]); ok {
			minT, ok1 := toFloatAny(rec.Attributes["min_temp"])
			if !ok1 {
				minT = 10
			}
			maxT, ok2 := toFloatAny(rec.Attributes["max_temp"])
			if !ok2 {
				maxT = 30
			}
			step, ok3 := toFloatAny(rec.Attributes["target_temp_step"])
			if !ok3 || step <= 0 {
				step = 0.5
			}
			return &dashboard.Adjust{Entity: ent, Kind: "temperature", Value: t, Min: minT, Max: maxT, Step: step}
		}
	case "fan":
		if pct, ok := toFloatAny(rec.Attributes["percentage"]); ok {
			return &dashboard.Adjust{Entity: ent, Kind: "speed", Value: pct, Min: 0, Max: 100, Step: 10}
		}
	}
	return nil
}

func resolveBoardTemplateText(s string) string {
	if !strings.Contains(s, "{{") && !strings.Contains(s, "{%") {
		return s
	}
	if v, ok := boards.Get().EntitiesStore().Template(s); ok {
		return v
	}
	return s
}

// boardSpotFallback converts a local dashboard view into simple Drawn sections for the round Echo Spot.
func (r *paint) boardSpotFallback(lb *dashboard.LocalBoard, scroll int, adj dashAdjusting, area image.Rectangle) {
	v, ok := lb.Doc.View(lb.ViewPath)
	if !ok {
		views := lb.Doc.Views()
		if len(views) == 0 {
			return
		}
		v = views[0]
	}
	states := boards.Get().EntitiesStore().Snapshot()
	th := resolveBoardTheme(lb.Doc.Theme(), nil, boardSystemDark())
	var secs []dashboard.Section
	for _, s := range v.Sections() {
		var blocks []dashboard.Block
		for _, c := range s.Cards() {
			ct := strAny(c, "type")
			if ct == "heading" {
				blocks = append(blocks, dashboard.Block{Heading: firstStrCard(c, "heading", "title")})
				continue
			}
			ent := dashdoc.CardEntityID(c)
			act, col := boardCardActive(c, states, th)
			blocks = append(blocks, dashboard.Block{
				Tiles: []dashboard.Tile{{
					Entity: ent,
					Name:   boardEntityName(c, ent, states),
					Icon:   trimMDI(boardEntityIcon(c, ent, states)),
					Value:  boardEntityStateText(ent, states),
					On:     act,
					Color:  col,
					Tap:    boardCardAction(c, ent, states),
					Adjust: boardCardAdjust(c, ent, states),
				}},
			})
		}
		if len(blocks) > 0 {
			secs = append(secs, dashboard.Section{Blocks: blocks})
		}
	}
	r.dashPage(dashboard.Drawn{Sections: secs, Version: 1}, scroll, adj, area, "", "")
}

// Per-paint latest boardPlan storage for on-device touch / edit hit testing.
var boardPlanStore struct {
	mu   sync.RWMutex
	last *boardPlan
}

func (r *paint) setBoardPlan(p *boardPlan) {
	boardPlanStore.mu.Lock()
	boardPlanStore.last = p
	boardPlanStore.mu.Unlock()
}

func lastBoardPlan() *boardPlan {
	boardPlanStore.mu.RLock()
	defer boardPlanStore.mu.RUnlock()
	return boardPlanStore.last
}
