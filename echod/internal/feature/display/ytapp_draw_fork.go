//go:build !dot && !spot && !panel

package display

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/image/font"
	"rsc.io/qr"

	"github.com/HuskerMinion/techo5/echod/internal/feature/ytapp"
)

// Full-screen native YouTube UI renderer (fork-only, FORK.md).
// Draws top navigation bar (profile pill + tabs + close), optional search bar with live
// autocomplete suggestions and semi-transparent bottom overlay keyboard, 2/3-column 16:9
// video grid with bounded LRU thumbnails, Profile Switcher modal, and QR-code Add Account modal.

type ytGridSpec struct {
	cols             int
	gap              int
	scrollBarReserve int
	gridW            int
	cardW            int
	thumbH           int
	textH            int
	cardH            int
	rowPitch         int
	rows             int
	totalH           int
	maxScroll        int
}

func (r *renderer) ytGridMetrics(view image.Rectangle, itemCount int, loadingMore bool) ytGridSpec {
	cols := 3
	if r.w < 1100 {
		cols = 2
	}
	gap := r.s(18)
	scrollBarReserve := r.s(14)
	gridW := view.Dx() - scrollBarReserve
	cardW := (gridW - gap*(cols-1)) / cols
	thumbH := cardW * 9 / 16
	textH := r.s(86)
	cardH := thumbH + textH
	rowPitch := cardH + gap
	rows := (itemCount + cols - 1) / cols
	totalH := 0
	if rows > 0 {
		totalH = rows*rowPitch - gap + r.s(20)
	}
	if loadingMore {
		totalH += r.s(44)
	}
	return ytGridSpec{
		cols:             cols,
		gap:              gap,
		scrollBarReserve: scrollBarReserve,
		gridW:            gridW,
		cardW:            cardW,
		thumbH:           thumbH,
		textH:            textH,
		cardH:            cardH,
		rowPitch:         rowPitch,
		rows:             rows,
		totalH:           totalH,
		maxScroll:        max(0, totalH-view.Dy()),
	}
}

func (r *renderer) ytappPage(s scene) {
	v := s.ytapp
	if v == nil {
		return
	}
	var zones []ytZone
	maxScroll := 0
	optMaxScroll := 0
	defer func() {
		r.zmu.Lock()
		r.ytZones = ytAppZones{zones: zones, maxScroll: maxScroll, optMaxScroll: optMaxScroll}
		r.zmu.Unlock()
	}()

	fillCanvas(r.dst, surface(0))
	viewRect := r.ytDrawChrome(v, &zones)
	fc := r.faces()

	isPlaylistList := v.tab == ytapp.TabPlaylists && v.openPlaylistID == ""
	hasContent := len(v.items) > 0 || (isPlaylistList && len(v.playlists) > 0)

	switch {
	case v.needsSignIn:
		r.ytDrawSignInPrompt(viewRect, &zones)
	case v.loading && !hasContent:
		msg := tr("ytapp_loading")
		r.text(fc.header, msg, viewRect.Min.X+(viewRect.Dx()-r.width(fc.header, msg))/2, viewRect.Min.Y+viewRect.Dy()/2, dim)
	case v.err != "" && !hasContent:
		r.text(fc.value, v.err, viewRect.Min.X+(viewRect.Dx()-r.width(fc.value, v.err))/2, viewRect.Min.Y+viewRect.Dy()/2, dim)
	case isPlaylistList:
		if len(v.playlists) == 0 {
			msg := tr("ytapp_playlists_empty")
			r.text(fc.value, msg, viewRect.Min.X+(viewRect.Dx()-r.width(fc.value, msg))/2, viewRect.Min.Y+viewRect.Dy()/2, dim)
		} else {
			maxScroll = r.ytDrawPlaylistGrid(viewRect, v, &zones)
		}
	case len(v.items) == 0:
		msg := tr("ytapp_empty")
		if v.tab == ytapp.TabSearch && v.query == "" {
			msg = tr("ytapp_search_hint")
		}
		if !v.typing {
			r.text(fc.value, msg, viewRect.Min.X+(viewRect.Dx()-r.width(fc.value, msg))/2, viewRect.Min.Y+viewRect.Dy()/2, dim)
		}
	default:
		maxScroll = r.ytDrawGrid(viewRect, v, &zones)
	}

	// Live search autocomplete suggestions + semi-transparent bottom overlay keyboard.
	if v.typing {
		kbTop := r.ytBottomKBTop()
		if len(v.suggestions) > 0 {
			r.ytDrawSuggestions(viewRect, kbTop, v.suggestions, &zones)
		}
		r.ytDrawBottomKeyboard(v.shifted, v.symbols)
	}

	// Resolving status pill at bottom center (above keyboard if typing)
	if v.resolving {
		msg := tr("ytapp_starting_video")
		pw := r.width(fc.navBold, msg) + r.s(40)
		ph := r.s(44)
		botY := r.h - r.s(20)
		if v.typing {
			botY = r.ytBottomKBTop() - r.s(12)
		}
		pr := image.Rect((r.w-pw)/2, botY-ph, (r.w+pw)/2, botY)
		r.roundShadow(pr, r.sf(22), r.sf(10), r.s(4), shadowAlpha())
		r.roundFill(pr, r.sf(22), shift(amber, 8), shift(amber, -8))
		r.text(fc.navBold, msg, pr.Min.X+r.s(20), pr.Min.Y+ph/2+r.s(7), onAccent())
	}

	// Modals (drawn on top; their zones are appended last so they intercept taps first)
	if v.optionsOpen {
		optMaxScroll = r.ytDrawOptionsModal(v, &zones)
	} else if v.profilesOpen {
		r.ytDrawProfilesModal(v, &zones)
	} else if v.loginOpen {
		r.ytDrawLoginModal(v, &zones)
	}
}

// ytDrawChrome draws the top bar, optional video-off banner, and optional search bar into r.dst,
// returning the content viewport rectangle below them. Shared by both CPU and Phase 3 GPU paths.
func (r *renderer) ytDrawChrome(v *ytAppView, zones *[]ytZone) image.Rectangle {
	fc := r.faces()
	pad := r.s(20)
	barH := r.s(68)
	barY := r.s(28)

	// --- Top bar: Profile pill (left), Tabs (center), Options + Close buttons (right) ---
	closeSize := r.s(48)
	closeRect := image.Rect(r.w-pad-closeSize, barY+(barH-closeSize)/2, r.w-pad, barY+(barH+closeSize)/2)
	r.roundFill(closeRect, r.sf(24), surface(5), surface(4))
	cx, cy := float64(closeRect.Min.X+closeRect.Max.X)/2, float64(closeRect.Min.Y+closeRect.Max.Y)/2
	arm := r.sf(8)
	r.aaLine(cx-arm, cy-arm, cx+arm, cy+arm, r.sf(26)/10, cream)
	r.aaLine(cx-arm, cy+arm, cx+arm, cy-arm, r.sf(26)/10, cream)
	if zones != nil {
		*zones = append(*zones, ytZone{r: closeRect.Inset(-r.s(6)), kind: "close"})
	}

	optRect := image.Rect(closeRect.Min.X-r.s(10)-closeSize, closeRect.Min.Y, closeRect.Min.X-r.s(10), closeRect.Max.Y)
	r.roundFill(optRect, r.sf(24), surface(5), surface(4))
	r.roundStroke(optRect, r.sf(24), r.sf(1), ember)
	r.ytDrawOptionsIcon(optRect)
	if zones != nil {
		*zones = append(*zones, ytZone{r: optRect.Inset(-r.s(6)), kind: "options"})
	}

	// Profile pill
	profName := tr("ytapp_guest")
	if v.signedIn && v.active.Name != "" {
		profName = v.active.Name
	}
	profLabel := ytTruncate(r, fc.nav, profName, r.s(150))
	avSide := r.s(36)
	profW := avSide + r.s(12) + r.width(fc.nav, profLabel) + r.s(26)
	profH := r.s(48)
	profRect := image.Rect(pad, barY+(barH-profH)/2, pad+profW, barY+(barH+profH)/2)
	r.roundFill(profRect, r.sf(24), surface(4), surface(3))
	r.roundStroke(profRect, r.sf(24), r.sf(1), ember)
	avRect := image.Rect(profRect.Min.X+r.s(6), profRect.Min.Y+(profH-avSide)/2, profRect.Min.X+r.s(6)+avSide, profRect.Min.Y+(profH+avSide)/2)
	r.ytDrawAvatar(avRect, v.active.AvatarURL, profName, v.signedIn)
	r.text(fc.nav, profLabel, avRect.Max.X+r.s(10), profRect.Min.Y+profH/2+r.s(7), cream)
	if zones != nil {
		*zones = append(*zones, ytZone{r: profRect.Inset(-r.s(6)), kind: "profile"})
	}

	// Tabs: Home, Subs, Playlists, History, Search
	type tabSpec struct {
		id    string
		label string
	}
	tabs := []tabSpec{
		{ytapp.TabHome, tr("ytapp_tab_home")},
		{ytapp.TabSubscriptions, tr("ytapp_tab_subs")},
		{ytapp.TabPlaylists, tr("ytapp_tab_playlists")},
		{ytapp.TabHistory, tr("ytapp_tab_history")},
		{ytapp.TabSearch, tr("ytapp_tab_search")},
	}
	tabAreaL := profRect.Max.X + r.s(12)
	tabAreaR := optRect.Min.X - r.s(12)
	tabW := min(r.s(620), max(r.s(260), tabAreaR-tabAreaL))
	tabX0 := tabAreaL + (tabAreaR-tabAreaL-tabW)/2
	segRect := image.Rect(tabX0, barY+(barH-profH)/2, tabX0+tabW, barY+(barH+profH)/2)
	r.roundFill(segRect, r.sf(24), surface(2), surface(2))
	r.roundStroke(segRect, r.sf(24), r.sf(1), ember)
	slotW := segRect.Dx() / len(tabs)
	for i, t := range tabs {
		br := image.Rect(segRect.Min.X+i*slotW+r.s(4), segRect.Min.Y+r.s(4), segRect.Min.X+(i+1)*slotW-r.s(4), segRect.Max.Y-r.s(4))
		fg, face := lerp(dim, cream, 0.35), fc.nav
		if v.tab == t.id {
			r.roundFill(br, r.sf(20), shift(amber, 10), shift(amber, -10))
			fg, face = onAccent(), fc.navBold
		}
		lbl := ytTruncate(r, face, t.label, br.Dx()-r.s(8))
		r.text(face, lbl, br.Min.X+(br.Dx()-r.width(face, lbl))/2, br.Min.Y+br.Dy()/2+r.s(7), fg)
		if zones != nil {
			*zones = append(*zones, ytZone{r: br.Inset(-r.s(4)), kind: "tab", id: t.id})
		}
	}

	contentTop := barY + barH + r.s(8)
	r.rule(pad, r.w-pad, contentTop-r.s(4), 1)

	// Optional video-off banner (theme-blended warning surface)
	if v.videoOff {
		bannerH := r.s(38)
		br := image.Rect(pad, contentTop, r.w-pad, contentTop+bannerH)
		warnTop := lerp(surface(3), color.RGBA{180, 52, 42, 255}, 0.72)
		warnBot := lerp(surface(2), color.RGBA{148, 38, 32, 255}, 0.72)
		r.roundFill(br, r.sf(12), warnTop, warnBot)
		msg := ytTruncate(r, fc.sub, tr("ytapp_video_off_banner"), br.Dx()-r.s(24))
		r.text(fc.sub, msg, br.Min.X+r.s(14), br.Min.Y+bannerH/2+r.s(6), color.RGBA{250, 246, 242, 255})
		contentTop = br.Max.Y + r.s(10)
	}

	// Open playlist sub-header (Back button, playlist title, Play all CTA)
	if v.tab == ytapp.TabPlaylists && v.openPlaylistID != "" {
		hdrH := r.s(48)
		backW := r.s(108)
		backR := image.Rect(pad, contentTop, pad+backW, contentTop+hdrH)
		r.roundFill(backR, r.sf(14), surface(4), surface(3))
		r.roundStroke(backR, r.sf(14), r.sf(1), ember)
		bl := "← " + tr("ytapp_back")
		r.text(fc.navBold, bl, backR.Min.X+(backR.Dx()-r.width(fc.navBold, bl))/2, backR.Min.Y+hdrH/2+r.s(6), cream)
		if zones != nil {
			*zones = append(*zones, ytZone{r: backR.Inset(-r.s(4)), kind: "playlistback"})
		}

		titleRight := r.w - pad
		if len(v.items) > 0 {
			playW := r.s(132)
			playR := image.Rect(r.w-pad-playW, contentTop, r.w-pad, contentTop+hdrH)
			r.roundFill(playR, r.sf(14), shift(amber, 10), shift(amber, -10))
			pl := tr("ytapp_play_all")
			r.text(fc.navBold, pl, playR.Min.X+(playR.Dx()-r.width(fc.navBold, pl))/2, playR.Min.Y+hdrH/2+r.s(6), onAccent())
			if zones != nil {
				*zones = append(*zones, ytZone{r: playR.Inset(-r.s(4)), kind: "playlistplayall"})
			}
			titleRight = playR.Min.X - r.s(14)
		}
		titleX := backR.Max.X + r.s(16)
		pTitle := v.openPlaylistTitle
		if pTitle == "" {
			pTitle = tr("ytapp_tab_playlists")
		}
		r.text(fc.header, ytTruncate(r, fc.header, pTitle, titleRight-titleX), titleX, contentTop+hdrH/2+r.s(9), cream)
		contentTop += hdrH + r.s(12)
	}

	// Search bar on Search tab
	if v.tab == ytapp.TabSearch {
		sbH := r.s(54)
		sbRect := image.Rect(pad, contentTop, r.w-pad, contentTop+sbH)
		r.roundFill(sbRect, r.sf(16), surface(3), surface(2))
		if v.typing {
			r.roundStroke(sbRect, r.sf(16), r.sf(2), amber)
		} else {
			r.roundStroke(sbRect, r.sf(16), r.sf(1), ember)
		}
		shown := v.query
		if v.typing {
			shown = v.draft
		}
		hasClear := shown != "" || v.query != ""
		textRight := sbRect.Max.X - r.s(18)
		if hasClear {
			clrW := r.s(88)
			clrRect := image.Rect(sbRect.Max.X-clrW-r.s(6), sbRect.Min.Y+r.s(6), sbRect.Max.X-r.s(6), sbRect.Max.Y-r.s(6))
			r.roundFill(clrRect, r.sf(12), surface(5), surface(4))
			cl := tr("ytapp_clear")
			r.text(fc.nav, cl, clrRect.Min.X+(clrRect.Dx()-r.width(fc.nav, cl))/2, clrRect.Min.Y+clrRect.Dy()/2+r.s(6), cream)
			if zones != nil {
				*zones = append(*zones, ytZone{r: clrRect, kind: "clearsearch"})
			}
			textRight = clrRect.Min.X - r.s(12)
		}
		availW := textRight - (sbRect.Min.X + r.s(18))
		if v.typing {
			disp := shown
			for r.width(fc.value, disp+"|") > availW && utf8.RuneCountInString(disp) > 1 {
				_, sz := utf8.DecodeRuneInString(disp)
				disp = disp[sz:]
			}
			if disp == "" {
				r.text(fc.value, "|", sbRect.Min.X+r.s(18), sbRect.Min.Y+sbH/2+r.s(8), amber)
				ph := tr("ytapp_search_placeholder")
				r.text(fc.value, ytTruncate(r, fc.value, ph, availW-r.s(14)), sbRect.Min.X+r.s(28), sbRect.Min.Y+sbH/2+r.s(8), dim)
			} else {
				r.text(fc.value, disp+"|", sbRect.Min.X+r.s(18), sbRect.Min.Y+sbH/2+r.s(8), cream)
			}
		} else if shown != "" {
			qText := ytTruncate(r, fc.value, shown, availW)
			r.text(fc.value, qText, sbRect.Min.X+r.s(18), sbRect.Min.Y+sbH/2+r.s(8), cream)
		} else {
			ph := tr("ytapp_search_placeholder")
			r.text(fc.value, ph, sbRect.Min.X+r.s(18), sbRect.Min.Y+sbH/2+r.s(8), dim)
		}
		if zones != nil {
			*zones = append(*zones, ytZone{r: image.Rect(sbRect.Min.X, sbRect.Min.Y, textRight, sbRect.Max.Y), kind: "searchbox"})
		}
		contentTop = sbRect.Max.Y + r.s(12)
	}

	return image.Rect(pad, contentTop, r.w-pad, r.h-r.s(14))
}

// ytDrawSuggestions renders live autocomplete suggestion chips in a translucent dark panel right
// below the search bar (always strictly above kbTop so every suggestion is visible & tappable).
func (r *renderer) ytDrawSuggestions(view image.Rectangle, kbTop int, suggestions []string, zones *[]ytZone) {
	fc := r.faces()
	availH := kbTop - view.Min.Y - r.s(10)
	if availH < r.s(46) || len(suggestions) == 0 {
		return
	}
	cols := 2
	if r.w < 700 {
		cols = 1
	}
	chipH := r.s(42)
	gap := r.s(10)
	padIn := r.s(10)
	maxRows := min(3, max(1, (availH-2*padIn+gap)/(chipH+gap)))
	limit := min(len(suggestions), maxRows*cols)
	rows := (limit + cols - 1) / cols
	panelH := 2*padIn + rows*chipH + (rows-1)*gap
	panel := image.Rect(view.Min.X, view.Min.Y, view.Max.X, view.Min.Y+panelH)

	// Properly anti-aliased rounded themed surface panel (follows active theme & skin, zero square
	// black corners).
	r.roundShadow(panel, r.sf(16), r.sf(12), r.s(4), shadowAlpha())
	r.ytRoundBlend(panel, r.sf(16), surface(2), 0.94)
	r.roundStroke(panel, r.sf(16), r.sf(1), ember)

	chipW := (panel.Dx() - 2*padIn - (cols-1)*gap) / cols
	for i := 0; i < limit; i++ {
		row := i / cols
		col := i % cols
		x0 := panel.Min.X + padIn + col*(chipW+gap)
		y0 := panel.Min.Y + padIn + row*(chipH+gap)
		cr := image.Rect(x0, y0, x0+chipW, y0+chipH)
		r.roundFill(cr, r.sf(12), surface(4), surface(3))
		r.roundStroke(cr, r.sf(12), r.sf(1), ember)
		lbl := ytTruncate(r, fc.nav, suggestions[i], cr.Dx()-r.s(26))
		r.text(fc.nav, lbl, cr.Min.X+r.s(14), cr.Min.Y+chipH/2+r.s(6), cream)
		if zones != nil {
			*zones = append(*zones, ytZone{r: cr, kind: "suggestion", id: suggestions[i]})
		}
	}
}

// ytBottomKBLayout computes the shared geometry of the semi-transparent bottom overlay keyboard.
func (r *renderer) ytBottomKBLayout() (kbTop, keyMargin, keyGap, keyW, keyH int) {
	kbH := min(r.h*46/100, r.s(268))
	kbTop = r.h - kbH
	keyMargin = r.s(18)
	keyGap = r.s(7)
	padTop := r.s(14)
	padBot := r.s(12)
	keyH = (kbH - padTop - padBot - (keyRows-1)*keyGap) / keyRows
	keyW = (r.w - 2*keyMargin - 9*keyGap) / 10
	return kbTop, keyMargin, keyGap, keyW, keyH
}

func (r *renderer) ytBottomKBTop() int {
	kbTop, _, _, _, _ := r.ytBottomKBLayout()
	return kbTop
}

// ytDrawBottomKeyboard overlays a compact, semi-transparent touch keyboard docked at the bottom
// of the screen using the active device theme's surface, ember, amber, and cream palette.
func (r *renderer) ytDrawBottomKeyboard(shifted, symbols bool) {
	kbTop, keyMargin, keyGap, keyW, keyH := r.ytBottomKBLayout()
	panel := image.Rect(0, kbTop, r.w, r.h)
	// Translucent themed surface backdrop so underlying search results peek through gently.
	r.ytRoundBlend(panel, 0, surface(1), 0.86)
	r.rule(0, r.w, kbTop, 1)

	fc := r.faces()
	rowsTop := kbTop + r.s(14)
	pitch := keyW + keyGap

	drawKey := func(rect image.Rectangle, label string, lit bool) {
		if lit {
			r.roundFill(rect, r.sf(10), shift(amber, 8), shift(amber, -10))
		} else {
			r.ytRoundBlend(rect, r.sf(10), surface(4), 0.90)
			r.roundStroke(rect, r.sf(10), r.sf(1), ember)
		}
		face := fc.navBold
		if r.width(face, label) > rect.Dx()-r.s(10) {
			face = fc.sub
		}
		ink := cream
		if lit {
			ink = onAccent()
		}
		m := face.Metrics()
		ty := rect.Min.Y + (rect.Dy()+m.Ascent.Round()-m.Descent.Round())/2
		r.text(face, label, rect.Min.X+(rect.Dx()-r.width(face, label))/2, ty, ink)
	}

	for row := 0; row < 3; row++ {
		letters := keyRowsLetters[row]
		if symbols {
			letters = keyRowsSymbols[row]
		}
		x0 := keyMargin + (10-len(letters))*pitch/2
		y0 := rowsTop + row*(keyH+keyGap)
		for i, ch := range letters {
			label := string(ch)
			if shifted && !symbols {
				label = strings.ToUpper(label)
			}
			drawKey(image.Rect(x0+i*pitch, y0, x0+i*pitch+keyW, y0+keyH), label, false)
		}
		if row == 2 {
			if !symbols {
				drawKey(image.Rect(keyMargin, y0, x0-keyGap, y0+keyH), tr("ui_key_shift"), shifted)
			}
			drawKey(image.Rect(x0+len(letters)*pitch, y0, r.w-keyMargin, y0+keyH), tr("del"), false)
		}
	}
	y0 := rowsTop + 3*(keyH+keyGap)
	sym := "123"
	if symbols {
		sym = "abc"
	}
	drawKey(image.Rect(keyMargin, y0, keyMargin+pitch*2-keyGap, y0+keyH), sym, symbols)
	drawKey(image.Rect(keyMargin+pitch*2, y0, keyMargin+pitch*6-keyGap, y0+keyH), tr("ui_key_space"), false)
	drawKey(image.Rect(keyMargin+pitch*6, y0, keyMargin+pitch*8-keyGap, y0+keyH), tr("cancel"), false)
	drawKey(image.Rect(keyMargin+pitch*8, y0, r.w-keyMargin, y0+keyH), tr("ytapp_search_go"), true)
}

// ytBottomKeyAt maps a tap (x, y) to a key on the semi-transparent bottom keyboard, returning
// inside=true whenever y lies inside the keyboard panel (so taps on gaps never leak through).
func (r *renderer) ytBottomKeyAt(x, y int, symbols bool) (key string, inside bool) {
	kbTop, keyMargin, keyGap, keyW, keyH := r.ytBottomKBLayout()
	if y < kbTop {
		return "", false
	}
	rowsTop := kbTop + r.s(14)
	if y < rowsTop {
		return "", true
	}
	row := (y - rowsTop) / (keyH + keyGap)
	if row < 0 || row >= keyRows {
		return "", true
	}
	pitch := keyW + keyGap
	switch row {
	case 0, 1, 2:
		letters := keyRowsLetters[row]
		if symbols {
			letters = keyRowsSymbols[row]
		}
		x0 := keyMargin + (10-len(letters))*pitch/2
		if row == 2 && !symbols {
			if x >= keyMargin && x < x0 {
				return "shift", true
			}
			if x >= x0+len(letters)*pitch && x <= r.w-keyMargin {
				return "backspace", true
			}
		} else if row == 2 && symbols && x >= x0+len(letters)*pitch && x <= r.w-keyMargin {
			return "backspace", true
		}
		i := (x - x0) / pitch
		if i < 0 || i >= len(letters) || x < x0 {
			return "", true
		}
		return string(letters[i]), true
	default:
		switch {
		case x < keyMargin+pitch*2:
			return "symbols", true
		case x < keyMargin+pitch*6:
			return "space", true
		case x < keyMargin+pitch*8:
			return "cancel", true
		default:
			return "join", true
		}
	}
}

func (r *renderer) ytDrawSignInPrompt(view image.Rectangle, zones *[]ytZone) {
	fc := r.faces()
	cw := min(r.s(640), view.Dx()-r.s(24))
	ch := r.s(290)
	card := image.Rect(view.Min.X+(view.Dx()-cw)/2, view.Min.Y+(view.Dy()-ch)/2, view.Min.X+(view.Dx()+cw)/2, view.Min.Y+(view.Dy()+ch)/2)
	r.roundShadow(card, r.sf(24), r.sf(18), r.s(6), shadowAlpha())
	r.cardTwo(card, r.sf(24), surface(3), surface(2))
	r.roundHighlight(card, r.sf(24))

	title := tr("ytapp_signin_prompt_title")
	r.text(fc.header, title, card.Min.X+(card.Dx()-r.width(fc.header, title))/2, card.Min.Y+r.s(54), cream)

	y := card.Min.Y + r.s(98)
	for _, line := range r.wrapLines(fc.value, tr("ytapp_signin_prompt_body"), card.Dx()-r.s(60)) {
		r.text(fc.value, line, card.Min.X+(card.Dx()-r.width(fc.value, line))/2, y, dim)
		y += r.s(30)
	}

	btnH := r.s(54)
	btnY := card.Max.Y - btnH - r.s(28)
	gap := r.s(16)
	btnW := (card.Dx() - r.s(64) - gap) / 2
	b1 := image.Rect(card.Min.X+r.s(32), btnY, card.Min.X+r.s(32)+btnW, btnY+btnH)
	b2 := image.Rect(b1.Max.X+gap, btnY, b1.Max.X+gap+btnW, btnY+btnH)

	r.roundFill(b1, r.sf(16), shift(amber, 10), shift(amber, -10))
	l1 := tr("ytapp_signin_qr_btn")
	r.text(fc.button, l1, b1.Min.X+(b1.Dx()-r.width(fc.button, l1))/2, b1.Min.Y+btnH/2+r.s(7), onAccent())
	*zones = append(*zones, ytZone{r: b1, kind: "signin"})

	r.roundFill(b2, r.sf(16), surface(5), surface(4))
	r.roundStroke(b2, r.sf(16), r.sf(1), ember)
	l2 := tr("ytapp_search_guest_btn")
	r.text(fc.button, l2, b2.Min.X+(b2.Dx()-r.width(fc.button, l2))/2, b2.Min.Y+btnH/2+r.s(7), cream)
	*zones = append(*zones, ytZone{r: b2, kind: "guestsearch"})
}

func (r *renderer) ytDrawGrid(view image.Rectangle, v *ytAppView, zones *[]ytZone) int {
	sp := r.ytGridMetrics(view, len(v.items), v.loadingMore)
	scroll := min(max(v.scroll, 0), sp.maxScroll)

	firstRow := max(0, scroll/sp.rowPitch)
	lastRow := min(sp.rows-1, (scroll+view.Dy())/sp.rowPitch+1)

	for row := firstRow; row <= lastRow; row++ {
		y := view.Min.Y + row*sp.rowPitch - scroll
		for col := 0; col < sp.cols; col++ {
			idx := row*sp.cols + col
			if idx >= len(v.items) {
				break
			}
			it := v.items[idx]
			x := view.Min.X + col*(sp.cardW+sp.gap)
			cr := image.Rect(x, y, x+sp.cardW, y+sp.cardH)
			vis := cr.Intersect(view)
			if vis.Empty() {
				continue
			}
			r.ytDrawCardTo(&r.paint, cr, view, sp.thumbH, it)
			*zones = append(*zones, ytZone{r: vis, kind: "card", id: it.ID, idx: idx})
		}
	}

	// Scrollbar track/thumb on the right edge
	if sp.maxScroll > 0 {
		track := image.Rect(view.Max.X-r.s(6), view.Min.Y+r.s(4), view.Max.X, view.Max.Y-r.s(4))
		r.roundFill(track, r.sf(3), surface(3), surface(3))
		thumbLen := max(r.s(40), track.Dy()*view.Dy()/max(sp.totalH, 1))
		thumbTop := track.Min.Y + (track.Dy()-thumbLen)*scroll/sp.maxScroll
		th := image.Rect(track.Min.X, thumbTop, track.Max.X, thumbTop+thumbLen)
		r.roundFill(th, r.sf(3), lerp(dim, cream, 0.4), lerp(dim, cream, 0.4))
	}
	return sp.maxScroll
}

// ytDrawCardTo renders one 16:9 video card into target paint p (used by both CPU ytDrawGrid
// and Phase 3 GPU strip rendering in gpu_ytapp_fork.go).
func (r *renderer) ytDrawCardTo(p *paint, cr, clip image.Rectangle, thumbH int, it ytapp.VideoItem) {
	fc := r.faces()
	cardW := cr.Dx()
	x, y := cr.Min.X, cr.Min.Y

	// Card background (follows active theme & skin pack Card surface)
	ytFillClippedOn(p, cr, clip, surface(3))
	trRect := image.Rect(x, y, x+cardW, y+thumbH)
	if thumb := ytPics.thumb(it.ThumbURL, cardW, thumbH, false); thumb != nil {
		tvis := trRect.Intersect(clip)
		if !tvis.Empty() {
			srcPt := image.Pt(tvis.Min.X-trRect.Min.X, tvis.Min.Y-trRect.Min.Y)
			draw.Draw(p.dst, tvis, thumb, srcPt, draw.Src)
		}
	} else {
		ytFillClippedOn(p, trRect, clip, surface(4))
	}

	// Duration badge in bottom-right corner of thumbnail (theme-derived pill, semantic red for LIVE)
	if it.Duration != "" && trRect.Max.Y <= clip.Max.Y && trRect.Max.Y-r.s(28) >= clip.Min.Y {
		bw := r.width(fc.sub, it.Duration) + r.s(14)
		bh := r.s(24)
		br := image.Rect(trRect.Max.X-bw-r.s(8), trRect.Max.Y-bh-r.s(8), trRect.Max.X-r.s(8), trRect.Max.Y-r.s(8))
		ink := cream
		if strings.EqualFold(it.Duration, "LIVE") {
			p.roundFill(br, r.sf(6), color.RGBA{196, 36, 36, 255}, color.RGBA{168, 28, 28, 255})
			ink = color.RGBA{250, 246, 242, 255}
		} else {
			ytRoundBlendOn(p, br, r.sf(6), walnut, 0.88)
		}
		p.text(fc.sub, it.Duration, br.Min.X+r.s(7), br.Min.Y+bh/2+r.s(5), ink)
	}

	// 2-line title + 1-line channel/meta (only draw lines inside clip)
	ty := trRect.Max.Y + r.s(24)
	lines := r.wrapLines(fc.navBold, it.Title, cardW-r.s(16))
	if len(lines) > 2 {
		lines = lines[:2]
		lines[1] = ytTruncate(r, fc.navBold, lines[1]+"…", cardW-r.s(16))
	}
	for _, ln := range lines {
		if ty-r.s(18) >= clip.Min.Y && ty <= clip.Max.Y {
			p.text(fc.navBold, ln, x+r.s(8), ty, cream)
		}
		ty += r.s(24)
	}
	sub := it.Channel
	if it.Meta != "" {
		if sub != "" {
			sub += " · " + it.Meta
		} else {
			sub = it.Meta
		}
	}
	if sub != "" && ty-r.s(16) >= clip.Min.Y && ty <= clip.Max.Y {
		p.text(fc.sub, ytTruncate(r, fc.sub, sub, cardW-r.s(16)), x+r.s(8), ty+r.s(2), dim)
	}
}

// ytPublishGridZones computes the visible card hit zones for a given scroll offset without drawing
// (used by Phase 3 GPU scrolling so taps hit the exact visible card).
func (r *renderer) ytPublishGridZones(view image.Rectangle, v *ytAppView, scroll int, zones *[]ytZone) ytGridSpec {
	sp := r.ytGridMetrics(view, len(v.items), v.loadingMore)
	if sp.rows == 0 {
		return sp
	}
	scroll = min(max(scroll, 0), sp.maxScroll)
	firstRow := max(0, scroll/sp.rowPitch)
	lastRow := min(sp.rows-1, (scroll+view.Dy())/sp.rowPitch+1)
	for row := firstRow; row <= lastRow; row++ {
		y := view.Min.Y + row*sp.rowPitch - scroll
		for col := 0; col < sp.cols; col++ {
			idx := row*sp.cols + col
			if idx >= len(v.items) {
				break
			}
			x := view.Min.X + col*(sp.cardW+sp.gap)
			cr := image.Rect(x, y, x+sp.cardW, y+sp.cardH)
			if vis := cr.Intersect(view); !vis.Empty() {
				*zones = append(*zones, ytZone{r: vis, kind: "card", id: v.items[idx].ID, idx: idx})
			}
		}
	}
	return sp
}

// ytDrawPlaylistGrid draws the user's playlists in the same themed 2/3-column grid layout.
func (r *renderer) ytDrawPlaylistGrid(view image.Rectangle, v *ytAppView, zones *[]ytZone) int {
	fc := r.faces()
	sp := r.ytGridMetrics(view, len(v.playlists), false)
	scroll := min(max(v.scroll, 0), sp.maxScroll)

	firstRow := max(0, scroll/sp.rowPitch)
	lastRow := min(sp.rows-1, (scroll+view.Dy())/sp.rowPitch+1)

	for row := firstRow; row <= lastRow; row++ {
		y := view.Min.Y + row*sp.rowPitch - scroll
		for col := 0; col < sp.cols; col++ {
			idx := row*sp.cols + col
			if idx >= len(v.playlists) {
				break
			}
			pl := v.playlists[idx]
			x := view.Min.X + col*(sp.cardW+sp.gap)
			cr := image.Rect(x, y, x+sp.cardW, y+sp.cardH)
			vis := cr.Intersect(view)
			if vis.Empty() {
				continue
			}
			ytFillClippedOn(&r.paint, cr, view, surface(3))
			trRect := image.Rect(x, y, x+sp.cardW, y+sp.thumbH)
			if thumb := ytPics.thumb(pl.ThumbURL, sp.cardW, sp.thumbH, false); thumb != nil {
				tvis := trRect.Intersect(view)
				if !tvis.Empty() {
					srcPt := image.Pt(tvis.Min.X-trRect.Min.X, tvis.Min.Y-trRect.Min.Y)
					draw.Draw(r.dst, tvis, thumb, srcPt, draw.Src)
				}
			} else {
				ytFillClippedOn(&r.paint, trRect, view, surface(4))
			}

			// Playlist count badge in bottom-right of thumbnail
			badge := pl.Count
			if badge == "" {
				badge = tr("ytapp_tab_playlists")
			}
			if trRect.Max.Y <= view.Max.Y && trRect.Max.Y-r.s(28) >= view.Min.Y {
				bw := r.width(fc.sub, badge) + r.s(14)
				bh := r.s(24)
				br := image.Rect(trRect.Max.X-bw-r.s(8), trRect.Max.Y-bh-r.s(8), trRect.Max.X-r.s(8), trRect.Max.Y-r.s(8))
				ytRoundBlendOn(&r.paint, br, r.sf(6), walnut, 0.88)
				r.text(fc.sub, badge, br.Min.X+r.s(7), br.Min.Y+bh/2+r.s(5), cream)
			}

			// Title + subtitle
			ty := trRect.Max.Y + r.s(24)
			lines := r.wrapLines(fc.navBold, pl.Title, sp.cardW-r.s(16))
			if len(lines) > 2 {
				lines = lines[:2]
				lines[1] = ytTruncate(r, fc.navBold, lines[1]+"…", sp.cardW-r.s(16))
			}
			for _, ln := range lines {
				if ty-r.s(18) >= view.Min.Y && ty <= view.Max.Y {
					r.text(fc.navBold, ln, x+r.s(8), ty, cream)
				}
				ty += r.s(24)
			}
			if pl.Subtitle != "" && ty-r.s(16) >= view.Min.Y && ty <= view.Max.Y {
				r.text(fc.sub, ytTruncate(r, fc.sub, pl.Subtitle, sp.cardW-r.s(16)), x+r.s(8), ty+r.s(2), dim)
			}
			*zones = append(*zones, ytZone{r: vis, kind: "playlist", id: pl.ID, idx: idx})
		}
	}

	if sp.maxScroll > 0 {
		track := image.Rect(view.Max.X-r.s(6), view.Min.Y+r.s(4), view.Max.X, view.Max.Y-r.s(4))
		r.roundFill(track, r.sf(3), surface(3), surface(3))
		thumbLen := max(r.s(40), track.Dy()*view.Dy()/max(sp.totalH, 1))
		thumbTop := track.Min.Y + (track.Dy()-thumbLen)*scroll/sp.maxScroll
		th := image.Rect(track.Min.X, thumbTop, track.Max.X, thumbTop+thumbLen)
		r.roundFill(th, r.sf(3), lerp(dim, cream, 0.4), lerp(dim, cream, 0.4))
	}
	return sp.maxScroll
}

func (r *renderer) ytDrawProfilesModal(v *ytAppView, zones *[]ytZone) {
	fc := r.faces()
	r.dimAll(0.72)
	*zones = append(*zones, ytZone{r: image.Rect(0, 0, r.w, r.h), kind: "modalclose"})

	cw := min(r.s(640), r.w-r.s(64))
	rowH := r.s(68)
	maxVisible := min(len(v.profiles), 5)
	ch := r.s(170) + (maxVisible+1)*rowH
	ch = min(ch, r.h-r.s(48))
	card := image.Rect((r.w-cw)/2, (r.h-ch)/2, (r.w+cw)/2, (r.h+ch)/2)
	r.roundShadow(card, r.sf(24), r.sf(22), r.s(8), shadowAlpha()*1.2)
	r.cardTwo(card, r.sf(24), surface(3), surface(2))
	r.roundHighlight(card, r.sf(24))
	*zones = append(*zones, ytZone{r: card, kind: "noop"}) // consume taps inside card

	title := tr("ytapp_accounts")
	r.text(fc.header, title, card.Min.X+r.s(28), card.Min.Y+r.s(48), cream)
	closeR := image.Rect(card.Max.X-r.s(66), card.Min.Y+r.s(16), card.Max.X-r.s(20), card.Min.Y+r.s(62))
	r.roundFill(closeR, r.sf(23), surface(5), surface(4))
	cx, cy := float64(closeR.Min.X+closeR.Max.X)/2, float64(closeR.Min.Y+closeR.Max.Y)/2
	arm := r.sf(7)
	r.aaLine(cx-arm, cy-arm, cx+arm, cy+arm, r.sf(26)/10, cream)
	r.aaLine(cx-arm, cy+arm, cx+arm, cy-arm, r.sf(26)/10, cream)
	*zones = append(*zones, ytZone{r: closeR.Inset(-r.s(6)), kind: "modalclose"})

	y := card.Min.Y + r.s(78)
	for i, p := range v.profiles {
		if i >= maxVisible {
			break
		}
		rr := image.Rect(card.Min.X+r.s(22), y, card.Max.X-r.s(22), y+rowH-r.s(8))
		bg := surface(4)
		if p.Active {
			bg = shift(surface(4), 10)
		}
		r.roundFill(rr, r.sf(16), bg, bg)
		if p.Active {
			r.roundStroke(rr, r.sf(16), r.sf(2), amber)
		}
		av := image.Rect(rr.Min.X+r.s(12), rr.Min.Y+r.s(10), rr.Min.X+r.s(52), rr.Min.Y+r.s(50))
		r.ytDrawAvatar(av, p.AvatarURL, p.Name, true)

		remW := r.s(104)
		remR := image.Rect(rr.Max.X-remW-r.s(10), rr.Min.Y+r.s(10), rr.Max.X-r.s(10), rr.Max.Y-r.s(10))
		remBg := surface(5)
		remInk := cream
		remLbl := tr("ytapp_remove")
		if v.removeArmID == p.ID {
			remBg = lerp(surface(4), color.RGBA{188, 46, 42, 255}, 0.80)
			remInk = color.RGBA{250, 246, 242, 255}
			remLbl = tr("ytapp_remove_confirm")
		}
		r.roundFill(remR, r.sf(12), remBg, remBg)
		r.text(fc.sub, remLbl, remR.Min.X+(remR.Dx()-r.width(fc.sub, remLbl))/2, remR.Min.Y+remR.Dy()/2+r.s(5), remInk)

		textW := remR.Min.X - av.Max.X - r.s(20)
		r.text(fc.labelBold, ytTruncate(r, fc.labelBold, p.Name, textW), av.Max.X+r.s(14), rr.Min.Y+r.s(28), cream)
		sub := p.Handle
		if p.NeedsAuth {
			sub = tr("ytapp_needs_signin")
		} else if p.Active {
			if sub != "" {
				sub += " · " + tr("ytapp_active")
			} else {
				sub = tr("ytapp_active")
			}
		}
		if sub != "" {
			r.text(fc.sub, ytTruncate(r, fc.sub, sub, textW), av.Max.X+r.s(14), rr.Min.Y+r.s(50), dim)
		}

		*zones = append(*zones, ytZone{r: image.Rect(rr.Min.X, rr.Min.Y, remR.Min.X, rr.Max.Y), kind: "pickprofile", id: p.ID})
		*zones = append(*zones, ytZone{r: remR, kind: "removeprofile", id: p.ID})
		y += rowH
	}

	// Guest row
	gr := image.Rect(card.Min.X+r.s(22), y, card.Max.X-r.s(22), y+rowH-r.s(8))
	r.roundFill(gr, r.sf(16), surface(4), surface(4))
	if !v.signedIn {
		r.roundStroke(gr, r.sf(16), r.sf(2), amber)
	}
	gav := image.Rect(gr.Min.X+r.s(12), gr.Min.Y+r.s(10), gr.Min.X+r.s(52), gr.Min.Y+r.s(50))
	r.ytDrawAvatar(gav, "", "G", false)
	r.text(fc.labelBold, tr("ytapp_guest_mode"), gav.Max.X+r.s(14), gr.Min.Y+r.s(36), cream)
	*zones = append(*zones, ytZone{r: gr, kind: "pickguest"})

	// Add account primary button at bottom
	addH := r.s(54)
	addR := image.Rect(card.Min.X+r.s(22), card.Max.Y-addH-r.s(20), card.Max.X-r.s(22), card.Max.Y-r.s(20))
	r.roundFill(addR, r.sf(16), shift(amber, 10), shift(amber, -10))
	al := tr("ytapp_add_account_qr")
	r.text(fc.button, al, addR.Min.X+(addR.Dx()-r.width(fc.button, al))/2, addR.Min.Y+addH/2+r.s(7), onAccent())
	*zones = append(*zones, ytZone{r: addR, kind: "addaccount"})
}

func (r *renderer) ytDrawLoginModal(v *ytAppView, zones *[]ytZone) {
	fc := r.faces()
	r.dimAll(0.75)
	*zones = append(*zones, ytZone{r: image.Rect(0, 0, r.w, r.h), kind: "logincancel"})

	cw := min(r.s(820), r.w-r.s(44))
	ch := min(r.s(420), r.h-r.s(44))
	card := image.Rect((r.w-cw)/2, (r.h-ch)/2, (r.w+cw)/2, (r.h+ch)/2)
	r.roundShadow(card, r.sf(24), r.sf(22), r.s(8), shadowAlpha()*1.2)
	r.cardTwo(card, r.sf(24), surface(3), surface(2))
	r.roundHighlight(card, r.sf(24))
	*zones = append(*zones, ytZone{r: card, kind: "noop"})

	title := tr("ytapp_qr_title")
	r.text(fc.header, title, card.Min.X+r.s(28), card.Min.Y+r.s(48), cream)

	login := v.login
	btnH := r.s(50)
	btnY := card.Max.Y - btnH - r.s(22)

	switch {
	case login.Loading:
		msg := tr("ytapp_qr_loading")
		r.text(fc.value, msg, card.Min.X+(card.Dx()-r.width(fc.value, msg))/2, card.Min.Y+card.Dy()/2, dim)
		cancelR := image.Rect(card.Max.X-r.s(170), btnY, card.Max.X-r.s(28), btnY+btnH)
		r.roundFill(cancelR, r.sf(14), surface(5), surface(4))
		cl := tr("cancel")
		r.text(fc.button, cl, cancelR.Min.X+(cancelR.Dx()-r.width(fc.button, cl))/2, cancelR.Min.Y+btnH/2+r.s(7), cream)
		*zones = append(*zones, ytZone{r: cancelR, kind: "logincancel"})

	case login.Err != "":
		y := card.Min.Y + r.s(130)
		for _, line := range r.wrapLines(fc.value, login.Err, card.Dx()-r.s(64)) {
			r.text(fc.value, line, card.Min.X+(card.Dx()-r.width(fc.value, line))/2, y, cream)
			y += r.s(32)
		}
		retryR := image.Rect(card.Min.X+r.s(28), btnY, card.Min.X+r.s(220), btnY+btnH)
		r.roundFill(retryR, r.sf(14), shift(amber, 10), shift(amber, -10))
		rl := tr("ytapp_try_again")
		r.text(fc.button, rl, retryR.Min.X+(retryR.Dx()-r.width(fc.button, rl))/2, retryR.Min.Y+btnH/2+r.s(7), onAccent())
		*zones = append(*zones, ytZone{r: retryR, kind: "loginretry"})

		cancelR := image.Rect(card.Max.X-r.s(170), btnY, card.Max.X-r.s(28), btnY+btnH)
		r.roundFill(cancelR, r.sf(14), surface(5), surface(4))
		cl := tr("cancel")
		r.text(fc.button, cl, cancelR.Min.X+(cancelR.Dx()-r.width(fc.button, cl))/2, cancelR.Min.Y+btnH/2+r.s(7), cream)
		*zones = append(*zones, ytZone{r: cancelR, kind: "logincancel"})

	default:
		// Left side: symmetrically centered QR code inside a crisp white rounded card.
		qrFrameSide := min(r.s(248), card.Dy()-r.s(110))
		qrFrame := image.Rect(card.Min.X+r.s(28), card.Min.Y+r.s(80), card.Min.X+r.s(28)+qrFrameSide, card.Min.Y+r.s(80)+qrFrameSide)
		r.ytDrawCenteredQR(login.QRURL, qrFrame)

		// Right side: instructions + dynamically sized amber-bordered code pill + waiting status.
		rx := qrFrame.Max.X + r.s(30)
		rw := card.Max.X - rx - r.s(28)
		y := qrFrame.Min.Y + r.s(22)
		for _, line := range r.wrapLines(fc.value, tr("ytapp_qr_step1"), rw) {
			r.text(fc.value, line, rx, y, cream)
			y += r.s(28)
		}
		urlLabel := strings.TrimPrefix(login.VerificationURL, "https://")
		if urlLabel == "" {
			urlLabel = "google.com/device"
		}
		r.text(fc.sub, ytTruncate(r, fc.sub, fmt.Sprintf(tr("ytapp_qr_step2"), urlLabel), rw), rx, y+r.s(8), dim)
		y += r.s(28)

		// Measure user code and pick the largest face that fits comfortably inside rw with padding.
		code := login.UserCode
		codeFace, codeBox := r.ytCodeBoxLayout(code, rx, y, rw)
		r.roundFill(codeBox, r.sf(14), surface(5), surface(4))
		r.roundStroke(codeBox, r.sf(14), r.sf(2), amber)
		m := codeFace.Metrics()
		tw := r.width(codeFace, code)
		tx := codeBox.Min.X + (codeBox.Dx()-tw)/2
		ty := codeBox.Min.Y + (codeBox.Dy()+m.Ascent.Round()-m.Descent.Round())/2
		r.text(codeFace, code, tx, ty, cream)

		waitMsg := tr("ytapp_qr_waiting")
		if rem := time.Until(login.ExpiresAt).Round(time.Minute); rem > 0 {
			waitMsg = fmt.Sprintf("%s (%dm)", waitMsg, max(1, int(rem.Minutes())))
		}
		r.text(fc.sub, ytTruncate(r, fc.sub, waitMsg, rw), rx, codeBox.Max.Y+r.s(28), dim)

		cancelR := image.Rect(card.Max.X-r.s(170), btnY, card.Max.X-r.s(28), btnY+btnH)
		r.roundFill(cancelR, r.sf(14), surface(5), surface(4))
		cl := tr("cancel")
		r.text(fc.button, cl, cancelR.Min.X+(cancelR.Dx()-r.width(fc.button, cl))/2, cancelR.Min.Y+btnH/2+r.s(7), cream)
		*zones = append(*zones, ytZone{r: cancelR, kind: "logincancel"})
	}
}

// ytCodeBoxLayout chooses the font face and bounding box for the device activation code so the
// amber border always surrounds the entire code with generous, balanced padding on all 4 sides.
func (r *renderer) ytCodeBoxLayout(code string, rx, y, maxW int) (font.Face, image.Rectangle) {
	fc := r.faces()
	padX := r.s(44)
	face := fc.header
	if r.width(face, code)+padX > maxW {
		face = fc.labelBold
	}
	if r.width(face, code)+padX > maxW {
		face = fc.navBold
	}
	tw := r.width(face, code)
	m := face.Metrics()
	ascent, descent := m.Ascent.Round(), m.Descent.Round()
	boxW := min(maxW, max(r.s(240), tw+padX))
	if tw+r.s(20) > boxW {
		boxW = min(maxW, tw+r.s(20))
	}
	boxH := max(r.s(62), ascent+descent+r.s(26))
	return face, image.Rect(rx, y, rx+boxW, y+boxH)
}

// ytDrawCenteredQR draws a white rounded card with the QR matrix centered symmetrically inside
// it so all four margins around the QR code are equal.
func (r *renderer) ytDrawCenteredQR(text string, frame image.Rectangle) {
	white := color.RGBA{255, 255, 255, 255}
	r.roundFill(frame, r.sf(16), white, white)
	if text == "" {
		return
	}
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return
	}
	// Reserve an even outer margin + quiet zone; compute exact integer module size and center it.
	inner := frame.Inset(r.s(10))
	n := c.Size + 4
	px := min(inner.Dx(), inner.Dy()) / n
	if px < 1 {
		return
	}
	matSide := c.Size * px
	x0 := frame.Min.X + (frame.Dx()-matSide)/2
	y0 := frame.Min.Y + (frame.Dy()-matSide)/2
	black := image.NewUniform(color.Black)
	for y := 0; y < c.Size; y++ {
		for x := 0; x < c.Size; x++ {
			if c.Black(x, y) {
				m := image.Rect(x0+x*px, y0+y*px, x0+(x+1)*px, y0+(y+1)*px)
				draw.Draw(r.dst, m, black, image.Point{}, draw.Src)
			}
		}
	}
}

func (r *renderer) ytDrawAvatar(box image.Rectangle, avatarURL, name string, signedIn bool) {
	if avatarURL != "" {
		if img := ytPics.thumb(avatarURL, box.Dx(), box.Dy(), true); img != nil {
			draw.Draw(r.dst, box, img, image.Point{}, draw.Over)
			return
		}
	}
	bg := surface(6)
	fg := cream
	if signedIn {
		bg = amber
		fg = onAccent()
	}
	rad := float64(min(box.Dx(), box.Dy())) / 2
	r.roundFill(box, rad, bg, bg)
	initial := "G"
	if name != "" {
		ru, _ := utf8.DecodeRuneInString(strings.TrimSpace(name))
		if ru != utf8.RuneError {
			initial = strings.ToUpper(string(ru))
		}
	}
	fc := r.faces()
	r.text(fc.navBold, initial, box.Min.X+(box.Dx()-r.width(fc.navBold, initial))/2, box.Min.Y+box.Dy()/2+r.s(7), fg)
}

func ytFillClippedOn(p *paint, rect, clip image.Rectangle, col color.RGBA) {
	vis := rect.Intersect(clip)
	if vis.Empty() {
		return
	}
	if vis == rect {
		p.roundFill(rect, p.sf(14), col, col)
		return
	}
	draw.Draw(p.dst, vis, &image.Uniform{col}, image.Point{}, draw.Src)
}

// ytRoundBlend draws an anti-aliased translucent rounded rectangle onto r.dst using the active
// theme color col at opacity alpha in [0, 1], with zero square-corner bleed.
func (r *renderer) ytRoundBlend(b image.Rectangle, rad float64, col color.RGBA, alpha float64) {
	ytRoundBlendOn(&r.paint, b, rad, col, alpha)
}

func ytRoundBlendOn(p *paint, b image.Rectangle, rad float64, col color.RGBA, alpha float64) {
	vis := b.Intersect(p.dst.Bounds())
	if vis.Empty() || alpha <= 0 {
		return
	}
	if rad <= 0.5 {
		for y := vis.Min.Y; y < vis.Max.Y; y++ {
			p.blendSpan(y, vis.Min.X, vis.Max.X, col, alpha)
		}
		return
	}
	x0, y0, x1, y1 := rectF(b)
	corner := min(int(rad)+2, b.Dx()/2)
	for y := vis.Min.Y; y < vis.Max.Y; y++ {
		py := float64(y) + 0.5
		leftEnd := min(b.Min.X+corner, b.Max.X)
		rightStart := max(b.Max.X-corner, leftEnd)
		for x := max(b.Min.X-1, vis.Min.X); x < min(leftEnd, vis.Max.X); x++ {
			cov := clamp01(0.5 - rrDist(float64(x)+0.5, py, x0, y0, x1, y1, rad))
			if cov > 0 {
				p.blendAt(x, y, col, cov*alpha)
			}
		}
		spanL := max(leftEnd, vis.Min.X)
		spanR := min(rightStart, vis.Max.X)
		if spanR > spanL {
			p.blendSpan(y, spanL, spanR, col, alpha)
		}
		for x := max(rightStart, vis.Min.X); x < min(b.Max.X+1, vis.Max.X); x++ {
			cov := clamp01(0.5 - rrDist(float64(x)+0.5, py, x0, y0, x1, y1, rad))
			if cov > 0 {
				p.blendAt(x, y, col, cov*alpha)
			}
		}
	}
}

func ytTruncate(r *renderer, face font.Face, s string, maxW int) string {
	if maxW <= 0 || r.width(face, s) <= maxW {
		return s
	}
	ell := "…"
	ew := r.width(face, ell)
	if ew >= maxW {
		return ell
	}
	runes := []rune(s)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if r.width(face, string(runes[:mid]))+ew <= maxW {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo == 0 {
		return ell
	}
	return strings.TrimSpace(string(runes[:lo])) + ell
}
