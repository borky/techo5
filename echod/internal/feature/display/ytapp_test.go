//go:build !dot && !spot && !panel

package display

import (
	"container/list"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/ytapp"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/screen"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/touch"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

// The Settings rows and the Drawer tab are gated by the same switch: off, only the toggle shows;
// on, the toggle plus Open and Manage, and the Drawer tab appears.
func TestYTAppSettingsAndDrawerGating(t *testing.T) {
	t.Cleanup(ytapp.SetStateFileForTest(filepath.Join(t.TempDir(), "ytapp.json")))
	if ytapp.Enabled() {
		t.Fatal("the standalone YouTube app must start disabled")
	}
	rows := ytappSettingsRows()
	if len(rows) != 1 || rows[0].id != "ytapp" || rows[0].kind != ctlToggle || rows[0].on {
		t.Fatalf("disabled settings rows = %+v, want the toggle alone, off", rows)
	}
	if ytappDrawerTabEnabled() {
		t.Error("the Drawer tab must stay hidden while the app is disabled")
	}

	if err := ytapp.Get().SetEnabled(true); err != nil {
		t.Fatalf("SetEnabled(true): %v", err)
	}

	rows = ytappSettingsRows()
	if len(rows) != 2 {
		t.Fatalf("enabled settings rows = %+v, want toggle + Open only (options live inside the YouTube app)", rows)
	}
	if rows[0].id != "ytapp" || rows[0].kind != ctlToggle || !rows[0].on {
		t.Errorf("toggle row = %+v, want on", rows[0])
	}
	if rows[1].id != "ytapp_open" || rows[1].kind != ctlButton {
		t.Errorf("open row = %+v", rows[1])
	}
	if !ytappDrawerTabEnabled() {
		t.Error("the Drawer tab must appear while the app is enabled")
	}
}

// ytZoneKinds counts the non-empty tap zones a frame published, by kind.
func ytZoneKinds(r *renderer) map[string]int {
	r.zmu.Lock()
	defer r.zmu.Unlock()
	m := map[string]int{}
	for _, z := range r.ytZones.zones {
		if !z.r.Empty() {
			m[z.kind]++
		}
	}
	return m
}

// ytSampleVideos is the feed the render tests draw: six videos across two rows, long enough titles
// to wrap and a mixture of LIVE and played durations.
func ytSampleVideos() []ytapp.VideoItem {
	return []ytapp.VideoItem{
		{ID: "aaaaaaaaaaa", Title: "Lo-Fi Beats to Relax & Study To — Late Night Radio", Channel: "Lofi Girl", Meta: "14K watching", Duration: "LIVE", ThumbURL: "preview://1"},
		{ID: "bbbbbbbbbbb", Title: "Building a Mali GPU Compositor on an Echo Show 8", Channel: "Embedded Lab", Meta: "82K views · 3 days ago", Duration: "18:42", ThumbURL: "preview://2"},
		{ID: "ccccccccccc", Title: "4K Alpine Morning Drone Tour — Swiss Alps", Channel: "Aerial Views", Meta: "1.2M views · 2 weeks ago", Duration: "11:05", ThumbURL: "preview://3"},
		{ID: "ddddddddddd", Title: "Home Assistant 2026 Voice & Dashboards Deep Dive", Channel: "Smart Home Weekly", Meta: "49K views · 1 day ago", Duration: "24:15", ThumbURL: "preview://4"},
		{ID: "eeeeeeeeeee", Title: "Acoustic Guitar Evening Sessions (Live Studio)", Channel: "Wood & Strings", Meta: "210K views · 1 month ago", Duration: "42:10", ThumbURL: "preview://5"},
		{ID: "fffffffffff", Title: "Espresso Dial-In Guide: Light vs Medium Roast", Channel: "Coffee Craft", Meta: "330K views · 5 days ago", Duration: "9:38", ThumbURL: "preview://6"},
	}
}

// ytSampleSuggestions are the live autocomplete chips the search keyboard draws over the results.
func ytSampleSuggestions() []string {
	return []string{"lofi beats", "lofi hip hop radio", "lofi study music", "lofi jazz"}
}

// Every page of the standalone YouTube app draws without panicking and publishes the tap zones its
// buttons need: the sign-in prompt, the video grid, the Profile Switcher, the QR Login modal and
// the typing keyboard.
func TestYTAppRenderZonesAndKeyboard(t *testing.T) {
	newR := func() *renderer {
		return newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	}
	wantZone := func(t *testing.T, r *renderer, kind string) {
		t.Helper()
		if ytZoneKinds(r)[kind] == 0 {
			t.Errorf("no non-empty %q tap zone published", kind)
		}
	}

	savePreview := func(name string, img *image.RGBA) {
		dir := os.Getenv("YTAPP_PREVIEW_DIR")
		if dir == "" {
			return
		}
		_ = os.MkdirAll(dir, 0o755)
		f, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			return
		}
		_ = png.Encode(f, img)
		_ = f.Close()
	}

	t.Run("guest sign-in prompt", func(t *testing.T) {
		r := newR()
		r.ytappPage(scene{ytapp: &ytAppView{tab: ytapp.TabHome, needsSignIn: true}})
		wantZone(t, r, "signin")
		wantZone(t, r, "guestsearch")
		savePreview("ytapp_1_guest_signin", r.dst)
	})

	t.Run("video grid", func(t *testing.T) {
		r := newR()
		sample := ytSampleVideos()
		if os.Getenv("YTAPP_PREVIEW_DIR") != "" {
			// Seed colorful synthetic 16:9 thumbnails into ytPics so previews look realistic without network calls.
			palettes := [][2]color.RGBA{
				{{48, 36, 98, 255}, {182, 86, 134, 255}},
				{{24, 72, 92, 255}, {58, 162, 178, 255}},
				{{36, 84, 58, 255}, {148, 184, 96, 255}},
				{{98, 52, 30, 255}, {214, 136, 62, 255}},
				{{72, 34, 56, 255}, {168, 92, 82, 255}},
				{{44, 56, 88, 255}, {108, 146, 204, 255}},
			}
			// Match 3-col Show 8 cardW = (1280 - 40 - 14 - 36)/3 = 396, thumbH = 396*9/16 = 222
			cw := (show8Wide - 2*r.s(20) - r.s(14) - 2*r.s(18)) / 3
			ch := cw * 9 / 16
			ytPics.mu.Lock()
			if ytPics.kept == nil {
				ytPics.kept = map[string]*list.Element{}
			}
			ytPics.mu.Unlock()
			for i, it := range sample {
				img := image.NewRGBA(image.Rect(0, 0, cw, ch))
				c0, c1 := palettes[i][0], palettes[i][1]
				for y := 0; y < ch; y++ {
					for x := 0; x < cw; x++ {
						tx := float64(x) / float64(max(cw-1, 1))
						ty := float64(y) / float64(max(ch-1, 1))
						u := 0.6*tx + 0.4*ty
						img.SetRGBA(x, y, color.RGBA{
							R: uint8(float64(c0.R)*(1-u) + float64(c1.R)*u),
							G: uint8(float64(c0.G)*(1-u) + float64(c1.G)*u),
							B: uint8(float64(c0.B)*(1-u) + float64(c1.B)*u),
							A: 255,
						})
					}
				}
				key := fmt.Sprintf("%s|%dx%d|false", it.ThumbURL, cw, ch)
				ytPics.mu.Lock()
				el := ytPics.order.PushFront(&ytPicEntry{key: key, img: img})
				ytPics.kept[key] = el
				ytPics.mu.Unlock()
			}
		}
		r.ytappPage(scene{ytapp: &ytAppView{
			tab:      ytapp.TabHome,
			signedIn: true,
			active:   ytapp.ProfileSummary{ID: "p1", Name: "Alex", Active: true},
			items:    sample,
		}})
		kinds := ytZoneKinds(r)
		if kinds["card"] != len(sample) {
			t.Errorf("card zones = %d, want one per video (%d)", kinds["card"], len(sample))
		}
		savePreview("ytapp_2_home_grid", r.dst)
	})

	t.Run("profile switcher", func(t *testing.T) {
		r := newR()
		v := &ytAppView{
			tab: ytapp.TabHome, signedIn: true, profilesOpen: true,
			active: ytapp.ProfileSummary{ID: "p1", Name: "Alice", Active: true},
			profiles: []ytapp.ProfileSummary{
				{ID: "p1", Name: "Alice", Handle: "@alice", Active: true},
				{ID: "p2", Name: "Bob", Handle: "@bob"},
			},
		}
		r.ytappPage(scene{ytapp: v})
		wantZone(t, r, "pickprofile")
		wantZone(t, r, "removeprofile")
		wantZone(t, r, "pickguest")
		wantZone(t, r, "addaccount")
		savePreview("ytapp_3_profile_switcher", r.dst)
	})

	t.Run("QR login", func(t *testing.T) {
		r := newR()
		// A real Google TV device code is eleven characters in three groups, not the nine of a
		// placeholder: the code box has to size itself for that.
		const code = "KPM-NRT-WXZ"
		v := &ytAppView{
			tab: ytapp.TabHome, loginOpen: true,
			login: ytapp.LoginStatus{
				Active:          true,
				UserCode:        code,
				QRURL:           "https://www.google.com/device?user_code=" + code,
				VerificationURL: "https://www.google.com/device",
				ExpiresAt:       time.Now().Add(10 * time.Minute),
			},
		}
		r.ytappPage(scene{ytapp: v})
		wantZone(t, r, "logincancel")
		savePreview("ytapp_4_qr_login", r.dst)
	})

	t.Run("typing keyboard", func(t *testing.T) {
		r := newR()
		sample := ytSampleVideos()
		sugs := ytSampleSuggestions()
		// The keyboard is an overlay: the search results stay drawn underneath it and the live
		// suggestion chips sit above it, every one of them tappable.
		r.ytappPage(scene{ytapp: &ytAppView{
			tab: ytapp.TabSearch, typing: true, draft: "lofi", shifted: false,
			items: sample, suggestions: sugs,
		}})
		kbTop := r.ytBottomKBTop()
		kinds := ytZoneKinds(r)
		if kinds["suggestion"] != len(sugs) {
			t.Errorf("suggestion zones = %d, want one per suggestion (%d)", kinds["suggestion"], len(sugs))
		}
		// The results are still behind the keyboard, and every chip is above it.
		if kinds["card"] == 0 {
			t.Error("the search results vanished behind the keyboard; they must stay drawn under it")
		}
		r.zmu.Lock()
		for _, z := range r.ytZones.zones {
			if z.kind == "suggestion" && (z.r.Max.Y > kbTop || z.r.Empty()) {
				t.Errorf("suggestion zone %q at %v is not clear of the keyboard (top %d)", z.id, z.r, kbTop)
			}
		}
		r.zmu.Unlock()
		savePreview("ytapp_5_search_keyboard", r.dst)
	})
}

func TestYTAppDrawnFlagClearsWhenCovered(t *testing.T) {
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	r.draw(scene{now: time.Now(), ytapp: &ytAppView{tab: ytapp.TabHome, needsSignIn: true}})
	if !r.ytappDrawn.Load() {
		t.Fatal("ytappDrawn should be true after drawing ytapp page")
	}
	// When another frame draws without s.ytapp (e.g. camera over ytapp), ytappDrawn and ytZones clear.
	r.draw(scene{now: time.Now()})
	if r.ytappDrawn.Load() {
		t.Fatal("ytappDrawn must clear when ytapp is not drawn")
	}
	r.zmu.Lock()
	n := len(r.ytZones.zones)
	r.zmu.Unlock()
	if n != 0 {
		t.Fatalf("stale ytZones left behind: %d", n)
	}
}

// ytOpenDisplay is a Display with a Show 8 renderer and the standalone YouTube app switched on, so
// gestures, scenes and the away guard all see the same state the device would.
func ytOpenDisplay(t *testing.T) (*Display, *renderer) {
	t.Helper()
	t.Cleanup(ytapp.SetStateFileForTest(filepath.Join(t.TempDir(), "ytapp.json")))
	if err := ytapp.Get().SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	return &Display{poke: make(chan struct{}, 1), r: r}, r
}

// The activation code Google hands out is eleven characters in three groups ("KPM-NRT-WXZ"), not
// the nine of a placeholder. The amber box around it has to grow with the code and still leave
// padding on all four sides inside the room the QR modal gives it.
func TestYTAppQRCodeBoxFitsLongCodes(t *testing.T) {
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))

	// The QR modal's own geometry: the code sits to the right of the QR frame, with rw left over.
	cw := min(r.s(820), r.w-r.s(44))
	ch := min(r.s(420), r.h-r.s(44))
	card := image.Rect((r.w-cw)/2, (r.h-ch)/2, (r.w+cw)/2, (r.h+ch)/2)
	qrSide := min(r.s(248), card.Dy()-r.s(110))
	rx := card.Min.X + r.s(28) + qrSide + r.s(30)
	rw := card.Max.X - rx - r.s(28)
	if rw <= 0 {
		t.Fatalf("the QR modal leaves no room for the code (rw = %d)", rw)
	}
	y := card.Min.Y + r.s(80) + qrSide/2

	for _, code := range []string{"ABCD-EFGH", "KPM-NRT-WXZ", "WXYZ-1234-ABCD"} {
		face, box := r.ytCodeBoxLayout(code, rx, y, rw)
		if face == nil {
			t.Fatalf("%q: no font face chosen", code)
		}
		tw := r.width(face, code)
		if box.Empty() {
			t.Fatalf("%q: empty code box %v", code, box)
		}
		// The border must sit outside the text with padding on both sides.
		if tw+r.s(20) > box.Dx() {
			t.Errorf("%q: text %dpx plus %dpx padding does not fit the %dpx code box %v",
				code, tw, r.s(20), box.Dx(), box)
		}
		// ... and the box must never spill past the room the modal handed it.
		if box.Max.X > rx+rw {
			t.Errorf("%q: code box %v runs past the room's right edge at %d", code, box, rx+rw)
		}
		// The glyphs must fit vertically too, with room for the border.
		m := face.Metrics()
		if box.Dy() < m.Ascent.Round()+m.Descent.Round()+r.s(20) {
			t.Errorf("%q: code box %dpx tall cannot hold %dpx of glyph plus %dpx padding",
				code, box.Dy(), m.Ascent.Round()+m.Descent.Round(), r.s(20))
		}
		if box.Min.X != rx || box.Min.Y != y {
			t.Errorf("%q: code box %v does not start where the modal put it (%d,%d)", code, box, rx, y)
		}
	}
}

// A horizontal drag in the middle of the screen belongs to the app; only a swipe that starts at the
// left edge puts a modal away or leaves YouTube altogether. Without that split, scrolling a feed
// sideways drops the owner back to the clock mid-video.
func TestYTAppSwipesMiddleVsLeftEdge(t *testing.T) {
	d, _ := ytOpenDisplay(t)

	showing := func() bool { return d.ytappShowing() }
	snapshot := func() (open, typing, profiles, login bool) {
		d.ytapp.mu.Lock()
		defer d.ytapp.mu.Unlock()
		return d.ytapp.open, d.ytapp.typing, d.ytapp.profilesOpen, d.ytapp.loginOpen
	}

	d.openYouTube()
	if !showing() {
		t.Fatal("openYouTube did not open the app")
	}

	// A swipe across the middle of the screen is swallowed, whichever way it goes.
	d.ytappGesture(touch.Gesture{Kind: touch.SwipeRight, X: 640, Y: 400})
	if !showing() {
		t.Error("a middle-of-screen swipe right closed YouTube")
	}
	d.ytappGesture(touch.Gesture{Kind: touch.SwipeLeft, X: 640, Y: 400})
	if !showing() {
		t.Error("a middle-of-screen swipe left closed YouTube")
	}

	// The same swipe started at the left edge leaves the app.
	d.ytappGesture(touch.Gesture{Kind: touch.SwipeRight, X: 20, Y: 400})
	if showing() {
		t.Error("a left-edge swipe right did not close YouTube")
	}

	// While the keyboard is up, a left-edge swipe only puts the keyboard away.
	d.openYouTube()
	d.ytapp.mu.Lock()
	d.ytapp.typing = true
	d.ytapp.mu.Unlock()
	d.ytappGesture(touch.Gesture{Kind: touch.SwipeRight, X: 20, Y: 400})
	open, typing, _, _ := snapshot()
	if !open || !showing() {
		t.Errorf("a left-edge swipe right with the keyboard up closed the app: open=%v showing=%v", open, showing())
	}
	if typing {
		t.Error("a left-edge swipe right with the keyboard up left the keyboard up")
	}

	// A modal open: the middle swipes it stays up, the left edge puts it away but not the app.
	for _, modal := range []string{"profiles", "login"} {
		d.openYouTube()
		d.ytapp.mu.Lock()
		d.ytapp.typing = false
		d.ytapp.profilesOpen, d.ytapp.loginOpen = modal == "profiles", modal == "login"
		d.ytapp.mu.Unlock()

		d.ytappGesture(touch.Gesture{Kind: touch.SwipeRight, X: 640, Y: 400})
		_, _, profiles, login := snapshot()
		if !profiles && !login {
			t.Errorf("a middle-of-screen swipe right dismissed the %s modal", modal)
		}
		if !showing() {
			t.Errorf("a middle-of-screen swipe right closed YouTube over the %s modal", modal)
		}

		d.ytappGesture(touch.Gesture{Kind: touch.SwipeRight, X: 20, Y: 400})
		_, _, profiles, login = snapshot()
		if profiles || login {
			t.Errorf("a left-edge swipe right did not dismiss the %s modal", modal)
		}
		if !showing() {
			t.Errorf("dismissing the %s modal closed YouTube as well", modal)
		}
	}
}

// The bottom keyboard is an overlay, so a tap has to be read as a key only inside its panel, and
// every key it draws has to answer to the finger that lands on it.
func TestYTAppBottomKeyboardAndSuggestions(t *testing.T) {
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	kbTop, keyMargin, keyGap, keyW, keyH := r.ytBottomKBLayout()
	rowsTop := kbTop + r.s(14)
	pitch := keyW + keyGap
	rowY := func(row int) int { return rowsTop + row*(keyH+keyGap) + keyH/2 }
	lettX := func(letters string, row, i int) int {
		x0 := keyMargin + (10-len(letters))*pitch/2
		return x0 + i*pitch + keyW/2
	}

	// Above the panel is not the keyboard: the tap belongs to the page underneath.
	if key, inside := r.ytBottomKeyAt(640, kbTop-1, false); inside || key != "" {
		t.Errorf("ytBottomKeyAt(640, %d) = %q, %v; want no key and inside=false above the panel", kbTop-1, key, inside)
	}
	// The strip between the panel's top and its first row is inside it, but on no key.
	if key, inside := r.ytBottomKeyAt(640, kbTop+r.s(2), false); !inside || key != "" {
		t.Errorf("ytBottomKeyAt(640, %d) = %q, %v; want no key and inside=true on the panel's lip", kbTop+r.s(2), key, inside)
	}

	// Letters on all three rows, in both layouts.
	for row, letters := range keyRowsLetters {
		for i, ch := range letters {
			if key, inside := r.ytBottomKeyAt(lettX(letters, row, i), rowY(row), false); !inside || key != string(ch) {
				t.Errorf("ytBottomKeyAt(%d, %d) = %q, %v; want %q", lettX(letters, row, i), rowY(row), key, inside, ch)
			}
		}
	}
	for row, letters := range keyRowsSymbols {
		for i, ch := range letters {
			if key, inside := r.ytBottomKeyAt(lettX(letters, row, i), rowY(row), true); !inside || key != string(ch) {
				t.Errorf("symbols: ytBottomKeyAt(%d, %d) = %q, %v; want %q", lettX(letters, row, i), rowY(row), key, inside, ch)
			}
		}
	}

	// The row-2 extras and the bottom row's four wide keys.
	shiftX := keyMargin + r.s(4)
	if key, inside := r.ytBottomKeyAt(shiftX, rowY(2), false); !inside || key != "shift" {
		t.Errorf("ytBottomKeyAt(%d, %d) = %q, %v; want shift", shiftX, rowY(2), key, inside)
	}
	backspaceX := keyMargin + (10-len(keyRowsLetters[2]))*pitch/2 + len(keyRowsLetters[2])*pitch + r.s(8)
	if key, inside := r.ytBottomKeyAt(backspaceX, rowY(2), false); !inside || key != "backspace" {
		t.Errorf("ytBottomKeyAt(%d, %d) = %q, %v; want backspace", backspaceX, rowY(2), key, inside)
	}
	bottom := rowY(3)
	for _, k := range []struct {
		x    int
		want string
	}{
		{keyMargin + r.s(4), "symbols"},
		{keyMargin + pitch*3, "space"},
		{keyMargin + pitch*7, "cancel"},
		{r.w - keyMargin - r.s(8), "join"},
	} {
		if key, inside := r.ytBottomKeyAt(k.x, bottom, false); !inside || key != k.want {
			t.Errorf("ytBottomKeyAt(%d, %d) = %q, %v; want %q", k.x, bottom, key, inside, k.want)
		}
	}

	// --- tapping a suggestion chip searches for it ---
	d, dr := ytOpenDisplay(t)
	sample, sugs := ytSampleVideos(), ytSampleSuggestions()
	d.ytapp.mu.Lock()
	d.ytapp.open = true
	d.ytapp.tab = ytapp.TabSearch
	d.ytapp.typing = true
	d.ytapp.draft = "lofi"
	d.ytapp.items = sample
	d.ytapp.suggestions = sugs
	d.ytapp.mu.Unlock()

	var s scene
	d.ytappScene(&s)
	if s.ytapp == nil {
		t.Fatal("ytappScene published no view for the open app")
	}
	dr.ytappPage(s)

	r.zmu.Lock()
	var target ytZone
	for _, z := range dr.ytZones.zones {
		if z.kind == "suggestion" && z.id == sugs[1] {
			target = z
		}
	}
	r.zmu.Unlock()
	if target.r.Empty() {
		t.Fatalf("no suggestion zone for %q", sugs[1])
	}
	d.ytappGesture(touch.Gesture{
		Kind: touch.Tap,
		X:    (target.r.Min.X + target.r.Max.X) / 2,
		Y:    (target.r.Min.Y + target.r.Max.Y) / 2,
	})
	d.ytapp.mu.Lock()
	q, typing, left := d.ytapp.query, d.ytapp.typing, d.ytapp.suggestions
	fetchGen := d.ytapp.fetchGen
	d.ytapp.mu.Unlock()
	// The tap starts a feed reload whose answer is of no interest here: retire it at once rather
	// than leave a goroutine writing into state the test is done with.
	d.ytapp.mu.Lock()
	d.ytapp.fetchGen = fetchGen + 1
	d.ytapp.mu.Unlock()
	if q != sugs[1] {
		t.Errorf("tapping a suggestion set query = %q, want %q", q, sugs[1])
	}
	if typing {
		t.Error("tapping a suggestion left the keyboard up")
	}
	if len(left) != 0 {
		t.Errorf("tapping a suggestion left %q on screen, want the chips cleared", left)
	}

	// --- a tap on empty background above the keyboard puts it away ---
	d.ytapp.mu.Lock()
	d.ytapp.typing = true
	d.ytapp.mu.Unlock()
	d.ytappScene(&s)
	dr.ytappPage(s)
	dr.zmu.Lock()
	zones := append([]ytZone(nil), dr.ytZones.zones...)
	dr.zmu.Unlock()

	freeX, freeY, found := 0, 0, false
	for y := dr.ytBottomKBTop() - r.s(4); y > r.s(160) && !found; y -= r.s(6) {
		for x := r.s(20); x < dr.w-r.s(20); x += r.s(8) {
			pt := image.Pt(x, y)
			hit := false
			for _, z := range zones {
				if pt.In(z.r) {
					hit = true
					break
				}
			}
			if !hit {
				freeX, freeY, found = x, y, true
				break
			}
		}
	}
	if !found {
		t.Fatal("no empty spot above the keyboard to tap")
	}
	d.ytappGesture(touch.Gesture{Kind: touch.Tap, X: freeX, Y: freeY})
	d.ytapp.mu.Lock()
	typing = d.ytapp.typing
	d.ytapp.mu.Unlock()
	if typing {
		t.Errorf("tapping empty background at (%d,%d) left the keyboard up", freeX, freeY)
	}
	if !d.ytappShowing() {
		t.Error("tapping empty background closed YouTube instead of only the keyboard")
	}
}

// The screen must not go dark for an empty room while the YouTube app is on it: someone is looking
// at a video, however still they sit.
func TestYTAppPreventsAwayScreenOff(t *testing.T) {
	d, _ := ytOpenDisplay(t)
	d.openYouTube()
	if !d.ytappShowing() {
		t.Fatal("the YouTube app must be on screen for this test")
	}

	awayDark.mu.Lock()
	awayDark.dark, awayDark.wasOn, awayDark.litAt = false, true, time.Now()
	awayDark.mu.Unlock()
	t.Cleanup(func() {
		awayDark.mu.Lock()
		awayDark.dark, awayDark.wasOn, awayDark.litAt = false, false, time.Time{}
		awayDark.mu.Unlock()
	})

	d.on = true
	now := time.Now()
	// busy is fed straight from ytappShowing: the app on screen is the room's somebody.
	if d.awayTick(now, d.on, d.ytappShowing(), false, false) {
		t.Error("awayTick changed the screen while the YouTube app was on it")
	}
	awayDark.mu.Lock()
	dark := awayDark.dark
	awayDark.mu.Unlock()
	if dark {
		t.Error("the screen was marked dark for an empty room with the YouTube app up")
	}
	if !d.on {
		t.Error("the screen was turned off with the YouTube app up")
	}
}

// fxReleaseRecorder stands in for the device's texture release, recording which slots were freed.
type fxReleaseRecorder struct{ released []uint32 }

func (f *fxReleaseRecorder) ReleaseFXTexture(slot uint32) { f.released = append(f.released, slot) }

// The GPU YouTube path shares two texture slots with the settings scroller. It must not run over a
// scene something else is already drawing, must notice a changed feed or a newly decoded thumbnail,
// and must give up only the slots it still owns.
func TestGPUYTAppSlotsZonesAndBlockers(t *testing.T) {
	at := time.Date(2026, 12, 20, 14, 7, 0, 0, time.Local)
	clean := scene{
		now:   at,
		ytapp: &ytAppView{tab: ytapp.TabHome, items: ytSampleVideos()},
	}
	if gpuYTAppBlocked(clean) {
		t.Error("a clean YouTube scene must not be blocked from the GPU path")
	}
	blockers := []struct {
		name string
		set  func(scene) scene
	}{
		{"showCamera", func(s scene) scene { s.showCamera = true; return s }},
		{"showSheet", func(s scene) scene { s.showSheet = true; return s }},
		{"showVideo", func(s scene) scene { s.showVideo = true; return s }},
		{"cue", func(s scene) scene { s.cue = "replying"; return s }},
		{"volSlider", func(s scene) scene { s.volSlider.open = true; return s }},
		{"appsPop", func(s scene) scene { s.appsPop = true; return s }},
	}
	for _, b := range blockers {
		if !gpuYTAppBlocked(b.set(clean)) {
			t.Errorf("%s must block the GPU YouTube path", b.name)
		}
	}
	// Transient Mode B overlays (including pulsing critical notifications) stay on GPU YouTube and
	// activate Mode B compositing.
	modeBOverlays := []struct {
		name string
		set  func(scene) scene
	}{
		{"showVolume", func(s scene) scene { s.showVolume = true; return s }},
		{"popup", func(s scene) scene { s.popup = &hass.Event{}; return s }},
		{"showNotification", func(s scene) scene { s.showNotification = true; return s }},
		{"notifyPulse", func(s scene) scene { s.showNotification = true; s.notifyPulse = 0.5; return s }},
		{"streaming", func(s scene) scene { s.streaming = true; return s }},
	}
	for _, ov := range modeBOverlays {
		sc := ov.set(clean)
		if gpuYTAppBlocked(sc) {
			t.Errorf("%s should compose via Mode B over GPU YouTube instead of blocking", ov.name)
		}
		if !gpuOverlayActive(sc) {
			t.Errorf("%s must activate Mode B overlay compositing", ov.name)
		}
	}

	// --- per-row dirty tracking: layout key vs per-row hashes ---
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	view := image.Rect(0, 200, show8Wide, show8High-r.s(14))
	items := []ytapp.VideoItem{
		{ID: "aaaaaaaaaaa", Title: "Lo-fi", Channel: "Lofi Girl", ThumbURL: "preview://row0"},
		{ID: "bbbbbbbbbbb", Title: "Jazz", Channel: "Cafe", ThumbURL: "preview://row0b"},
		{ID: "ccccccccccc", Title: "Ambient", Channel: "Space", ThumbURL: "preview://row0c"},
		{ID: "ddddddddddd", Title: "Synthwave", Channel: "Retro", ThumbURL: "preview://row1"},
	}
	sp := r.ytGridMetrics(view, len(items), false)
	if sp.rows < 2 {
		t.Fatalf("expected >=2 rows for 4 items, got %d (cols=%d)", sp.rows, sp.cols)
	}
	baseLayout := hashYTAppLayout("style", view, sp, len(items), false)
	row0Base := hashYTAppRow(sp, items, 0)
	row1Base := hashYTAppRow(sp, items, 1)

	if hashYTAppLayout("style", view, sp, 0, false) == baseLayout {
		t.Error("an emptied feed must change the layout key")
	}
	if hashYTAppLayout("style", view, sp, len(items), true) == baseLayout {
		t.Error("a loading-more footer must change the layout key")
	}
	renamed := append([]ytapp.VideoItem(nil), items...)
	renamed[3].Title = "Synthwave (renamed)"
	if hashYTAppRow(sp, renamed, 1) == row1Base {
		t.Error("a changed title on row 1 must change row 1's hash")
	}
	if hashYTAppRow(sp, renamed, 0) != row0Base {
		t.Error("a changed title on row 1 must NOT dirty row 0")
	}

	// A thumbnail arriving for row 1 must dirty ONLY row 1 — leaving layoutKey and row 0 untouched!
	key := fmt.Sprintf("%s|%dx%d|false", items[3].ThumbURL, sp.cardW, sp.thumbH)
	thumb := image.NewRGBA(image.Rect(0, 0, sp.cardW, sp.thumbH))
	ytPics.mu.Lock()
	if ytPics.kept == nil {
		ytPics.kept = map[string]*list.Element{}
	}
	el := ytPics.order.PushFront(&ytPicEntry{key: key, img: thumb})
	ytPics.kept[key] = el
	ytPics.mu.Unlock()
	t.Cleanup(func() {
		ytPics.mu.Lock()
		ytPics.order.Remove(el)
		delete(ytPics.kept, key)
		ytPics.mu.Unlock()
	})
	if !ytPics.has(items[3].ThumbURL, sp.cardW, sp.thumbH, false) {
		t.Fatal("the seeded thumbnail is not in the cache")
	}
	if hashYTAppLayout("style", view, sp, len(items), false) != baseLayout {
		t.Error("a newly decoded thumbnail must NOT invalidate layoutKey")
	}
	if hashYTAppRow(sp, items, 0) != row0Base {
		t.Error("a thumbnail arriving on row 1 must NOT dirty row 0")
	}
	if hashYTAppRow(sp, items, 1) == row1Base {
		t.Error("a newly decoded thumbnail on row 1 must dirty row 1")
	}

	// --- slot ownership: Settings takes the chrome slot, YouTube keeps only the list ---
	var g gpuUIState
	rec := &fxReleaseRecorder{}
	g.claimSlot(fxTexChrome, fxOwnerYTApp)
	g.claimSlot(fxTexList, fxOwnerYTApp)
	g.ytapp.chromeGen = 7
	g.ytapp.ring.slot, g.ytapp.ring.owner, g.ytapp.ring.gen = fxSlotStrip, fxOwnerYTApp, 9
	if g.texOwner[fxTexChrome] != fxOwnerYTApp || g.texOwner[fxTexList] != fxOwnerYTApp {
		t.Fatalf("slots after claiming: chrome=%v list=%v, want both %v",
			g.texOwner[fxTexChrome], g.texOwner[fxTexList], fxOwnerYTApp)
	}

	g.claimSlot(fxTexChrome, fxOwnerScroll)
	if g.ytapp.chromeGen != 0 {
		t.Errorf("chromeGen = %d after Settings claimed the chrome slot, want 0", g.ytapp.chromeGen)
	}
	if g.ytapp.ring.gen != 9 {
		t.Errorf("ring.gen = %d while YouTube still owns the list slot, want it kept at 9", g.ytapp.ring.gen)
	}

	g.resetYTApp(rec)
	if len(rec.released) != 1 || rec.released[0] != fxTexList {
		t.Errorf("resetYTApp released %v, want only slot %d (fxTexList)", rec.released, fxTexList)
	}
	if g.texOwner[fxTexList] != fxOwnerNone {
		t.Errorf("list slot owner = %v after release, want %v", g.texOwner[fxTexList], fxOwnerNone)
	}
	if g.texOwner[fxTexChrome] != fxOwnerScroll {
		t.Errorf("chrome slot owner = %v, want it left with %v rather than taken back", g.texOwner[fxTexChrome], fxOwnerScroll)
	}
	if g.ytapp.chromeGen != 0 || g.ytapp.ring.gen != 0 || g.ytapp.kbGen != 0 {
		t.Error("resetYTApp left cached surface state behind")
	}

	// Keyboard overlay claims t4 (fxSlotDrawer) while typing; Drawer opening later cleanly displaces it.
	g.claimSlot(fxSlotDrawer, fxOwnerYTApp)
	g.ytapp.kbGen = 11
	g.claimSlot(fxSlotDrawer, fxOwnerSlide)
	if g.ytapp.kbGen != 0 {
		t.Errorf("kbGen = %d after Drawer claimed fxSlotDrawer, want 0", g.ytapp.kbGen)
	}

	// --- the GPU frame's hit zones match what the CPU grid draws ---
	published := make([]ytZone, 0, 8)
	got := r.ytPublishGridZones(view, &ytAppView{items: items}, 0, &published)
	if got.rows == 0 || got.totalH <= 0 {
		t.Fatalf("grid metrics for one item: %+v", got)
	}
	cards := 0
	for _, z := range published {
		if z.kind == "card" && !z.r.Empty() {
			cards++
		}
	}
	if cards != len(items) {
		t.Errorf("published %d card zones for %d items", cards, len(items))
	}

	// --- a GPU early return must not leave the app flagged as drawn ---
	r.ytappDrawn.Store(true)
	r.clearGPUOverlays(image.Rectangle{}, true)
	if r.ytappDrawn.Load() {
		t.Error("clearGPUOverlays left ytappDrawn set; a tap would go to a page no longer on screen")
	}
}

func TestYTAppPlaylistsTabAndNavigation(t *testing.T) {
	d, r := ytOpenDisplay(t)

	pls := []ytapp.PlaylistItem{
		{ID: "PLcarols", Title: "Colinde de Crăciun", Count: "18 videos", Subtitle: "Updated today"},
		{ID: "PLfocus", Title: "Deep Focus", Count: "42 videos", Subtitle: "Private"},
	}
	d.ytapp.mu.Lock()
	d.ytapp.open = true
	d.ytapp.tab = ytapp.TabPlaylists
	d.ytapp.playlists = pls
	d.ytapp.mu.Unlock()

	r.ytappPage(scene{ytapp: &ytAppView{
		tab:       ytapp.TabPlaylists,
		signedIn:  true,
		playlists: pls,
	}})
	kinds := ytZoneKinds(r)
	if kinds["playlist"] != 2 {
		t.Fatalf("playlist zones = %d, want 2", kinds["playlist"])
	}
	if kinds["tab"] != 5 {
		t.Fatalf("tab zones = %d, want 5 (Home/Subs/Playlists/History/Search)", kinds["tab"])
	}

	// Tap first playlist -> opens playlist view.
	r.zmu.Lock()
	var plRect image.Rectangle
	for _, z := range r.ytZones.zones {
		if z.kind == "playlist" && z.id == "PLcarols" {
			plRect = z.r
			break
		}
	}
	r.zmu.Unlock()
	d.ytappGesture(touch.Gesture{Kind: touch.Tap, X: plRect.Min.X + 10, Y: plRect.Min.Y + 10})
	d.ytapp.mu.Lock()
	d.ytapp.fetchGen++ // retire background reload
	openID, openTitle := d.ytapp.openPlaylistID, d.ytapp.openPlaylistTitle
	d.ytapp.mu.Unlock()
	if openID != "PLcarols" || openTitle != "Colinde de Crăciun" {
		t.Fatalf("opened playlist = (%q, %q), want (PLcarols, Colinde de Crăciun)", openID, openTitle)
	}

	// Render open playlist view -> Back & Play all zones present.
	r.ytappPage(scene{ytapp: &ytAppView{
		tab:               ytapp.TabPlaylists,
		signedIn:          true,
		openPlaylistID:    openID,
		openPlaylistTitle: openTitle,
		items:             ytSampleVideos()[:2],
	}})
	kinds = ytZoneKinds(r)
	if kinds["playlistback"] == 0 || kinds["playlistplayall"] == 0 {
		t.Fatalf("open playlist missing Back/Play all zones: %+v", kinds)
	}

	// Left-edge SwipeRight leaves open playlist back to Playlists list without closing YouTube.
	d.ytappGesture(touch.Gesture{Kind: touch.SwipeRight, X: 16, Y: 400})
	d.ytapp.mu.Lock()
	d.ytapp.fetchGen++
	stillOpenID := d.ytapp.openPlaylistID
	d.ytapp.mu.Unlock()
	if !d.ytappShowing() {
		t.Fatal("left-edge SwipeRight inside an open playlist closed YouTube instead of going back")
	}
	if stillOpenID != "" {
		t.Errorf("openPlaylistID = %q after left-edge back swipe, want empty", stillOpenID)
	}
}

func TestYTAppThemedSuggestionsAndKeyboard(t *testing.T) {
	oldWalnut, oldCream, oldEmber := walnut, cream, ember
	t.Cleanup(func() {
		walnut, cream, ember = oldWalnut, oldCream, oldEmber
	})

	// Light theme palette: neither the suggestion tray nor the bottom keyboard may paint hardcoded black.
	walnut = color.RGBA{242, 236, 226, 255}
	cream = color.RGBA{32, 28, 24, 255}
	ember = color.RGBA{188, 178, 166, 255}

	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	r.ytappPage(scene{ytapp: &ytAppView{
		tab:         ytapp.TabSearch,
		typing:      true,
		draft:       "lofi",
		suggestions: ytSampleSuggestions(),
		items:       ytSampleVideos(),
	}})

	// Check keyboard backdrop pixel in the bottom margin (must be light-themed, NOT dark/black).
	kbY := r.ytBottomKBTop() + 4
	px := r.dst.RGBAAt(r.w/2, kbY)
	if int(px.R)+int(px.G)+int(px.B) < 400 {
		t.Fatalf("light-theme bottom keyboard backdrop pixel = %v, looks hardcoded dark", px)
	}

	// Check suggestion tray interior pixel (must follow light theme surface(2), NOT black).
	r.zmu.Lock()
	var sugRect image.Rectangle
	for _, z := range r.ytZones.zones {
		if z.kind == "suggestion" {
			sugRect = z.r
			break
		}
	}
	r.zmu.Unlock()
	if sugRect.Empty() {
		t.Fatal("no suggestion zone rendered")
	}
	trayPx := r.dst.RGBAAt(sugRect.Min.X-4, sugRect.Min.Y-4)
	if int(trayPx.R)+int(trayPx.G)+int(trayPx.B) < 400 {
		t.Fatalf("light-theme suggestion tray pixel = %v, looks hardcoded dark", trayPx)
	}
}

func TestVideoDragSeekAndSwipeStep(t *testing.T) {
	if got := videoDragSpan(20 * time.Second); got != 20*time.Second {
		t.Errorf("videoDragSpan(20s) = %v, want 20s", got)
	}
	if got := videoDragSpan(10 * time.Minute); got != 3*time.Minute {
		t.Errorf("videoDragSpan(10m) = %v, want 3m cap", got)
	}
	if got := videoDragSpan(60 * time.Second); got != 30*time.Second {
		t.Errorf("videoDragSpan(60s) = %v, want 30s floor", got)
	}

	oldSeek := seekVideoTo
	t.Cleanup(func() { seekVideoTo = oldSeek })
	seekCh := make(chan time.Duration, 2)
	seekVideoTo = func(id uint64, to time.Duration) error {
		seekCh <- to
		return nil
	}

	d := &Display{
		r: newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High))),
	}

	// Arm a seekable video drag directly (mirrors ContactDown over an active video) and scrub right.
	route := seekView{route: seekVideo, id: 7, dur: 6 * time.Minute}
	d.videoDrag.mu.Lock()
	d.videoDrag.activeMask = 1
	d.videoDrag.armed = true
	d.videoDrag.startX = 400
	d.videoDrag.startY = 300
	d.videoDrag.startPos = 60 * time.Second
	d.videoDrag.target = 60 * time.Second
	d.videoDrag.route = route
	d.videoDrag.mu.Unlock()

	// Move right by 320px (1/4 of 1280px screen; span for 6m is 2m -> +30s -> 90s).
	d.videoDragContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 720, Y: 304})
	if notice := d.videoDragNotice(); notice == "" {
		t.Fatal("expected live drag seek notice while scrubbing")
	}
	d.mu.Lock()
	moving, preview := d.seekF.moving, d.seekF.to
	d.mu.Unlock()
	if !moving || preview < 85*time.Second || preview > 95*time.Second {
		t.Fatalf("scrub preview = (moving=%v, to=%v), want ~90s", moving, preview)
	}
	if !d.swallowVideoDrag(touch.Gesture{Kind: touch.SwipeRight}) {
		t.Fatal("swallowVideoDrag should swallow trailing release swipe")
	}

	// Release commits the seek.
	d.videoDragContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 720, Y: 304})
	select {
	case got := <-seekCh:
		if got < 85*time.Second || got > 95*time.Second {
			t.Errorf("committed seek = %v, want ~90s", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for committed drag seek")
	}

	// Vertical drag cancels armed scrub without sending a seek.
	d.videoDrag.mu.Lock()
	d.videoDrag.activeMask = 1
	d.videoDrag.armed = true
	d.videoDrag.scrubbing = false
	d.videoDrag.swallowAll = false
	d.videoDrag.startX, d.videoDrag.startY = 400, 300
	d.videoDrag.route = route
	d.videoDrag.mu.Unlock()
	d.videoDragContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 405, Y: 420})
	d.videoDragContact(touch.Contact{ID: 0, Phase: touch.ContactMove, X: 700, Y: 420})
	d.videoDragContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 700, Y: 420})
	if d.swallowVideoDrag(touch.Gesture{Kind: touch.SwipeDown}) {
		t.Error("vertical drag should not swallow SwipeDown")
	}
	select {
	case got := <-seekCh:
		t.Fatalf("vertical drag unexpectedly committed seek %v", got)
	default:
	}

	// Overlay badge draws cleanly both with and without video controls.
	b1 := d.r.videoOverlayBadge("Skipped sponsor", false, false)
	b2 := d.r.videoOverlayBadge("+30s  →  1:30", true, true)
	if b1.Empty() || b2.Empty() || b2.Max.Y >= b1.Max.Y {
		t.Errorf("videoOverlayBadge rects unexpected: hidden=%v controls=%v", b1, b2)
	}
}

func TestYTAppInAppOptionsModal(t *testing.T) {
	d, r := ytOpenDisplay(t)
	d.ytapp.mu.Lock()
	d.ytapp.open = true
	d.ytapp.tab = ytapp.TabHome
	d.ytapp.mu.Unlock()

	// Top bar publishes an "options" button; tapping it opens the modular Options modal.
	r.ytappPage(scene{ytapp: &ytAppView{tab: ytapp.TabHome, signedIn: true, items: ytSampleVideos()}})
	r.zmu.Lock()
	var optBtn image.Rectangle
	for _, z := range r.ytZones.zones {
		if z.kind == "options" {
			optBtn = z.r
			break
		}
	}
	r.zmu.Unlock()
	if optBtn.Empty() {
		t.Fatal("top bar did not publish options button zone")
	}
	d.ytappGesture(touch.Gesture{Kind: touch.Tap, X: (optBtn.Min.X + optBtn.Max.X) / 2, Y: (optBtn.Min.Y + optBtn.Max.Y) / 2})
	d.ytapp.mu.Lock()
	opened := d.ytapp.optionsOpen
	d.ytapp.mu.Unlock()
	if !opened {
		t.Fatal("tapping options button did not open options modal")
	}

	// Render the Options modal and verify every modular option row is published and tappable.
	r.ytappPage(scene{ytapp: &ytAppView{
		tab:         ytapp.TabHome,
		signedIn:    true,
		active:      ytapp.ProfileSummary{ID: "p1", Name: "Alex", Active: true},
		optionsOpen: true,
		items:       ytSampleVideos(),
	}})
	if dir := os.Getenv("YTAPP_PREVIEW_DIR"); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
		if f, err := os.Create(filepath.Join(dir, "ytapp_6_options_modal.png")); err == nil {
			_ = png.Encode(f, r.dst)
			_ = f.Close()
		}
	}

	optRects := map[string]image.Rectangle{}
	r.zmu.Lock()
	for _, z := range r.ytZones.zones {
		if z.kind == "option" && !z.r.Empty() {
			optRects[z.id] = z.r
		}
	}
	r.zmu.Unlock()
	for _, id := range []string{"accounts", "cast_stops", "adblock", "sponsorblock", "dearrow"} {
		if _, ok := optRects[id]; !ok {
			t.Fatalf("missing option zone %q in modal (got %v)", id, optRects)
		}
	}

	waitFor := func(cond func() bool, label string) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s did not change after tapping in-app option", label)
	}
	tapOpt := func(id string) {
		rc := optRects[id]
		d.ytappGesture(touch.Gesture{Kind: touch.Tap, X: (rc.Min.X + rc.Max.X) / 2, Y: (rc.Min.Y + rc.Max.Y) / 2})
	}

	tapOpt("adblock")
	waitFor(func() bool { return !ytapp.Get().AdBlockEnabled() }, "adblock")
	d.ytapp.mu.Lock()
	d.ytapp.fetchGen++
	d.ytapp.mu.Unlock()

	tapOpt("sponsorblock")
	waitFor(func() bool { return !ytapp.Get().SponsorBlockEnabled() }, "sponsorblock")

	tapOpt("dearrow")
	waitFor(func() bool { return !ytapp.Get().DeArrowEnabled() }, "dearrow")
	d.ytapp.mu.Lock()
	d.ytapp.fetchGen++
	d.ytapp.mu.Unlock()

	// Tapping "accounts" transitions from Options modal to Profile Switcher.
	tapOpt("accounts")
	d.ytapp.mu.Lock()
	inProfiles, stillOpts := d.ytapp.profilesOpen, d.ytapp.optionsOpen
	d.ytapp.optionsOpen = true
	d.ytapp.profilesOpen = false
	d.ytapp.mu.Unlock()
	if !inProfiles || stillOpts {
		t.Fatalf("tapping accounts option: profilesOpen=%v optionsOpen=%v, want true/false", inProfiles, stillOpts)
	}

	// Left-edge SwipeRight dismisses Options without closing YouTube.
	d.ytappGesture(touch.Gesture{Kind: touch.SwipeRight, X: 16, Y: 400})
	d.ytapp.mu.Lock()
	stillOpts = d.ytapp.optionsOpen
	d.ytapp.mu.Unlock()
	if stillOpts || !d.ytappShowing() {
		t.Fatalf("after left-edge swipe: optionsOpen=%v showing=%v, want false/true", stillOpts, d.ytappShowing())
	}

	// On Show 8 (1280x800) all 5 options fit without scrolling; on Show 5 (960x480) the list scrolls
	// smoothly down to reveal the bottom option ("dearrow").
	r.zmu.Lock()
	show8Max := r.ytZones.optMaxScroll
	r.zmu.Unlock()
	if show8Max != 0 {
		t.Errorf("Show 8 optMaxScroll = %d, want 0 (all options fit)", show8Max)
	}
	r5 := newRenderer(image.NewRGBA(image.Rect(0, 0, 960, 480)))
	r5.ytappPage(scene{ytapp: &ytAppView{
		tab:         ytapp.TabHome,
		signedIn:    true,
		optionsOpen: true,
		items:       ytSampleVideos(),
	}})
	r5.zmu.Lock()
	show5Max := r5.ytZones.optMaxScroll
	topOptCount := 0
	for _, z := range r5.ytZones.zones {
		if z.kind == "option" && !z.r.Empty() {
			topOptCount++
		}
	}
	r5.zmu.Unlock()
	if show5Max <= 0 {
		t.Fatalf("Show 5 optMaxScroll = %d, want > 0", show5Max)
	}
	// Clipped viewport rendering must show partially visible bottom rows (no blank strip).
	if topOptCount < 5 {
		t.Errorf("Show 5 at scroll 0 published only %d option zones, want all 5 (bottom row clipped, not dropped)", topOptCount)
	}
	r5.ytappPage(scene{ytapp: &ytAppView{
		tab:           ytapp.TabHome,
		signedIn:      true,
		optionsOpen:   true,
		optionsScroll: show5Max,
		items:         ytSampleVideos(),
	}})
	foundLast := false
	r5.zmu.Lock()
	for _, z := range r5.ytZones.zones {
		if z.kind == "option" && z.id == "dearrow" && !z.r.Empty() {
			foundLast = true
			break
		}
	}
	r5.zmu.Unlock()
	if !foundLast {
		t.Errorf("Show 5 scrolled to bottom (%d) did not publish dearrow option zone", show5Max)
	}
}

// TestYouTubeTileSeamMatchesFullCard pins Opus Must-Fix #3: painting a YouTube card across a
// 256 px tile seam with fullClip must match a single unsplit strip paint pixel-for-pixel (no
// missing title/channel lines, duration badges, or squared corners at tile seams).
func TestYouTubeTileSeamMatchesFullCard(t *testing.T) {
	const tileH = 256
	const stripW, stripH = 440, 512
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	r.useFont()

	it := ytapp.VideoItem{
		ID:       "seamtest123",
		Title:    "Long Title Crossing The Exact 256px Tile Seam Boundary Smoothly",
		Channel:  "Seam Channel",
		Meta:     "12K views · 2 days ago",
		Duration: "14:28",
	}
	// Place card so its thumbnail bottom, badge, title lines, and card corners straddle y = 256.
	cr := image.Rect(16, 120, 396, 396)
	thumbH := 150
	fullClip := image.Rect(0, 0, stripW, stripH)

	full := image.NewRGBA(fullClip)
	r.paint.dst, r.paint.w, r.paint.h = full, stripW, stripH
	r.ytDrawCardTo(&r.paint, cr, fullClip, thumbH, it)

	tiled := image.NewRGBA(fullClip)
	for tileK := 0; tileK < 2; tileK++ {
		y0 := tileK * tileH
		y1 := y0 + tileH
		tileDst := image.RGBA{
			Pix:    tiled.Pix[y0*tiled.Stride : y1*tiled.Stride],
			Stride: tiled.Stride,
			Rect:   image.Rect(0, y0, stripW, y1),
		}
		r.paint.dst, r.paint.w, r.paint.h = &tileDst, stripW, tileH
		r.ytDrawCardTo(&r.paint, cr, fullClip, thumbH, it)
	}

	for y := 0; y < stripH; y++ {
		off0 := y * full.Stride
		off1 := off0 + stripW*4
		for x := off0; x < off1; x++ {
			if full.Pix[x] != tiled.Pix[x] {
				t.Fatalf("tiled YouTube card pixel mismatch at row %d byte %d: full=%d tiled=%d", y, x-off0, full.Pix[x], tiled.Pix[x])
			}
		}
	}
}

// TestLLVMPipeGPUYTAppOptionsFrostedAndScroll verifies P3 GPU YouTube Options modal on Show 5
// (960x480) clamped Mesa llvmpipe (max_tex=2048, max_units=8): live YouTube grid flattens into t3
// + Kawase blurs into t8, Options card chrome & scrollable list render in t4/t5 with optMaxScroll>0,
// and scrolling visibly shifts framebuffer list pixels while keeping t0/t1/t3/t8 cached.
func TestLLVMPipeGPUYTAppOptionsFrostedAndScroll(t *testing.T) {
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("cc not installed")
	}
	pkgFlags, err := exec.Command("pkg-config", "--cflags", "--libs", "egl", "glesv2", "gbm", "libdrm").Output()
	if err != nil {
		t.Skip("GLES2/EGL/GBM/DRM dev libraries not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	srcPath := filepath.Join(repoRoot, "tools", "gpu", "techo5-gpu.c")
	if _, err := os.Stat(srcPath); err != nil {
		t.Skipf("techo5-gpu.c not found at %s", srcPath)
	}
	binPath := filepath.Join(t.TempDir(), "techo5-gpu-ytopt")
	args := append([]string{"-O2", "-o", binPath, srcPath}, strings.Fields(string(pkgFlags))...)
	args = append(args, "-lm")
	if out, err := exec.Command("cc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile techo5-gpu.c: %v\n%s", err, out)
	}

	const dw, dh = 960, 480
	fbPath := filepath.Join(t.TempDir(), "fb0")
	if err := os.WriteFile(fbPath, make([]byte, dw*dh*4), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TECHO5_GPU_FB_TEST", "480x960:"+fbPath)
	t.Setenv("TECHO5_GPU_MAX_TEX", "2048")
	t.Setenv("TECHO5_GPU_MAX_UNITS", "8")
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")

	oldRetry := gpu.RetryAfter
	gpu.RetryAfter = 0
	gpu.Stop(errors.New("reset before ytopt gate"))
	t.Cleanup(func() {
		gpu.Stop(errors.New("ytopt gate cleanup"))
		gpu.SetHelperPath("/usr/local/bin/techo5-gpu")
		gpu.RetryAfter = oldRetry
	})
	gpu.SetHelperPath(binPath)

	sdev, err := screen.NewTestGPUDevice(dw, dh)
	if err != nil {
		t.Skipf("host surfaceless GLES2 unavailable: %v", err)
	}
	defer sdev.Close()

	readFB := func() *image.RGBA {
		t.Helper()
		if err := sdev.Settle(); err != nil {
			t.Fatalf("Settle: %v", err)
		}
		raw, err := os.ReadFile(fbPath)
		if err != nil {
			t.Fatalf("read fb0: %v", err)
		}
		const pw = dh
		img := image.NewRGBA(image.Rect(0, 0, dw, dh))
		for cy := 0; cy < dh; cy++ {
			px := pw - 1 - cy
			for cx := 0; cx < dw; cx++ {
				py := cx
				src := (py*pw + px) * 4
				dst := cy*img.Stride + cx*4
				img.Pix[dst], img.Pix[dst+1], img.Pix[dst+2], img.Pix[dst+3] = raw[src+2], raw[src+1], raw[src], 255
			}
		}
		return img
	}

	r := newRenderer(sdev.Canvas())
	d := &Display{dev: sdev, r: r}
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.Local)

	gridView := &ytAppView{
		tab: ytapp.TabHome,
		items: []ytapp.VideoItem{
			{ID: "v1", Title: "First Video", Channel: "Chan A", Meta: "10K views", Duration: "12:34"},
			{ID: "v2", Title: "Second Video", Channel: "Chan B", Meta: "5K views", Duration: "08:21"},
			{ID: "v3", Title: "Third Video", Channel: "Chan C", Meta: "2K views", Duration: "04:15"},
			{ID: "v4", Title: "Fourth Video", Channel: "Chan D", Meta: "1K views", Duration: "19:00"},
		},
	}
	// Present once while typing (keyboard in t4) to verify S2: lastLive must drop t4 overlay quads
	// so opening Options right after typing never flattens a ghost Options/KB card into t3.
	// Also seed camera overlay keys to verify tryGPUUI clears them when YouTube returns before
	// resetCamera (otherwise reopening a camera over YouTube can miss republishing its tap zones).
	d.gpuUI.cam.ovKey = "cam-ov-yt"
	d.gpuUI.cam.nv12OverKey = "cam-nv12-yt"
	typingView := *gridView
	typingView.typing = true
	if _, ok := d.tryGPUUI(scene{now: now, phase: "idle", ytapp: &typingView}, now); !ok || d.gpuUI.prof.lastPath != "ytapp" {
		t.Fatalf("GPU YouTube grid (typing) failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.cam.ovKey != "" || d.gpuUI.cam.nv12OverKey != "" {
		t.Fatalf("tryGPUUI on ytapp left stale camera overlay keys: ov=%q nv12=%q", d.gpuUI.cam.ovKey, d.gpuUI.cam.nv12OverKey)
	}
	if len(d.gpuUI.lastLive.frame.set1Quads) != 0 {
		t.Fatalf("lastLive retained %d t4 keyboard quads", len(d.gpuUI.lastLive.frame.set1Quads))
	}

	optView := *gridView
	optView.optionsOpen = true
	optView.optionsScroll = 0
	if _, ok := d.tryGPUUI(scene{now: now, phase: "idle", ytapp: &optView}, now); !ok || d.gpuUI.prof.lastPath != "ytapp" {
		t.Fatalf("GPU YouTube Options (scroll=0) failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze || d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		t.Fatalf("expected t3=Freeze & t8=Blur behind YouTube Options, got t3=%v t8=%v",
			d.gpuUI.texOwner[fxSlotFrozen], d.gpuUI.texOwner[fxSlotBlurB])
	}
	r.zmu.Lock()
	optMax := r.ytZones.optMaxScroll
	r.zmu.Unlock()
	if optMax <= 0 {
		t.Fatalf("Show 5 YouTube Options optMaxScroll = %d, want > 0", optMax)
	}
	fbOpt0 := readFB()

	// M1 regression: toggling addonListening while Options is open must draw a crisp Mode B header
	// pill at r.headerPillAt(pillScene) (top-center) on top of the dimmed/blurred Options backdrop.
	pillScene := scene{now: now, phase: "idle", ytapp: &optView, addonListening: true}
	if _, ok := d.tryGPUUI(pillScene, now); !ok {
		t.Fatal("GPU YouTube Options with addonListening failed")
	}
	fbOptPill := readFB()
	pillBox := r.headerPillAt(pillScene)
	if pillBox.Empty() {
		t.Fatal("headerPillAt returned empty rect for addonListening")
	}
	pillDiff := 0
	for y := pillBox.Min.Y; y < pillBox.Max.Y; y++ {
		for x := pillBox.Min.X; x < pillBox.Max.X; x++ {
			if fbOpt0.RGBAAt(x, y) != fbOptPill.RGBAAt(x, y) {
				pillDiff++
			}
		}
	}
	if pillDiff < 40 {
		t.Fatalf("M1 regression: addonListening header pill %v did not render over GPU YouTube Options (diff=%d)", pillBox, pillDiff)
	}

	// Scroll to bottom of Options list and verify framebuffer list region shifts UP by exactly optMax px.
	optScrolled := optView
	optScrolled.optionsScroll = optMax
	t1 := now.Add(200 * time.Millisecond)
	if _, ok := d.tryGPUUI(scene{now: t1, phase: "idle", ytapp: &optScrolled}, t1); !ok || d.gpuUI.prof.lastPath != "ytapp" {
		t.Fatalf("GPU YouTube Options (scrolled) failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Present once more past the 140 ms ease so settled scrolled pixels land in fb0.
	t2 := t1.Add(200 * time.Millisecond)
	if _, ok := d.tryGPUUI(scene{now: t2, phase: "idle", ytapp: &optScrolled}, t2); !ok {
		t.Fatal("GPU YouTube Options settled frame failed")
	}
	fbOpt1 := readFB()
	m := r.ytOptionsLayout()
	absDiff := func(a, b int) int {
		if a < b {
			return b - a
		}
		return a - b
	}
	pxNear := func(a, b color.RGBA, tol int) bool {
		return absDiff(int(a.R), int(b.R)) <= tol && absDiff(int(a.G), int(b.G)) <= tol && absDiff(int(a.B), int(b.B)) <= tol
	}
	matched, wrong, total, moved := 0, 0, 0, 0
	for y := m.listView.Min.Y + 4; y < m.listView.Max.Y-optMax-4; y++ {
		for x := m.listView.Min.X + 8; x < m.rowRight-8; x++ {
			total++
			p0, p1 := fbOpt0.RGBAAt(x, y), fbOpt1.RGBAAt(x, y)
			if !pxNear(p0, p1, 4) {
				moved++
			}
			if pxNear(fbOpt0.RGBAAt(x, y+optMax), p1, 4) {
				matched++
			}
			if pxNear(fbOpt0.RGBAAt(x, y+optMax/2), p1, 4) {
				wrong++
			}
		}
	}
	if moved < 500 || total == 0 || matched*100/total < 95 || matched <= wrong+1000 {
		t.Fatalf("GPU YouTube Options scroll offset mismatch: moved=%d matched=%d/%d wrong=%d (optMax=%d)",
			moved, matched, total, wrong, optMax)
	}
}
