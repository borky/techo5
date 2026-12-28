//go:build !dot

package display

import (
	"image"
	"image/color"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

// boardCardItem is one positioned card on a local dashboard (either scrollable or inside a dock).
type boardCardItem struct {
	ID          string
	Type        string
	Raw         map[string]any
	View        string
	Band        string // "" | "header" | "footer" | "dock"
	Section     int
	Dock        int
	Index       int
	Rect        image.Rectangle // document coords for scroll cards, screen coords for docks
	Dimmed      bool            // hidden by visibility condition, shown dimmed in edit mode
	Active      bool
	ActiveColor color.RGBA
	GlassAlpha  float64
	HasSurface  bool // headings draw borderless; most other cards draw a rounded surface
}

// boardDockItem is one pinned edge dock and its cards.
type boardDockItem struct {
	Index int
	ID    string
	Edge  string
	Style string
	Rect  image.Rectangle
	Cards []boardCardItem
}

// boardPlan is the complete computed geometry of one local dashboard view, shared identically by
// CPU rendering, GPU rendering (Set 0 + t1 + t6), PreviewHost, and on-device touch/edit hit testing.
type boardPlan struct {
	Doc         *dashdoc.Doc
	ViewPath    string
	Theme       boardTheme
	Area        image.Rectangle
	ContentRect image.Rectangle // viewport area remaining after reserving docks & edit bar
	ContentH    int             // total scrollable document height inside ContentRect
	ScrollCards []boardCardItem
	Docks       []boardDockItem
	Report      dashdoc.EditCanvasReport
}

func scaleBoardPx(px int, area image.Rectangle, uiScale float64) int {
	// Normalize against a 1280x800 reference viewport (clamped nicely for 960x480 and 1920x1080).
	base := math.Sqrt(float64(area.Dx()*area.Dy())) / math.Sqrt(1280.0*800.0)
	base = min(max(base, 0.72), 1.45) * uiScale
	return max(1, int(math.Round(float64(px)*base)))
}

// layoutBoard computes the exact layout of doc's viewPath inside area.
// onDeviceEditBar reserves space for the on-device floating bottom action dock (false in browser previews).
func layoutBoard(doc *dashdoc.Doc, viewPath string, area image.Rectangle, th boardTheme, blurred *image.RGBA, states map[string]boards.EntityRecord, editMode, onDeviceEditBar bool, now time.Time) *boardPlan {
	if doc == nil {
		return nil
	}
	v, ok := doc.View(viewPath)
	if !ok {
		views := doc.Views()
		if len(views) == 0 {
			return nil
		}
		v = views[0]
	}
	sc := func(px int) int { return scaleBoardPx(px, area, th.UIScale) }
	touchMin := max(44, sc(44))
	gap := sc(12)
	rowUnit := sc(48)

	plan := &boardPlan{
		Doc:         doc,
		ViewPath:    v.Path(),
		Theme:       th,
		Area:        area,
		ContentRect: area,
		Report: dashdoc.EditCanvasReport{
			Width:  area.Dx(),
			Height: area.Dy(),
			View:   v.Path(),
		},
	}

	// Reserve bottom floating edit bar space ONLY on device (never in browser PreviewHost),
	// using the exact same editBarMetrics helper as editBarLayout so docks never overlap the bar.
	if editMode && onDeviceEditBar {
		_, barReserve, _ := editBarMetrics(area, newBoardMetrics(area, th))
		plan.ContentRect.Max.Y = max(plan.ContentRect.Min.Y+sc(120), plan.ContentRect.Max.Y-barReserve)
	}

	// 1. Reserve edge docks (content clips strictly at dock edges, never scrolling behind them).
	minContentH := sc(100)
	minContentW := sc(140)
	for _, dk := range doc.Docks() {
		sz := max(sc(dk.Size()), touchMin+sc(10))
		var dkRect image.Rectangle
		inset := 0
		if dk.Style() == "floating" {
			inset = sc(10)
		}
		switch dk.Edge() {
		case "bottom":
			avail := plan.ContentRect.Dy() - minContentH - 2*inset
			if avail < sc(32) {
				continue
			}
			useSz := min(sz, avail)
			top := plan.ContentRect.Max.Y - useSz - inset
			dkRect = image.Rect(plan.ContentRect.Min.X+inset, top, plan.ContentRect.Max.X-inset, plan.ContentRect.Max.Y-inset)
			plan.ContentRect.Max.Y = top - inset
		case "top":
			avail := plan.ContentRect.Dy() - minContentH - 2*inset
			if avail < sc(32) {
				continue
			}
			useSz := min(sz, avail)
			bot := plan.ContentRect.Min.Y + useSz + inset
			dkRect = image.Rect(plan.ContentRect.Min.X+inset, plan.ContentRect.Min.Y+inset, plan.ContentRect.Max.X-inset, bot)
			plan.ContentRect.Min.Y = bot + inset
		case "left":
			avail := plan.ContentRect.Dx() - minContentW - 2*inset
			if avail < sc(32) {
				continue
			}
			useSz := min(sz, avail)
			right := plan.ContentRect.Min.X + useSz + inset
			dkRect = image.Rect(plan.ContentRect.Min.X+inset, plan.ContentRect.Min.Y+inset, right, plan.ContentRect.Max.Y-inset)
			plan.ContentRect.Min.X = right + inset
		case "right":
			avail := plan.ContentRect.Dx() - minContentW - 2*inset
			if avail < sc(32) {
				continue
			}
			useSz := min(sz, avail)
			left := plan.ContentRect.Max.X - useSz - inset
			dkRect = image.Rect(left, plan.ContentRect.Min.Y+inset, plan.ContentRect.Max.X-inset, plan.ContentRect.Max.Y-inset)
			plan.ContentRect.Max.X = left - inset
		default:
			continue
		}

		cards := dk.Cards()
		pad := sc(6)
		inner := dkRect.Inset(pad)
		horiz := dk.Edge() == "top" || dk.Edge() == "bottom"
		var setR, addR image.Rectangle
		cardArea := inner
		if editMode {
			if horiz {
				chipW := min(max(sc(118), touchMin*2), max(sc(72), inner.Dx()/4))
				addW := min(max(sc(40), touchMin), max(sc(34), inner.Dx()/6))
				setR = image.Rect(inner.Min.X, inner.Min.Y, inner.Min.X+chipW, inner.Max.Y)
				addR = image.Rect(inner.Max.X-addW, inner.Min.Y, inner.Max.X, inner.Max.Y)
				cardArea = image.Rect(setR.Max.X+sc(8), inner.Min.Y, max(setR.Max.X+sc(8), addR.Min.X-sc(8)), inner.Max.Y)
			} else {
				ctrlH := min(max(sc(40), touchMin), max(sc(34), inner.Dy()/5))
				setR = image.Rect(inner.Min.X, inner.Min.Y, inner.Max.X, inner.Min.Y+ctrlH)
				addR = image.Rect(inner.Min.X, inner.Max.Y-ctrlH, inner.Max.X, inner.Max.Y)
				cardArea = image.Rect(inner.Min.X, setR.Max.Y+sc(8), inner.Max.X, max(setR.Max.Y+sc(8), addR.Min.Y-sc(8)))
			}
		} else {
			btnSz := sc(32)
			addR = image.Rect(dkRect.Max.X-2*btnSz-sc(8), dkRect.Min.Y+sc(4), dkRect.Max.X-btnSz-sc(8), dkRect.Min.Y+sc(4)+btnSz)
			setR = image.Rect(dkRect.Max.X-btnSz-sc(4), dkRect.Min.Y+sc(4), dkRect.Max.X-sc(4), dkRect.Min.Y+sc(4)+btnSz)
		}

		var dockCards []boardCardItem
		if len(cards) > 0 && !cardArea.Empty() {
			for i, cm := range cards {
				var cr image.Rectangle
				if horiz {
					cw := (cardArea.Dx() - gap*(len(cards)-1)) / len(cards)
					x0 := cardArea.Min.X + i*(cw+gap)
					x1 := x0 + cw
					if i == len(cards)-1 {
						x1 = cardArea.Max.X
					}
					cr = image.Rect(x0, cardArea.Min.Y, max(x0+1, x1), cardArea.Max.Y)
				} else {
					ch := (cardArea.Dy() - gap*(len(cards)-1)) / len(cards)
					y0 := cardArea.Min.Y + i*(ch+gap)
					y1 := y0 + ch
					if i == len(cards)-1 {
						y1 = cardArea.Max.Y
					}
					cr = image.Rect(cardArea.Min.X, y0, cardArea.Max.X, max(y0+1, y1))
				}
				cid := dashdoc.CardID(dk.ID(), i, cm)
				act, actCol := boardCardActive(cm, states, th)
				dockCards = append(dockCards, boardCardItem{
					ID:          cid,
					Type:        strAny(cm, "type"),
					Raw:         cm,
					Band:        "dock",
					Dock:        dk.Index,
					Index:       i,
					Rect:        cr,
					Active:      act,
					ActiveColor: actCol,
					GlassAlpha:  boardCardMinAlpha(blurred, area.Dx(), area.Dy(), cr, th),
					HasSurface:  dk.Style() == "floating" && len(cards) > 1,
				})
				plan.Report.Cards = append(plan.Report.Cards, dashdoc.CardRect{
					ID:     cid,
					Type:   strAny(cm, "type"),
					Band:   "dock",
					Dock:   dk.Index,
					InDock: true,
					Index:  i,
					Rect:   toDocRect(cr),
				})
			}
		}

		plan.Docks = append(plan.Docks, boardDockItem{
			Index: dk.Index,
			ID:    dk.ID(),
			Edge:  dk.Edge(),
			Style: dk.Style(),
			Rect:  dkRect,
			Cards: dockCards,
		})

		plan.Report.Docks = append(plan.Report.Docks, dashdoc.DockRect{
			ID:           dk.ID(),
			Index:        dk.Index,
			Edge:         dk.Edge(),
			Style:        dk.Style(),
			Rect:         toDocRect(dkRect),
			AddRect:      toDocRect(addR),
			SettingsRect: toDocRect(setR),
		})
		if editMode {
			plan.Report.AddSlots = append(plan.Report.AddSlots, dashdoc.SlotRect{
				Kind:   "add_card",
				Band:   "dock",
				Dock:   dk.Index,
				InDock: true,
				Rect:   toDocRect(addR),
			})
		}
	}

	plan.Report.ContentRect = toDocRect(plan.ContentRect)

	// 2. Apply per-view margins inside ContentRect (coordinates relative to ContentRect.Min.Y for scrolling).
	m := v.Margins()
	padL, padR, padT, padB := sc(m.Left), sc(m.Right), sc(m.Top), sc(m.Bottom)
	innerX0 := plan.ContentRect.Min.X + padL
	innerW := max(sc(160), plan.ContentRect.Dx()-padL-padR)
	curY := padT

	// 3. Header band.
	headerCards := v.Header()
	if len(headerCards) > 0 || editMode {
		hTop := curY
		if len(headerCards) > 0 {
			curY = layoutCardGrid12(plan, headerCards, v.Path(), "header", -1, innerX0, curY, innerW, gap, rowUnit, th, blurred, states, editMode, now)
		} else if editMode {
			curY += sc(36)
		}
		plan.Report.Bands = append(plan.Report.Bands, dashdoc.BandRect{
			Band: "header",
			View: v.Path(),
			Rect: dashdoc.Rect{X: innerX0, Y: plan.ContentRect.Min.Y + hTop, W: innerW, H: max(sc(32), curY-hTop)},
		})
		curY += gap
	}

	// 4. Multi-column section grid (keep effective column count identical between viewing & editing,
	// collapsing columns on narrow/high-scale screens so cards never get crushed).
	cols := v.MaxColumns(plan.ContentRect.Dx())
	if len(v.Sections()) > 0 {
		maxExplicit := len(v.Sections())
		for _, s := range v.Sections() {
			if c := s.Column(); c > 0 {
				end := c + s.ColumnSpan() - 1
				if end > maxExplicit {
					maxExplicit = end
				}
			}
		}
		if maxExplicit < cols {
			cols = max(1, maxExplicit)
		}
	}
	minColW := sc(220)
	for cols > 1 && (innerW-gap*(cols-1))/cols < minColW {
		cols--
	}
	weights := v.ColumnWeights(cols)
	plan.Report.ColumnShares = weights

	totalGap := gap * (cols - 1)
	plan.Report.ColumnsInnerW = max(1, innerW-totalGap)
	colX := make([]int, cols)
	colW := make([]int, cols)
	xAcc := innerX0
	for i := 0; i < cols; i++ {
		w := int(math.Round(float64(innerW-totalGap) * weights[i]))
		if i == cols-1 {
			w = innerX0 + innerW - xAcc
		}
		colX[i] = xAcc
		colW[i] = max(sc(100), w)
		xAcc += colW[i] + gap
	}

	colY := make([]int, cols)
	for i := range colY {
		colY[i] = curY
	}
	secPad := 0
	if editMode {
		secPad = sc(10)
	}

	for _, sec := range v.Sections() {
		vis := evalVisibility(sec.Visibility(), "", states, area.Dx(), now)
		if !vis && !editMode {
			continue
		}
		span := min(max(sec.ColumnSpan(), 1), cols)
		c := 0
		if explicit := sec.Column(); explicit >= 1 {
			c = min(explicit-1, cols-1)
			span = min(span, cols-c)
		} else {
			// Shortest starting span.
			bestY := math.MaxInt
			for cand := 0; cand <= cols-span; cand++ {
				top := 0
				for k := cand; k < cand+span; k++ {
					top = max(top, colY[k])
				}
				if top < bestY {
					bestY = top
					c = cand
				}
			}
		}
		secTop := 0
		for k := c; k < c+span; k++ {
			secTop = max(secTop, colY[k])
		}
		sx := colX[c]
		sw := colX[c+span-1] + colW[c+span-1] - sx

		headerH := 0
		if editMode {
			headerH = max(sc(36), touchMin-sc(4))
		}
		innerY := secTop + secPad + headerH
		endY := layoutCardGrid12(plan, sec.Cards(), v.Path(), "", sec.Index, sx+secPad, innerY, max(sc(80), sw-2*secPad), gap, rowUnit, th, blurred, states, editMode, now)
		if editMode {
			addH := max(sc(42), touchMin)
			addY := endY + sc(8)
			if len(sec.Cards()) == 0 {
				addY = innerY
			}
			addR := dashdoc.Rect{X: sx + secPad, Y: plan.ContentRect.Min.Y + addY, W: max(sc(80), sw-2*secPad), H: addH}
			plan.Report.AddSlots = append(plan.Report.AddSlots, dashdoc.SlotRect{
				Kind:    "add_card",
				View:    v.Path(),
				Section: sec.Index,
				Rect:    addR,
			})
			endY = addY + addH + secPad
		}
		secH := max(sc(48), endY-secTop)
		tabRect := dashdoc.Rect{X: sx + secPad, Y: plan.ContentRect.Min.Y + secTop + sc(4), W: max(sc(80), sw-2*secPad), H: max(sc(32), headerH-sc(6))}
		plan.Report.Sections = append(plan.Report.Sections, dashdoc.SectionRect{
			ID:         sec.ID(),
			View:       v.Path(),
			Index:      sec.Index,
			Column:     c + 1,
			ColumnSpan: span,
			Rect:       dashdoc.Rect{X: sx, Y: plan.ContentRect.Min.Y + secTop, W: sw, H: secH},
			TabRect:    tabRect,
		})
		nextY := secTop + secH + gap
		for k := c; k < c+span; k++ {
			colY[k] = nextY
		}
	}

	// Add-section slots at the foot of each column & column-resize gap grips in edit mode.
	secBottom := curY
	for i := 0; i < cols; i++ {
		if editMode {
			slotH := sc(40)
			plan.Report.AddSlots = append(plan.Report.AddSlots, dashdoc.SlotRect{
				Kind:   "add_section",
				View:   v.Path(),
				Column: i + 1,
				Rect:   dashdoc.Rect{X: colX[i], Y: plan.ContentRect.Min.Y + colY[i], W: colW[i], H: slotH},
			})
			colY[i] += slotH + gap
		}
		secBottom = max(secBottom, colY[i])
	}
	if editMode && cols > 1 {
		for i := 0; i < cols-1; i++ {
			gx := colX[i] + colW[i]
			plan.Report.GapGrips = append(plan.Report.GapGrips, dashdoc.GapGrip{
				View: v.Path(),
				Left: i,
				Rect: dashdoc.Rect{X: gx - sc(4), Y: plan.ContentRect.Min.Y + curY, W: gap + sc(8), H: max(sc(80), secBottom-curY)},
			})
		}
	}
	curY = secBottom

	// 5. Footer band.
	footerCards := v.Footer()
	if len(footerCards) > 0 || editMode {
		fTop := curY
		if len(footerCards) > 0 {
			curY = layoutCardGrid12(plan, footerCards, v.Path(), "footer", -1, innerX0, curY, innerW, gap, rowUnit, th, blurred, states, editMode, now)
		} else if editMode {
			curY += sc(36)
		}
		plan.Report.Bands = append(plan.Report.Bands, dashdoc.BandRect{
			Band: "footer",
			View: v.Path(),
			Rect: dashdoc.Rect{X: innerX0, Y: plan.ContentRect.Min.Y + fTop, W: innerW, H: max(sc(32), curY-fTop)},
		})
	}

	plan.ContentH = curY + padB
	plan.Report.ContentH = plan.ContentH
	return plan
}

// layoutCardGrid12 lays out cards on a true 12-column grid inside [x0, x0+w], returning the new y.
func layoutCardGrid12(
	plan *boardPlan,
	cards []map[string]any,
	viewPath, band string,
	secIdx int,
	x0, y0, w, gap, rowUnit int,
	th boardTheme,
	blurred *image.RGBA,
	states map[string]boards.EntityRecord,
	editMode bool,
	now time.Time,
) int {
	curY := y0
	col := 0
	lineH := 0
	prefix := viewPath
	if band != "" {
		prefix += "/" + band
	} else if secIdx >= 0 {
		prefix += "/s" + strconv.Itoa(secIdx)
	}

	effGap := gap
	if w-effGap*11 < 12*6 {
		effGap = max(0, (w-12*6)/11)
	}
	cellW := float64(w-effGap*11) / 12.0
	if cellW < 1 {
		effGap = 0
		cellW = float64(max(12, w)) / 12.0
	}
	sc := func(px int) int { return scaleBoardPx(px, plan.Area, th.UIScale) }

	for i, cm := range cards {
		visList, _ := cm["visibility"].([]any)
		vis := evalVisibility(visList, dashdoc.CardEntityID(cm), states, plan.Area.Dx(), now)
		if !vis && !editMode {
			continue
		}
		spec := dashdoc.CardGrid(cm)
		cols := min(max(spec.Columns, 1), 12)
		ct := strAny(cm, "type")
		// Responsive minimum width: on narrow/high-scale screens, widen cards to full section width
		// before their controls get crushed into unusable slivers.
		candW := int(math.Round(float64(cols)*cellW + float64(cols-1)*float64(effGap)))
		minCardW := sc(140)
		switch ct {
		case "thermostat", "cover":
			minCardW = sc(184)
		case "light":
			minCardW = sc(180)
		case "button":
			minCardW = sc(96)
		}
		if cols < 12 && candW < minCardW && w >= minCardW {
			cols = 12
		}
		if col > 0 && col+cols > 12 {
			curY += lineH + gap
			col = 0
			lineH = 0
		}
		cx := x0 + int(math.Round(float64(col)*(cellW+float64(effGap))))
		cw := int(math.Round(float64(cols)*cellW + float64(cols-1)*float64(effGap)))
		if col+cols == 12 {
			cw = x0 + w - cx
		}
		cw = max(1, cw)
		ch := measureBoardCardHeight(cm, spec, cw, rowUnit, gap, plan.Area, th)
		// Stored in document-relative Y (ContentRect.Min.Y added at render/report time).
		docRect := image.Rect(cx, curY, cx+cw, curY+ch)
		screenApprox := docRect.Add(image.Pt(0, plan.ContentRect.Min.Y))
		cid := dashdoc.CardID(prefix, i, cm)
		act, actCol := boardCardActive(cm, states, th)

		plan.ScrollCards = append(plan.ScrollCards, boardCardItem{
			ID:          cid,
			Type:        ct,
			Raw:         cm,
			View:        viewPath,
			Band:        band,
			Section:     secIdx,
			Index:       i,
			Rect:        docRect,
			Dimmed:      !vis,
			Active:      act,
			ActiveColor: actCol,
			GlassAlpha:  boardCardMinAlpha(blurred, plan.Area.Dx(), plan.Area.Dy(), screenApprox, th),
			HasSurface:  ct != "heading",
		})
		plan.Report.Cards = append(plan.Report.Cards, dashdoc.CardRect{
			ID:      cid,
			Type:    ct,
			View:    viewPath,
			Band:    band,
			Section: max(secIdx, 0),
			Index:   i,
			Rect:    toDocRect(screenApprox),
		})

		lineH = max(lineH, ch)
		col += cols
		if col >= 12 {
			curY += lineH + gap
			col = 0
			lineH = 0
		}
	}
	if col > 0 {
		curY += lineH
	} else if curY > y0 {
		curY -= gap
	}
	return curY
}

func measureBoardCardHeight(cm map[string]any, spec dashdoc.CardGridSpec, w, rowUnit, gap int, area image.Rectangle, th boardTheme) int {
	sc := func(px int) int { return scaleBoardPx(px, area, th.UIScale) }
	touchMin := max(44, sc(44))
	ct := strAny(cm, "type")

	// Always compute the content-safe minimum height so explicit grid_options.rows can never crush controls.
	var minH int
	switch ct {
	case "heading":
		if strAny(cm, "subtitle") != "" {
			minH = sc(64)
		} else {
			minH = sc(42)
		}
	case "thermostat":
		minH = max(sc(242), sc(184)+touchMin+sc(14))
	case "cover":
		minH = max(sc(128), sc(70)+touchMin+sc(14))
	case "tile":
		vertical, _ := cm["vertical"].(bool)
		feats, _ := cm["features"].([]any)
		if len(feats) > 0 {
			if vertical {
				minH = max(sc(170), sc(116)+sc(8)+touchMin+sc(12))
			} else {
				minH = max(sc(124), sc(68)+sc(8)+touchMin+sc(12))
			}
		} else if vertical {
			minH = sc(116)
		} else {
			minH = sc(74)
		}
	case "light":
		minH = max(sc(152), sc(96)+touchMin+sc(12))
	case "clock-weather":
		maxRows := 4
		if fr, ok := toFloatAny(cm["forecast_rows"]); ok {
			maxRows = int(fr)
		}
		hasForecast := maxRows > 0 && len(boards.Get().Forecast(strAny(cm, "entity"))) > 0
		if hasForecast {
			minH = sc(172)
			if w < sc(300) {
				minH = sc(204)
			}
		} else {
			minH = sc(118)
		}
	case "clock":
		minH = sc(108)
	case "mini-media-player":
		minH = max(sc(146), sc(88)+touchMin+sc(12))
		if w < sc(250) {
			minH += sc(28)
		}
	case "sensor":
		minH = sc(98)
	case "mini-graph":
		minH = sc(152)
	case "button":
		minH = sc(90)
	case "navigation":
		minH = max(sc(54), touchMin+sc(8))
	case "badges":
		rows, _ := cm["entities"].([]any)
		perRow := max(1, (w-sc(16))/max(1, sc(110)))
		lines := max(1, (len(rows)+perRow-1)/perRow)
		minH = sc(18) + lines*sc(36) + max(0, lines-1)*sc(8)
	case "entities":
		rows, _ := cm["entities"].([]any)
		rowH := max(sc(48), touchMin)
		minH = sc(26) + max(1, len(rows))*rowH
		if strAny(cm, "title") != "" {
			minH += sc(36)
		}
	case "glance":
		rows, _ := cm["entities"].([]any)
		cols := max(1, min(len(rows), max(1, (w-sc(24))/max(1, sc(96)))))
		cols = min(cols, 4)
		lines := (max(1, len(rows)) + cols - 1) / cols
		minH = sc(26) + lines*sc(78)
		if strAny(cm, "title") != "" {
			minH += sc(32)
		}
	case "markdown":
		content := strAny(cm, "content")
		lines := max(1, strings.Count(content, "\n")+1+len(content)/max(24, w/max(1, sc(10))))
		minH = sc(28) + min(lines, 14)*sc(24)
		if strAny(cm, "title") != "" {
			minH += sc(30)
		}
	case "template":
		minH = sc(76)
	default:
		minH = sc(96)
	}

	if !spec.AutoRows && spec.Rows > 0 {
		reqH := spec.Rows*rowUnit + (spec.Rows-1)*gap
		return max(reqH, minH)
	}
	if ct == "heading" || ct == "navigation" || ct == "badges" || ct == "entities" || ct == "glance" || ct == "markdown" || ct == "template" {
		return minH
	}
	r := max(spec.Rows, 2)
	return max(r*rowUnit+(r-1)*gap, minH)
}

func boardCardActive(cm map[string]any, states map[string]boards.EntityRecord, th boardTheme) (bool, color.RGBA) {
	ent := dashdoc.CardEntityID(cm)
	explicit := strAny(cm, "color")
	col := boardDomainColor(ent, explicit, th)
	if ent == "" {
		return false, col
	}
	rec, ok := states[ent]
	if !ok {
		return false, col
	}
	st := strings.ToLower(rec.State)
	if st == "unavailable" || st == "unknown" || st == "" {
		return false, col
	}
	// If light reports RGB color, tint with the light's real color!
	if rgbAny, ok := rec.Attributes["rgb_color"].([]any); ok && len(rgbAny) == 3 {
		r, _ := toFloatAny(rgbAny[0])
		g, _ := toFloatAny(rgbAny[1])
		b, _ := toFloatAny(rgbAny[2])
		col = color.RGBA{uint8(min(max(r, 0), 255)), uint8(min(max(g, 0), 255)), uint8(min(max(b, 0), 255)), 255}
	}
	dom, _, _ := strings.Cut(ent, ".")
	switch dom {
	case "light", "switch", "fan", "input_boolean", "automation", "remote":
		return st == "on", col
	case "cover":
		return st == "open" || st == "opening", col
	case "lock":
		return st == "unlocked" || st == "unlocking", col
	case "media_player":
		return st == "playing", col
	case "climate":
		return st != "off", col
	case "binary_sensor":
		return st == "on", col
	case "person":
		return st == "home", col
	}
	return false, col
}

// evalVisibility evaluates Home Assistant visibility condition trees (state, numeric_state, screen, time, and/or/not).
func evalVisibility(conds []any, ownEntity string, states map[string]boards.EntityRecord, screenW int, now time.Time) bool {
	for _, raw := range conds {
		cm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if !evalOneCondition(cm, ownEntity, states, screenW, now) {
			return false
		}
	}
	return true
}

func evalOneCondition(cm map[string]any, ownEntity string, states map[string]boards.EntityRecord, screenW int, now time.Time) bool {
	kind := strAny(cm, "condition")
	ent := strAny(cm, "entity")
	if ent == "" {
		ent = strAny(cm, "entity_id")
	}
	if ent == "" {
		ent = ownEntity
	}
	switch kind {
	case "state":
		if ent == "" {
			return false
		}
		rec, ok := states[ent]
		if !ok {
			return false
		}
		if want, has := cm["state"]; has {
			return matchesStateVal(rec.State, want)
		}
		if notWant, has := cm["state_not"]; has {
			return !matchesStateVal(rec.State, notWant)
		}
		return false
	case "numeric_state":
		if ent == "" {
			return false
		}
		rec, ok := states[ent]
		if !ok {
			return false
		}
		val, err := strconv.ParseFloat(rec.State, 64)
		if err != nil {
			return false
		}
		if above, ok := toFloatAny(cm["above"]); ok && val <= above {
			return false
		}
		if below, ok := toFloatAny(cm["below"]); ok && val >= below {
			return false
		}
		return true
	case "screen":
		q := strings.ToLower(strAny(cm, "media_query"))
		if strings.Contains(q, "min-width:") {
			if px := extractPx(q, "min-width:"); px > 0 && screenW < px {
				return false
			}
		}
		if strings.Contains(q, "max-width:") {
			if px := extractPx(q, "max-width:"); px > 0 && screenW > px {
				return false
			}
		}
		return true
	case "time":
		return evalTimeCondition(cm, now)
	case "and":
		sub, _ := cm["conditions"].([]any)
		return evalVisibility(sub, ownEntity, states, screenW, now)
	case "or":
		sub, _ := cm["conditions"].([]any)
		for _, item := range sub {
			if sm, ok := item.(map[string]any); ok && evalOneCondition(sm, ownEntity, states, screenW, now) {
				return true
			}
		}
		return false
	case "not":
		sub, _ := cm["conditions"].([]any)
		return !evalVisibility(sub, ownEntity, states, screenW, now)
	default:
		return true
	}
}

func matchesStateVal(got string, want any) bool {
	switch w := want.(type) {
	case string:
		return got == w
	case []any:
		for _, item := range w {
			if s, ok := item.(string); ok && s == got {
				return true
			}
		}
	}
	return false
}

func extractPx(q, key string) int {
	idx := strings.Index(q, key)
	if idx < 0 {
		return 0
	}
	rest := strings.TrimSpace(q[idx+len(key):])
	var digits strings.Builder
	for _, r := range rest {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		} else {
			break
		}
	}
	n, _ := strconv.Atoi(digits.String())
	return n
}

func evalTimeCondition(cm map[string]any, now time.Time) bool {
	if now.IsZero() {
		now = time.Now()
	}
	if wds, ok := cm["weekdays"].([]any); ok && len(wds) > 0 {
		cur := strings.ToLower(now.Weekday().String()[:3])
		matched := false
		for _, w := range wds {
			if s, ok := w.(string); ok && strings.HasPrefix(strings.ToLower(s), cur) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	curSec := now.Hour()*3600 + now.Minute()*60 + now.Second()
	after, hasAfter := parseClockSec(strAny(cm, "after"))
	before, hasBefore := parseClockSec(strAny(cm, "before"))
	if hasAfter && hasBefore {
		if after <= before {
			return curSec >= after && curSec < before
		}
		return curSec >= after || curSec < before
	}
	if hasAfter {
		return curSec >= after
	}
	if hasBefore {
		return curSec < before
	}
	return true
}

func parseClockSec(s string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) < 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	sec := 0
	if len(parts) >= 3 {
		sec, _ = strconv.Atoi(parts[2])
	}
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return h*3600 + m*60 + sec, true
}

func toDocRect(r image.Rectangle) dashdoc.Rect {
	return dashdoc.Rect{X: r.Min.X, Y: r.Min.Y, W: r.Dx(), H: r.Dy()}
}

func strAny(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func toFloatAny(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}
