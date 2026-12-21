//go:build !dot && !spot && !panel

package display

import (
	"fmt"
	"image"

	"github.com/HuskerMinion/techo5/echod/internal/feature/ytapp"
	"github.com/HuskerMinion/techo5/echod/internal/feature/ytcast"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
)

// Modular, declarative in-app YouTube Options menu (fork-only, FORK.md).
//
// Adding any future YouTube option requires only appending one ytOptionItem entry to the
// appropriate section in ytAppOptionSections() — rendering, device theming, scrolling, hit-testing,
// and tap dispatch all adapt automatically.

type ytOptKind uint8

const (
	ytOptToggle ytOptKind = iota // on/off toggle switch
	ytOptAction                  // button that opens a sub-modal or runs an action
	ytOptCycle                   // multi-choice value pill (ready for future quality/speed options)
)

type ytOptionItem struct {
	ID    string
	Label func() string
	Sub   func() string
	Kind  ytOptKind
	On    func() bool
	Value func() string
	OnTap func(d *Display)
}

type ytOptionSection struct {
	Title func() string
	Items []ytOptionItem
}

// ytAppOptionSections returns the modular list of sections & options displayed inside the
// YouTube app's Options modal. Extend here to add new options cleanly.
func ytAppOptionSections() []ytOptionSection {
	return []ytOptionSection{
		{
			Title: func() string { return tr("ytapp_opt_sec_account") },
			Items: []ytOptionItem{
				{
					ID:    "accounts",
					Label: func() string { return tr("ytapp_accounts") },
					Sub:   ytappAccountsSummary,
					Kind:  ytOptAction,
					Value: func() string { return tr("ytapp_btn_manage") },
					OnTap: func(d *Display) {
						d.ytapp.mu.Lock()
						d.ytapp.optionsOpen = false
						d.ytapp.profilesOpen = true
						d.ytapp.loginOpen = false
						d.ytapp.removeArmID = ""
						d.ytapp.mu.Unlock()
					},
				},
				{
					ID:    "cast_stops",
					Label: func() string { return tr("ytapp_cast_stops") },
					Sub:   func() string { return tr("ytapp_cast_stops_sub") },
					Kind:  ytOptToggle,
					On:    ytcast.StopsWithPhone,
					OnTap: func(d *Display) {
						next := !ytcast.StopsWithPhone()
						safe.Go("youtube cast stops toggle", func() {
							ytcast.Get().SetStopsWithPhone(next)
							d.wake()
						})
					},
				},
			},
		},
		{
			Title: func() string { return tr("ytapp_opt_sec_playback") },
			Items: []ytOptionItem{
				{
					ID:    "adblock",
					Label: func() string { return tr("ytapp_adblock") },
					Sub:   func() string { return tr("ytapp_adblock_sub") },
					Kind:  ytOptToggle,
					On:    func() bool { return ytapp.Get().AdBlockEnabled() },
					OnTap: func(d *Display) {
						next := !ytapp.Get().AdBlockEnabled()
						safe.Go("youtube adblock toggle", func() {
							_ = ytapp.Get().SetAdBlock(next)
							d.ytappReloadFeed()
						})
					},
				},
				{
					ID:    "sponsorblock",
					Label: func() string { return tr("ytapp_sponsorblock") },
					Sub:   func() string { return tr("ytapp_sponsorblock_sub") },
					Kind:  ytOptToggle,
					On:    func() bool { return ytapp.Get().SponsorBlockEnabled() },
					OnTap: func(d *Display) {
						next := !ytapp.Get().SponsorBlockEnabled()
						safe.Go("youtube sponsorblock toggle", func() {
							_ = ytapp.Get().SetSponsorBlock(next)
							d.wake()
						})
					},
				},
				{
					ID:    "dearrow",
					Label: func() string { return tr("ytapp_dearrow") },
					Sub:   func() string { return tr("ytapp_dearrow_sub") },
					Kind:  ytOptToggle,
					On:    func() bool { return ytapp.Get().DeArrowEnabled() },
					OnTap: func(d *Display) {
						next := !ytapp.Get().DeArrowEnabled()
						safe.Go("youtube dearrow toggle", func() {
							_ = ytapp.Get().SetDeArrow(next)
							d.ytappReloadFeed()
						})
					},
				},
			},
		},
	}
}

func ytappAccountsSummary() string {
	profiles := ytapp.Get().Profiles()
	if active, ok := ytapp.Get().ActiveProfile(); ok {
		if len(profiles) > 1 {
			return fmt.Sprintf(tr("ytapp_signed_in_many"), active.Name, len(profiles))
		}
		return fmt.Sprintf(tr("ytapp_signed_in_as"), active.Name)
	}
	if len(profiles) > 0 {
		return fmt.Sprintf(tr("ytapp_guest_with_saved"), len(profiles))
	}
	return tr("ytapp_guest_sub")
}

func ytAppOptionByID(id string) (ytOptionItem, bool) {
	for _, sec := range ytAppOptionSections() {
		for _, it := range sec.Items {
			if it.ID == id {
				return it, true
			}
		}
	}
	return ytOptionItem{}, false
}

// ytDrawOptionsIcon draws a crisp, theme-colored three-slider options glyph centered inside box.
func (r *renderer) ytDrawOptionsIcon(box image.Rectangle) {
	cx := float64(box.Min.X+box.Max.X) / 2
	cy := float64(box.Min.Y+box.Max.Y) / 2
	halfW := r.sf(10)
	stepY := r.sf(6)
	stroke := r.sf(22) / 10
	knobs := [3]float64{-r.sf(4), r.sf(4), -r.sf(2)}
	for i := -1; i <= 1; i++ {
		y := cy + float64(i)*stepY
		r.aaLine(cx-halfW, y, cx+halfW, y, stroke, cream)
		kx := int(cx + knobs[i+1])
		ky := int(y)
		kr := max(r.s(3), 2)
		knob := image.Rect(kx-kr, ky-kr, kx+kr, ky+kr)
		r.roundFill(knob, float64(kr), cream, cream)
	}
}

type ytOptionsMetrics struct {
	sections  []ytOptionSection
	card      image.Rectangle
	listView  image.Rectangle
	secHdrH   int
	rowH      int
	rowGap    int
	secGap    int
	totalH    int
	maxScroll int
	rowRight  int
}

func (r *renderer) ytOptionsLayout() ytOptionsMetrics {
	sections := ytAppOptionSections()
	secHdrH := r.s(28)
	rowH := r.s(60)
	rowGap := r.s(6)
	secGap := r.s(10)

	totalH := r.s(6)
	for si, sec := range sections {
		if si > 0 {
			totalH += secGap
		}
		totalH += secHdrH
		for range sec.Items {
			totalH += rowH + rowGap
		}
	}
	totalH += r.s(8)

	hdrH := r.s(62)
	cw := min(r.s(740), r.w-r.s(56))
	ch := min(r.h-r.s(44), hdrH+totalH+r.s(20))
	card := image.Rect((r.w-cw)/2, (r.h-ch)/2, (r.w+cw)/2, (r.h+ch)/2)
	listView := image.Rect(card.Min.X+r.s(22), card.Min.Y+hdrH+r.s(4), card.Max.X-r.s(22), card.Max.Y-r.s(12))
	maxScroll := max(0, totalH-listView.Dy())
	barReserve := 0
	if maxScroll > 0 {
		barReserve = r.s(12)
	}
	return ytOptionsMetrics{
		sections:  sections,
		card:      card,
		listView:  listView,
		secHdrH:   secHdrH,
		rowH:      rowH,
		rowGap:    rowGap,
		secGap:    secGap,
		totalH:    totalH,
		maxScroll: maxScroll,
		rowRight:  listView.Max.X - barReserve,
	}
}

// ytDrawOptionsChrome draws the Options modal card shadow, frame, title, close button, divider,
// and scrollbar track (without the backdrop scrim), recording modalclose/noop/close zones.
func (r *renderer) ytDrawOptionsChrome(m ytOptionsMetrics, zones *[]ytZone) {
	fc := r.faces()
	card := m.card
	hdrH := r.s(62)
	*zones = append(*zones, ytZone{r: image.Rect(0, 0, r.w, r.h), kind: "modalclose"})
	r.roundShadow(card, r.sf(24), r.sf(22), r.s(8), shadowAlpha()*1.2)
	r.cardTwo(card, r.sf(24), surface(3), surface(2))
	r.roundHighlight(card, r.sf(24))
	*zones = append(*zones, ytZone{r: card, kind: "noop"})

	title := tr("ytapp_options_title")
	r.text(fc.header, title, card.Min.X+r.s(26), card.Min.Y+r.s(41), cream)
	closeR := image.Rect(card.Max.X-r.s(62), card.Min.Y+r.s(10), card.Max.X-r.s(18), card.Min.Y+r.s(54))
	r.roundFill(closeR, r.sf(22), surface(5), surface(4))
	cx, cy := float64(closeR.Min.X+closeR.Max.X)/2, float64(closeR.Min.Y+closeR.Max.Y)/2
	arm := r.sf(7)
	r.aaLine(cx-arm, cy-arm, cx+arm, cy+arm, r.sf(26)/10, cream)
	r.aaLine(cx-arm, cy+arm, cx+arm, cy-arm, r.sf(26)/10, cream)
	*zones = append(*zones, ytZone{r: closeR.Inset(-r.s(6)), kind: "modalclose"})
	r.rule(card.Min.X+r.s(22), card.Max.X-r.s(22), card.Min.Y+hdrH-r.s(2), 1)
	if m.maxScroll > 0 {
		track := image.Rect(m.listView.Max.X-r.s(6), m.listView.Min.Y+r.s(4), m.listView.Max.X, m.listView.Max.Y-r.s(4))
		r.roundFill(track, r.sf(3), surface(4), surface(4))
	}
}

// ytDrawOptionsItems draws all sections & rows starting at originX, originY into r.dst,
// optionally clipping/emitting tap zones against clipRect (when zones != nil).
func (r *renderer) ytDrawOptionsItems(m ytOptionsMetrics, originX, originY int, clipRect image.Rectangle, zones *[]ytZone) {
	fc := r.faces()
	rowW := m.rowRight - m.listView.Min.X
	y := originY + r.s(6)
	for si, sec := range m.sections {
		if si > 0 {
			y += m.secGap
		}
		if y+m.secHdrH > clipRect.Min.Y && y < clipRect.Max.Y {
			r.text(fc.navBold, sec.Title(), originX+r.s(6), y+r.s(20), amber)
		}
		y += m.secHdrH

		for _, it := range sec.Items {
			rr := image.Rect(originX, y, originX+rowW, y+m.rowH)
			y += m.rowH + m.rowGap
			vis := rr.Intersect(clipRect)
			if vis.Empty() {
				continue
			}
			r.roundFill(rr, r.sf(16), surface(4), surface(3))
			r.roundStroke(rr, r.sf(16), r.sf(1), ember)

			ctlLeft := rr.Max.X - r.s(18)
			switch it.Kind {
			case ytOptToggle:
				on := it.On != nil && it.On()
				tw, th := r.s(64), r.s(36)
				trRect := image.Rect(rr.Max.X-tw-r.s(16), rr.Min.Y+(m.rowH-th)/2, rr.Max.X-r.s(16), rr.Min.Y+(m.rowH+th)/2)
				ctlLeft = trRect.Min.X - r.s(14)
				if on {
					r.roundFill(trRect, float64(th)/2, shift(amber, 8), shift(amber, -8))
				} else {
					r.roundFill(trRect, float64(th)/2, surface(6), surface(5))
					r.roundStroke(trRect, float64(th)/2, r.sf(1), ember)
				}
				padK := r.s(4)
				ks := th - 2*padK
				kx := trRect.Min.X + padK
				knobCol := cream
				if on {
					kx = trRect.Max.X - padK - ks
					knobCol = onAccent()
				}
				knob := image.Rect(kx, trRect.Min.Y+padK, kx+ks, trRect.Min.Y+padK+ks)
				r.roundFill(knob, float64(ks)/2, knobCol, knobCol)

			case ytOptAction, ytOptCycle:
				val := ""
				if it.Value != nil {
					val = it.Value()
				}
				bw := max(r.s(104), r.width(fc.navBold, val)+r.s(28))
				bh := r.s(42)
				br := image.Rect(rr.Max.X-bw-r.s(14), rr.Min.Y+(m.rowH-bh)/2, rr.Max.X-r.s(14), rr.Min.Y+(m.rowH+bh)/2)
				ctlLeft = br.Min.X - r.s(14)
				r.roundFill(br, r.sf(14), surface(5), surface(4))
				r.roundStroke(br, r.sf(14), r.sf(1), ember)
				r.text(fc.navBold, val, br.Min.X+(br.Dx()-r.width(fc.navBold, val))/2, br.Min.Y+bh/2+r.s(6), cream)
			}

			textW := ctlLeft - (rr.Min.X + r.s(16))
			lbl := it.Label()
			sub := ""
			if it.Sub != nil {
				sub = it.Sub()
			}
			if sub != "" {
				r.text(fc.labelBold, ytTruncate(r, fc.labelBold, lbl, textW), rr.Min.X+r.s(16), rr.Min.Y+r.s(25), cream)
				r.text(fc.sub, ytTruncate(r, fc.sub, sub, textW), rr.Min.X+r.s(16), rr.Min.Y+r.s(46), dim)
			} else {
				r.text(fc.labelBold, ytTruncate(r, fc.labelBold, lbl, textW), rr.Min.X+r.s(16), rr.Min.Y+m.rowH/2+r.s(6), cream)
			}
			if zones != nil && vis.Dy() >= r.s(12) {
				*zones = append(*zones, ytZone{r: vis, kind: "option", id: it.ID})
			}
		}
	}
}

// ytOptionsRowZones computes visible option tap zones in canvas coordinates at scroll without painting.
func (r *renderer) ytOptionsRowZones(m ytOptionsMetrics, scroll int, zones *[]ytZone) {
	r.ytOptionsRowZonesRange(m, scroll, scroll, scroll+m.listView.Dy(), true, zones)
}

// ytOptionsRowZonesRange computes option tap zones in destination canvas coordinates for rows
// overlapping content [loY, hiY]. When clip is false (during an active GPU scroll animation),
// full unclipped row rectangles are emitted so mid-ease inverse mapping can hit incoming/outgoing
// rows and clip them cleanly against listView at touch time.
func (r *renderer) ytOptionsRowZonesRange(m ytOptionsMetrics, scroll, loY, hiY int, clip bool, zones *[]ytZone) {
	contentY := r.s(6)
	dy := m.listView.Min.Y - scroll
	for si, sec := range m.sections {
		if si > 0 {
			contentY += m.secGap
		}
		contentY += m.secHdrH
		for _, it := range sec.Items {
			rowTop := contentY
			rowBot := contentY + m.rowH
			contentY += m.rowH + m.rowGap
			if rowBot <= loY || rowTop >= hiY {
				continue
			}
			rr := image.Rect(m.listView.Min.X, rowTop+dy, m.rowRight, rowBot+dy)
			if clip {
				vis := rr.Intersect(m.listView)
				if vis.Dy() < r.s(12) {
					continue
				}
				rr = vis
			}
			*zones = append(*zones, ytZone{r: rr, kind: "option", id: it.ID})
		}
	}
}

// ytDrawOptionsModal draws the scrollable, fully device-themed modular YouTube Options overlay
// and returns its maxScroll in pixels.
func (r *renderer) ytDrawOptionsModal(v *ytAppView, zones *[]ytZone) int {
	r.dimAll(0.72)
	m := r.ytOptionsLayout()
	r.ytDrawOptionsChrome(m, zones)

	scroll := min(max(v.optionsScroll, 0), m.maxScroll)
	clipped := r.dst.SubImage(m.listView).(*image.RGBA)
	origDst := r.dst
	r.dst = clipped
	r.ytDrawOptionsItems(m, m.listView.Min.X, m.listView.Min.Y-scroll, m.listView, zones)
	r.dst = origDst

	if m.maxScroll > 0 {
		track := image.Rect(m.listView.Max.X-r.s(6), m.listView.Min.Y+r.s(4), m.listView.Max.X, m.listView.Max.Y-r.s(4))
		thumbLen := max(r.s(36), track.Dy()*m.listView.Dy()/max(m.totalH, 1))
		thumbTop := track.Min.Y + (track.Dy()-thumbLen)*scroll/m.maxScroll
		th := image.Rect(track.Min.X, thumbTop, track.Max.X, thumbTop+thumbLen)
		r.roundFill(th, r.sf(3), lerp(dim, cream, 0.4), lerp(dim, cream, 0.4))
	}
	return m.maxScroll
}
