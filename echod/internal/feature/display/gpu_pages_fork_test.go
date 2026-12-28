//go:build !dot && !spot && !panel && linux

package display

import (
	"bytes"
	"image"
	"image/color"
	"os"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/announce"
	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

// TestGPUVolumeSheetsPagesAndWeatherShaders verifies all new GPU pipelines end-to-end on real Mesa
// llvmpipe with clamped 8 texture units:
//   - #4a GPU Volume drag slider over live GPU board (0 t4 repaints across level changes + live % change)
//   - #5  GPU Alarm, Vacuum & Media sheets over Kawase-blurred frozen board + zone preservation
//   - #6  GPU Calendar, Alert, Deck (with 60 fps page-switch slide transition), and Now Playing steady
//     playback (0 t0 repaints across 1 s ticks while progress bar & MM:SS glyph readout advance)
//   - #7a GPU Weather Wind (kind=4) & ClearNight twinkling/shooting stars (kind=5) shaders
func TestGPUVolumeSheetsPagesAndWeatherShaders(t *testing.T) {
	const dw, dh = 960, 480
	d, fbPath := startTestGPULLVMPipe(t, dw, dh)

	now := time.Date(2026, 12, 28, 14, 15, 0, 0, time.UTC)
	doc, err := dashdoc.Parse([]byte(`{
		"schema": 1,
		"id": "pages-test",
		"path": "pages-test",
		"title": "Pages Test",
		"theme": {"id": "glass", "mode": "dark"},
		"views": [{"path": "main", "title": "Main", "sections": [{"cards": [{"id": "c1", "type": "clock"}]}]}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	boardScene := scene{
		now:      now,
		phase:    "idle",
		showDash: true,
		dashMode: config.DashboardDrawn,
		drawn:    dashboard.Drawn{Local: &dashboard.LocalBoard{Doc: doc, ViewPath: "main"}},
	}

	// Render live GPU board first so lastLive ("board") is hot and canvas is NOT fresh.
	if _, ok := d.tryGPUUI(boardScene, now); !ok {
		t.Fatal("initial GPU board frame failed")
	}

	// --- #4a: GPU Volume drag slider over live GPU board (zero t4 repaints across 20% -> 80%) ---
	volS := boardScene
	volS.volSlider = volumeSliderView{open: true, target: volumeTarget{name: "Desk", level: 0.20}}
	if _, ok := d.tryGPUUI(volS, now); !ok || d.gpuUI.prof.lastPath != "volume" {
		t.Fatalf("GPU volume over live board failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	volKey1 := d.gpuUI.volume.key
	fbVol1, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	volS.volSlider.target.level = 0.80
	if _, ok := d.tryGPUUI(volS, now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "volume" {
		t.Fatalf("GPU volume drag (80%%) failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	if d.gpuUI.volume.key != volKey1 {
		t.Fatalf("volume drag repainted t4 card (key %q -> %q), want 0 repaints", volKey1, d.gpuUI.volume.key)
	}
	fbVol2, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if changed := countChangedBytes(fbVol1, fbVol2); changed < 200 {
		t.Fatalf("volume drag changed only %d pixels, want >= 200", changed)
	}
	// Volume slider MUST NOT cover camera or alert pages with stale board snapshot!
	camVol := volS
	camVol.showCamera = true
	if _, ok := d.tryGPUVolume(camVol, now); ok {
		t.Fatal("tryGPUVolume should defer when showCamera is active")
	}

	// --- #4a-cpu: Consecutive volume drags over a clean CPU canvas stay 100% on GPU (keepCanvasFresh) ---
	gen := d.dev.GPUFXGen()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), false)
	d.gpuUI.canvasFreshSec = now.Unix()
	d.gpuUI.setCanvasSheetMeta(false)
	cpuVol := scene{now: now, phase: "idle", volSlider: volumeSliderView{open: true, target: volumeTarget{name: "Desk", level: 0.30}}}
	for i, lvl := range []float64{0.30, 0.50, 0.70} {
		cpuVol.volSlider.target.level = lvl
		// Advance across a second boundary within the same minute to verify zero CPU fallback!
		tStep := now.Add(time.Duration(i*2) * time.Second)
		cpuVol.now = tStep
		if _, ok := d.tryGPUUI(cpuVol, tStep); !ok || d.gpuUI.prof.lastPath != "volume" {
			t.Fatalf("CPU-page volume drag step %d fell back to CPU (path=%q)", i, d.gpuUI.prof.lastPath)
		}
	}
	// Muted CPU-page volume slider MUST refuse fxBaseModeCanvas (prevents black flash when Mode B writes header).
	mutedCPUVol := cpuVol
	mutedCPUVol.muted = true
	if _, ok := d.tryGPUVolumeSliderLayer(mutedCPUVol, now); ok {
		t.Fatal("tryGPUVolumeSliderLayer should refuse fxBaseModeCanvas when Mode B header (muted) writes canvas_tex")
	}
	// Sheet over sheet-polluted CPU canvas MUST be refused by resolveSheetBackdrop (anti-flicker)!
	d.gpuUI.setCanvasSheetMeta(true)
	if _, _, _, _, ok := d.resolveSheetBackdrop(scene{now: now}, gen, "test", false); ok {
		t.Fatal("resolveSheetBackdrop accepted canvas with canvasHasSheet=true, want false")
	}
	// Re-establish live board snapshot for sheets below.
	if _, ok := d.tryGPUUI(boardScene, now); !ok {
		t.Fatal("re-render GPU board failed")
	}

	// --- #5: GPU Alarm, Vacuum & Media sheets over live GPU board ---
	alarmS := boardScene
	alarmS.dashAlarm = &alarmView{
		now:     dashboard.AlarmNow{Entity: "alarm_control_panel.home", Name: "Home Alarm", State: "disarmed"},
		buttons: []alarmButton{{service: "alarm_control_panel.alarm_arm_away", word: "arm_away", coded: true}},
		keypad:  true,
		digits:  2,
	}
	if _, ok := d.tryGPUUI(alarmS, now); !ok || d.gpuUI.prof.lastPath != "controls" {
		t.Fatalf("GPU alarm sheet failed: path=%q", d.gpuUI.prof.lastPath)
	}
	if len(d.r.alarmZones) == 0 {
		t.Fatal("GPU alarm sheet published 0 touch zones")
	}

	vacS := boardScene
	vacS.dashVacuum = &vacuumView{
		now: vacuumNow{
			Entity: "vacuum.roborock", Name: "Robo", State: "docked",
			Features: vacuumStart | vacuumReturnHome | vacuumCleanArea,
			Rooms:    []vacuumRoom{{ID: "kitchen", Name: "Kitchen"}, {ID: "hall", Name: "Hall"}},
		},
		picks: []string{"kitchen"},
	}
	if _, ok := d.tryGPUUI(vacS, now); !ok || d.gpuUI.prof.lastPath != "controls" {
		t.Fatalf("GPU vacuum sheet failed: path=%q", d.gpuUI.prof.lastPath)
	}
	if len(d.r.vacuumZones) == 0 {
		t.Fatal("GPU vacuum sheet published 0 touch zones")
	}
	if d.r.appsDrawn.Load() {
		t.Fatal("GPU vacuum sheet incorrectly set appsDrawn=true")
	}

	mediaS := boardScene
	mediaS.dashMedia = &mediaView{
		sheet: mediaSheet{
			entity: "media_player.living",
			name:   "Living Room",
			volume: 0.45,
			lists: dashboard.MediaLists{
				MusicAssistant: true,
				Target:         "media_player.living",
				Favorites:      []dashboard.MediaChoice{{Name: "Chill", URI: "spotify://1", Kind: "playlist"}},
				Speakers:       []dashboard.Speaker{{Entity: "media_player.kitchen", Name: "Kitchen", Volume: 0.5}},
			},
		},
		now: dashboard.MediaNow{Entity: "media_player.living", Name: "Living Room", State: "playing", Title: "Sunset", Artist: "LoFi", Volume: 0.45},
	}
	if _, ok := d.tryGPUUI(mediaS, now); !ok || d.gpuUI.prof.lastPath != "controls" {
		t.Fatalf("GPU media sheet failed: path=%q", d.gpuUI.prof.lastPath)
	}
	if len(d.r.mediaZones) == 0 {
		t.Fatal("GPU media sheet published 0 touch zones")
	}
	if d.r.appsDrawn.Load() {
		t.Fatal("GPU media sheet incorrectly set appsDrawn=true")
	}

	// --- #6a: GPU Calendar ---
	calS := scene{
		now:          now,
		phase:        "idle",
		showCalendar: true,
		cal: calendarView{
			month:  time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			now:    now,
			loaded: true,
			order:  []string{"calendar.home"},
			names:  map[string]string{"calendar.home": "Home"},
			events: []hass.Event{{Summary: "Dinner", Calendar: "calendar.home", Start: now, End: now.Add(time.Hour)}},
		},
	}
	if _, ok := d.tryGPUUI(calS, now); !ok || d.gpuUI.prof.lastPath != "calendar" {
		t.Fatalf("GPU calendar failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	if len(d.r.calHits) == 0 {
		t.Fatal("GPU calendar published 0 hit zones")
	}
	// Verify calendar fills walnut theme ground (not raw zeroed black pixels).
	fbCal, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if fbCal[0] == 0 && fbCal[1] == 0 && fbCal[2] == 0 {
		t.Fatal("GPU calendar corner pixel is pure black; expected walnut theme background")
	}
	// Verify modal detail press on calOutside does NOT tint the whole screen!
	calModal := calS
	calModal.cal.detail = &hass.Event{Summary: "Dinner", Calendar: "calendar.home", Start: now, End: now.Add(time.Hour)}
	if _, ok := d.tryGPUUI(calModal, now); !ok {
		t.Fatal("GPU calendar modal failed")
	}
	d.dev.Settle()
	fbModalIdle, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	calModal.press.on = true
	calModal.press.at = image.Pt(10, 10)
	if _, ok := d.tryGPUUI(calModal, now); !ok {
		t.Fatal("GPU calendar modal press failed")
	}
	d.dev.Settle()
	fbModalPress, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if changed := countChangedBytes(fbModalIdle, fbModalPress); changed > 5000 {
		t.Fatalf("calendar modal outside press tinted %d pixels, want <= 5000 (must not leak/tint backdrop)", changed)
	}

	// --- #6b: GPU Alerts ---
	alertS := scene{
		now:       now,
		phase:     "idle",
		showAlert: true,
		alertIdx:  0,
		alerts: home.AlertView{
			Here: []home.Alert{{
				ID:          "a1",
				Event:       "High Wind Warning",
				Headline:    "Gusts up to 70 km/h",
				Description: "Secure loose outdoor objects.",
				Color:       color.RGBA{220, 80, 40, 255},
				Issued:      now.Add(-time.Hour),
				Ends:        now.Add(4 * time.Hour),
			}},
		},
	}
	if _, ok := d.tryGPUUI(alertS, now); !ok || d.gpuUI.prof.lastPath != "alert" {
		t.Fatalf("GPU alert page failed: path=%q", d.gpuUI.prof.lastPath)
	}

	// --- #6c: GPU Deck + 60 fps page-switch slide transition ---
	deckS := scene{
		now:      now,
		phase:    "idle",
		showDeck: true,
		deck: deckView{
			cols: 3, rows: 2, page: 0, pages: 2, obsSet: true, connected: true,
			buttons: []deckButtonView{
				{label: "Scene 1", icon: "video", color: "blue", lit: true, known: true},
				{label: "Mute", icon: "microphone-off", color: "red", known: true},
			},
		},
	}
	if _, ok := d.tryGPUUI(deckS, now); !ok || d.gpuUI.prof.lastPath != "deck" {
		t.Fatalf("GPU deck page 0 failed: path=%q", d.gpuUI.prof.lastPath)
	}
	if len(d.r.deckZones) != 2 {
		t.Fatalf("GPU deck published %d zones, want 2", len(d.r.deckZones))
	}
	deckS.deck.page = 1
	if _, ok := d.tryGPUUI(deckS, now.Add(20*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "deck" {
		t.Fatalf("GPU deck page 1 slide failed: path=%q", d.gpuUI.prof.lastPath)
	}
	if !d.gpuUI.pages.deckTransLive {
		t.Fatal("expected 60 fps deckTransLive slide transition on deck page switch")
	}
	if !d.gpuUI.deckBusy(deckS) {
		t.Fatal("expected deckBusy(deckS)=true during active deck slide so frame() does not freeze")
	}

	// --- #6d: GPU Now Playing steady playback (0 t0 repaints across 1 s ticks, seekbar touchable,
	// walnut ground, footer present, and MM:SS survives Volume slider claiming t4!) ---
	npS := scene{
		now:         now,
		phase:       "idle",
		nowPlaying:  true,
		modernMusic: true,
		playing:     true,
		missed:      "Missed alarm · 7:00 AM",
		radio:       home.Radio{Now: "Radio One", Title: "Midnight Drive", Artist: "Synthwave", Music: true},
		musicPosition: media.Position{
			At:   now,
			Pos:  30 * time.Second,
			Dur:  240 * time.Second,
			Rate: 1,
		},
		musicSeek: seekView{route: seekMusic, dur: 240 * time.Second},
	}
	if _, ok := d.tryGPUUI(npS, now); !ok || d.gpuUI.prof.lastPath != "nowplaying" {
		t.Fatalf("GPU now playing (t=30s) failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	if z := d.r.seekBars.zone(); z.bar.Empty() {
		t.Fatal("GPU now playing left seekBars.zone().bar empty after present; seekbar untouchable!")
	}
	npKey1 := d.gpuUI.pages.key
	fbNP1, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate real press -> open -> drag volume sequence on Now Playing (press on NP must not break keyNoPress match).
	npPress := npS
	npPress.press.on = true
	npPress.press.at = image.Pt(600, 420)
	if _, ok := d.tryGPUUI(npPress, now); !ok || d.gpuUI.prof.lastPath != "nowplaying" {
		t.Fatalf("GPU now playing with press failed: path=%q", d.gpuUI.prof.lastPath)
	}
	npVol := npS
	npVol.volSlider = volumeSliderView{open: true, target: volumeTarget{name: "Desk", level: 0.5}}
	if _, ok := d.tryGPUUI(npVol, now); !ok || d.gpuUI.prof.lastPath != "volume" {
		t.Fatalf("GPU volume over now playing after press failed: path=%q", d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerVolume {
		t.Fatalf("expected volume to claim t4, owner=%v", d.gpuUI.texOwner[fxSlotDrawer])
	}
	npS.now = now.Add(45 * time.Second)
	if _, ok := d.tryGPUUI(npS, npS.now); !ok || d.gpuUI.prof.lastPath != "nowplaying" {
		t.Fatalf("GPU now playing (t=75s) after volume close failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	if d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerPages {
		t.Fatalf("GPU now playing failed to restore t4 digit atlas after volume closed; owner=%v", d.gpuUI.texOwner[fxSlotDrawer])
	}
	if d.gpuUI.pages.key != npKey1 {
		t.Fatalf("steady Now Playing tick repainted t0 (key %q -> %q), want 0 t0 repaints", npKey1, d.gpuUI.pages.key)
	}
	fbNP2, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(fbNP1, fbNP2) {
		t.Fatal("Now Playing progress advance produced identical fb0 pixels")
	}
	if changed := countChangedBytes(fbNP1, fbNP2); changed < 80 {
		t.Fatalf("Now Playing progress advance changed only %d pixels, want >= 80", changed)
	}

	// --- #7a: GPU Weather Wind (kind=4) & ClearNight (kind=5) shaders ---
	if !gpuWeatherSupported(fxWind) || !gpuWeatherSupported(fxClearNight) {
		t.Fatalf("gpuWeatherSupported: wind=%v clearNight=%v, want both true", gpuWeatherSupported(fxWind), gpuWeatherSupported(fxClearNight))
	}
	if items := buildGPUWeatherItems(fxWind, dw, dh, 1.0); len(items) == 0 || items[0][8] != 4 {
		t.Fatalf("buildGPUWeatherItems(fxWind) unexpected items: len=%d", len(items))
	}
	if items := buildGPUWeatherItems(fxClearNight, dw, dh, 1.0); len(items) < 10 || items[0][8] != 5 {
		t.Fatalf("buildGPUWeatherItems(fxClearNight) unexpected items: len=%d", len(items))
	}

	// Render both fxWind and fxClearNight through the real GLES2 weather shader on llvmpipe.
	for _, fx := range []skyFx{fxWind, fxClearNight} {
		d.r.skyKept = true
		d.r.skyUnder = image.NewRGBA(image.Rect(0, 0, dw, dh))
		wxS := scene{now: now, phase: "idle", artFx: fx}
		if _, ok := d.tryGPUWeatherFX(wxS, now, false); !ok {
			t.Fatalf("tryGPUWeatherFX(%v) failed on llvmpipe", fx)
		}
		d.dev.Settle()
		fbWx, err := os.ReadFile(fbPath)
		if err != nil {
			t.Fatal(err)
		}
		lit := 0
		for i := 0; i+3 < len(fbWx); i += 4 {
			if fbWx[i] > 2 || fbWx[i+1] > 2 || fbWx[i+2] > 2 {
				lit++
			}
		}
		if lit < 20 {
			t.Fatalf("tryGPUWeatherFX(%v) drew only %d lit pixels over black sky, want >= 20", fx, lit)
		}
	}
}

func TestGPUVolumeHeaderClearNightAndFooterRegressions(t *testing.T) {
	const dw, dh = 960, 480
	d, _ := startTestGPULLVMPipe(t, dw, dh)
	now := time.Now().UTC().Truncate(time.Second)

	// 1. Forecast ClearNight stamps canvas header metadata so unmuting invalidates stale mute pill.
	fcMuted := scene{
		now:   now,
		phase: "idle",
		sky:   fxClearNight,
		muted: true,
		forecast: []hass.Day{
			{When: now, Condition: "clear-night", High: 18, Low: 9},
		},
	}
	if _, ok := d.tryGPUWeatherForecast(fcMuted, now); !ok {
		t.Fatal("tryGPUWeatherForecast(muted) failed")
	}
	if !d.gpuUI.canvasHeaderMatch(fcMuted) {
		t.Fatal("tryGPUWeatherForecast did not stamp canvasHeaderMeta for muted scene")
	}
	// While muted matches the fresh canvas, volume slider layer succeeds directly (0 Mode B header conflict).
	volMuted := fcMuted
	volMuted.volSlider = volumeSliderView{open: true, target: volumeTarget{name: "Desk", level: 0.6}}
	if _, ok := d.tryGPUVolumeSliderLayer(volMuted, now); !ok {
		t.Fatal("tryGPUVolumeSliderLayer failed for muted scene matching canvasHeaderMeta")
	}
	// Once unmuted, canvasHeaderMatch must reject the stale muted canvas so no mute pill lingers.
	volUnmuted := volMuted
	volUnmuted.muted = false
	if d.gpuUI.canvasHeaderMatch(volUnmuted) {
		t.Fatal("canvasHeaderMatch returned true after unmuting forecast canvas")
	}
	if _, ok := d.tryGPUVolumeSliderLayer(volUnmuted, now); ok {
		t.Fatal("tryGPUVolumeSliderLayer reused stale muted canvas after unmute")
	}
	// Toggling the "Show Microphone off" pill setting while muted must invalidate both forecastMetaOf and canvasHeaderMatch.
	withMuteLight(t, true, true)
	if _, ok := d.tryGPUWeatherForecast(fcMuted, now); !ok {
		t.Fatal("tryGPUWeatherForecast(muted, micOffPill=true) failed")
	}
	seqBefore := d.dev.CanvasSeq()
	micOffPillHidden.Store(true)
	if d.gpuUI.canvasHeaderMatch(fcMuted) {
		t.Fatal("canvasHeaderMatch remained true after toggling MicOffPill off while muted")
	}
	if _, ok := d.tryGPUVolumeSliderLayer(volMuted, now); ok {
		t.Fatal("tryGPUVolumeSliderLayer reused stale canvas after MicOffPill toggled off")
	}
	if _, ok := d.tryGPUWeatherForecast(fcMuted, now); !ok {
		t.Fatal("tryGPUWeatherForecast(muted, micOffPill=false) failed")
	}
	if d.dev.CanvasSeq() == seqBefore {
		t.Fatal("tryGPUWeatherForecast skipped canvas upload after MicOffPill visibility changed")
	}
	// Restore MicOffPill for announcement check.
	micOffPillHidden.Store(false)
	if _, ok := d.tryGPUWeatherForecast(fcMuted, now); !ok {
		t.Fatal("tryGPUWeatherForecast(muted, micOffPill=true restore) failed")
	}
	// Genuine Mode B band (announcement) over fxBaseModeCanvas must still be refused by presentGPULayerFrame.
	volAnn := volMuted
	volAnn.showAnnouncement = true
	volAnn.announcement = announce.Message{From: "Kitchen", Text: "Dinner is ready"}
	if _, ok := d.tryGPUVolumeSliderLayer(volAnn, now); ok {
		t.Fatal("tryGPUVolumeSliderLayer accepted fxBaseModeCanvas despite active Mode B announcement band")
	}

	// 2. gpuClearNightNextBoundary must not overshoot the u=179.65 meteor start by 30ms.
	// Pick a timestamp where (tOff + 42) mod 180 == 179.63 (20ms before u=179.65).
	baseSec := int64(3600 * 100)
	nearBoundary := time.UnixMilli((baseSec+137)*1000 + 630)
	if wait := gpuClearNightNextBoundary(nearBoundary); wait > 25*time.Millisecond || wait < 16*time.Millisecond {
		t.Fatalf("gpuClearNightNextBoundary 20ms before meteor = %v, want in [16ms, 25ms]", wait)
	}

	// 3. Negative animation ages must never keep boardFeedbackAnimating alive across fixed-clock tests.
	future := now.Add(5 * time.Minute)
	boardFeedback.mu.Lock()
	origPulseStart, origPulseDur, origPulseRect := boardFeedback.pulseStart, boardFeedback.pulseDur, boardFeedback.pulseRect
	origLift, origViewAt := boardFeedback.dragLiftAt, boardFeedback.viewAt
	boardFeedback.pulseRect = image.Rect(10, 10, 80, 80)
	boardFeedback.pulseStart = future
	boardFeedback.pulseDur = 180 * time.Millisecond
	boardFeedback.dragLiftAt = future
	boardFeedback.viewAt = future
	boardFeedback.mu.Unlock()
	t.Cleanup(func() {
		boardFeedback.mu.Lock()
		boardFeedback.pulseStart, boardFeedback.pulseDur, boardFeedback.pulseRect = origPulseStart, origPulseDur, origPulseRect
		boardFeedback.dragLiftAt, boardFeedback.viewAt = origLift, origViewAt
		boardFeedback.mu.Unlock()
	})
	if _, _, _, _, rem := boardPulseState(now); rem != 0 {
		t.Fatalf("boardPulseState with future pulseStart returned rem=%v, want 0", rem)
	}
	if boardViewTransAnimating(now) {
		t.Fatal("boardViewTransAnimating returned true for future viewAt")
	}

	// 4. Now Playing footer fits below doneButton with >=3px clearance and 0px bottom descender clip at 100/125/150%.
	t.Cleanup(func() { _ = config.Set().Screen().TextSize(0) })
	for _, sz := range [][2]int{{960, 480}, {1280, 800}, {480, 960}} {
		rr := newRenderer(image.NewRGBA(image.Rect(0, 0, sz[0], sz[1])))
		for _, textPct := range []int{100, 125, 150} {
			_ = config.Set().Screen().TextSize(textPct)
			rr.useFont()
			face, my := rr.nowPlayingFooterFace()
			capTop := my - capHeight(face)
			descBot := my + face.Metrics().Descent.Ceil()
			if capTop < rr.doneButton().Max.Y+rr.s(3) {
				t.Errorf("%dx%d text=%d%%: footer capTop=%d overlaps doneButton Max.Y+3=%d",
					sz[0], sz[1], textPct, capTop, rr.doneButton().Max.Y+rr.s(3))
			}
			if descBot >= rr.h {
				t.Errorf("%dx%d text=%d%%: footer descBot=%d clips screen height=%d",
					sz[0], sz[1], textPct, descBot, rr.h)
			}
		}
	}

	// 5. Same light entity in both a regular scrolling card and a compact dock must build separate
	// regular (16px) and compact (14px) glyph atlases so neither % label jumps in size on drag.
	doc, err := dashdoc.Parse([]byte(`{
		"schema": 1,
		"id": "dual-atlas-test",
		"path": "dual-atlas-test",
		"title": "Dual Atlas",
		"theme": {"id": "glass", "mode": "dark"},
		"docks": [{"id": "dock-bot", "edge": "bottom", "style": "flat", "size": 68, "cards": [
			{"id": "dock-light", "type": "light", "entity": "light.shared", "name": "Desk"}
		]}],
		"views": [{"path": "main", "title": "Main", "sections": [{"title": "Lights", "cards": [
			{"id": "card-light", "type": "light", "entity": "light.shared", "name": "Desk"}
		]}]}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	boards.Get().EntitiesStore().Update(hass.LiveEntity{
		ID:    "light.shared",
		State: "on",
		Attrs: map[string]any{"brightness": float64(128)},
	})
	dualS := scene{
		now:        now,
		phase:      "idle",
		showDash:   true,
		dashMode:   config.DashboardDrawn,
		drawn:      dashboard.Drawn{Local: &dashboard.LocalBoard{Doc: doc, ViewPath: "main"}, Version: 1},
		dashAdjust: dashAdjusting{entity: "light.shared", value: 50},
	}
	if _, ok := d.tryGPUBoard(dualS, now, false); !ok {
		t.Fatal("tryGPUBoard(dual regular+dock light drag) failed")
	}
	if d.gpuUI.board.dockAtlas == nil || d.gpuUI.board.dockCompactAtlas == nil {
		t.Fatalf("expected both dockAtlas (%v) and dockCompactAtlas (%v) for duplicate light entity",
			d.gpuUI.board.dockAtlas != nil, d.gpuUI.board.dockCompactAtlas != nil)
	}
	if d.gpuUI.board.dockAtlas.texH <= d.gpuUI.board.dockCompactAtlas.texH {
		t.Fatalf("expected regular glyph atlas (%dpx) taller than compact dock atlas (%dpx)",
			d.gpuUI.board.dockAtlas.texH, d.gpuUI.board.dockCompactAtlas.texH)
	}
}

func TestGPUCloudyDrawerFreezeAndBoardPulseRegressions(t *testing.T) {
	const dw, dh = 960, 480
	d, fbPath := startTestGPULLVMPipe(t, dw, dh)
	now := time.Date(2026, 12, 28, 15, 10, 0, 0, time.UTC)

	// 1. GPU fxCloudy forecast: zero per-tick uploads, live cloud drift, and visual parity with CPU.
	cloudyS := scene{
		now:         now,
		phase:       "idle",
		showWeather: true,
		sky:         fxCloudy,
		weather:     home.Weather{Temp: "14°", Condition: "partlycloudy"},
		forecast: []hass.Day{
			{When: now, Condition: "partlycloudy", High: 16, Low: 8, Rain: 20},
			{When: now.AddDate(0, 0, 1), Condition: "cloudy", High: 13, Low: 7, Rain: 40},
		},
	}
	if _, ok := d.tryGPUUI(cloudyS, now); !ok || d.gpuUI.prof.lastPath != "wx_cloudy" {
		t.Fatalf("GPU cloudy forecast failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbCloud1, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Compare GPU cloudy frame against CPU weatherPageKept at the exact same timestamp (unrotating 480x960 BGRA panel).
	cpuR := newRenderer(image.NewRGBA(image.Rect(0, 0, dw, dh)))
	cpuR.useFont()
	cpuR.weatherPageKept(cloudyS)
	cpuR.footer(cloudyS)
	badPx := 0
	for cy := 0; cy < dh; cy++ {
		px := dh - 1 - cy
		for cx := 0; cx < dw; cx++ {
			src := (cx*dh + px) * 4
			off := cy*cpuR.dst.Stride + cx*4
			dr := int(fbCloud1[src+2]) - int(cpuR.dst.Pix[off+0])
			dg := int(fbCloud1[src+1]) - int(cpuR.dst.Pix[off+1])
			db := int(fbCloud1[src+0]) - int(cpuR.dst.Pix[off+2])
			if dr < 0 {
				dr = -dr
			}
			if dg < 0 {
				dg = -dg
			}
			if db < 0 {
				db = -db
			}
			if dr > 6 || dg > 6 || db > 6 {
				badPx++
			}
		}
	}
	if badPx > 0 {
		t.Fatalf("GPU cloudy forecast differed from CPU in %d pixels (want 0 pixels > 6/255)", badPx)
	}
	// Advance 4 seconds so cloudDrift visibly moves without changing the minute key.
	cloudyKey1 := d.gpuUI.pages.key
	seqBeforeDrift := d.dev.CanvasSeq()
	cloudyS2 := cloudyS
	cloudyS2.now = now.Add(4 * time.Second)
	if _, ok := d.tryGPUUI(cloudyS2, cloudyS2.now); !ok || d.gpuUI.prof.lastPath != "wx_cloudy" {
		t.Fatalf("GPU cloudy forecast tick 2 failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	if d.gpuUI.pages.key != cloudyKey1 {
		t.Fatalf("cloudy drift repainted static textures: key %q -> %q", cloudyKey1, d.gpuUI.pages.key)
	}
	if d.dev.CanvasSeq() != seqBeforeDrift {
		t.Fatalf("cloudy drift uploaded canvas_tex (%d -> %d)", seqBeforeDrift, d.dev.CanvasSeq())
	}
	fbCloud2, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(fbCloud1, fbCloud2) {
		t.Fatal("GPU cloudy drift produced identical framebuffer after 4s")
	}

	// 2. Local Dashboard tap pulse renders in Set 0 (0 Mode B canvas_tex uploads across decay!).
	doc, err := dashdoc.Parse([]byte(`{
		"schema": 1,
		"id": "pulse-drawer-test",
		"path": "pulse-drawer-test",
		"title": "Pulse Drawer Test",
		"theme": {"id": "glass", "mode": "dark"},
		"views": [{"path": "main", "title": "Main", "sections": [{"cards": [
			{"id": "c1", "type": "light", "entity": "light.pulse_test", "name": "Lamp"}
		]}]}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	boardS := scene{
		now:      now,
		phase:    "idle",
		showDash: true,
		dashMode: config.DashboardDrawn,
		drawn:    dashboard.Drawn{Local: &dashboard.LocalBoard{Doc: doc, ViewPath: "main"}, Version: 1},
	}
	if _, ok := d.tryGPUUI(boardS, now); !ok || d.gpuUI.prof.lastPath != "dash" {
		t.Fatalf("initial GPU local board failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	seqPrePulse := d.dev.CanvasSeq()
	boardFeedback.mu.Lock()
	origRect, origRad, origCol, origStart, origDur := boardFeedback.pulseRect, boardFeedback.pulseRad, boardFeedback.pulseCol, boardFeedback.pulseStart, boardFeedback.pulseDur
	boardFeedback.pulseRect = image.Rect(40, 40, 260, 140)
	boardFeedback.pulseRad = 18
	boardFeedback.pulseCol = color.RGBA{255, 255, 255, 255}
	boardFeedback.pulseStart = now
	boardFeedback.pulseDur = 180 * time.Millisecond
	boardFeedback.mu.Unlock()
	t.Cleanup(func() {
		boardFeedback.mu.Lock()
		boardFeedback.pulseRect, boardFeedback.pulseRad, boardFeedback.pulseCol, boardFeedback.pulseStart, boardFeedback.pulseDur = origRect, origRad, origCol, origStart, origDur
		boardFeedback.mu.Unlock()
	})
	if _, ok := d.tryGPUUI(boardS, now.Add(16*time.Millisecond)); !ok {
		t.Fatal("GPU local board pulse frame 1 failed")
	}
	d.dev.Settle()
	fbPulse1, _ := os.ReadFile(fbPath)
	if _, ok := d.tryGPUUI(boardS, now.Add(96*time.Millisecond)); !ok {
		t.Fatal("GPU local board pulse frame 2 failed")
	}
	d.dev.Settle()
	fbPulse2, _ := os.ReadFile(fbPath)
	if d.dev.CanvasSeq() != seqPrePulse {
		t.Fatalf("local board tap pulse uploaded canvas_tex (%d -> %d); expected 0 Mode B uploads", seqPrePulse, d.dev.CanvasSeq())
	}
	if bytes.Equal(fbPulse1, fbPulse2) {
		t.Fatal("local board tap pulse decay produced identical pixels")
	}
	// Clear pulse so lastLive ("board") is recorded cleanly before Drawer open test.
	boardFeedback.mu.Lock()
	boardFeedback.pulseRect = image.Rectangle{}
	boardFeedback.pulseStart = time.Time{}
	boardFeedback.mu.Unlock()
	if _, ok := d.tryGPUUI(boardS, now.Add(220*time.Millisecond)); !ok {
		t.Fatal("settled GPU local board before drawer open failed")
	}

	// 3. Opening Drawer over Local Dashboard freezes "board" into t3 -> GPU Kawase blur (0 CPU fallback!).
	drwS := boardS
	drwS.showDrawer = true
	drwS.drawerTab = drawerRadio
	drwS.radio = home.Radio{Configured: true, Stations: []string{"Jazz FM", "News Radio"}}
	if _, ok := d.tryGPUUI(drwS, now.Add(240*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("opening GPU drawer over local board fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	if !d.gpuUI.drawerUsedFreeze {
		t.Fatal("opening GPU drawer over local board did not use t3 freeze (drawerLiveSource mismatch)")
	}
	// Close drawer cleanly.
	d.gpuUI.resetDrawer(d.dev)
	d.gpuUI.drawerWasOpen = false

	// 4. Opening Drawer over a muted fresh CPU canvas blurs canvas_tex into t8 on GPU (0 CPU blurQuarterRes!),
	// ONLY when underKey and minute match (never blurring a stale weather forecast behind a clock drawer!).
	withMuteLight(t, true, true)
	clockMuted := scene{now: now, phase: "idle", muted: true}
	if d.dev.CanvasSeq() == 0 {
		_ = d.dev.Present()
	}
	// Real muted CPU forecast (sky=fxNone) produces the same underKey as the clock, so
	// setCanvasUnderKey must refuse to stamp it and opening the clock drawer must not blur it!
	cpuForecastMuted := scene{now: now, phase: "idle", showWeather: true, sky: fxNone, muted: true}
	d.gpuUI.markCanvasFresh(d.dev.GPUFXGen(), d.dev.CanvasSeq(), gpuSlideBackdropOK(cpuForecastMuted))
	d.gpuUI.setCanvasHeaderMeta(cpuForecastMuted)
	d.gpuUI.setCanvasClockMeta(false, now.Truncate(time.Minute))
	d.gpuUI.setCanvasUnderKey(cpuForecastMuted, d.r.dst.Rect)
	drwMuted := clockMuted
	drwMuted.showDrawer = true
	drwMuted.drawerTab = drawerRadio
	drwMuted.radio = home.Radio{Configured: true, Stations: []string{"Jazz FM", "News Radio"}}
	if _, ok := d.tryGPUUI(drwMuted, now.Add(280*time.Millisecond)); ok || d.gpuUI.drawerCanvasBlurGen != 0 {
		t.Fatalf("opening GPU drawer after CPU forecast unexpectedly used drw0 blur (ok=%v blurGen=%d)", ok, d.gpuUI.drawerCanvasBlurGen)
	}
	d.gpuUI.drawerWasOpen = false
	// Matching plain clock underKey + minute must use GPU Kawase blur t8.
	d.gpuUI.markCanvasFresh(d.dev.GPUFXGen(), d.dev.CanvasSeq(), false)
	d.gpuUI.setCanvasHeaderMeta(clockMuted)
	d.gpuUI.setCanvasClockMeta(true, now.Truncate(time.Minute))
	d.gpuUI.setCanvasUnderKey(clockMuted, d.r.dst.Rect)
	if _, ok := d.tryGPUUI(drwMuted, now.Add(300*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("opening GPU drawer over muted fresh canvas fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.drawerCanvasBlurGen == 0 {
		t.Fatal("expected drawerCanvasBlurGen != 0 for muted fresh canvas drawer open")
	}
	// Subsequent scroll frame while muted must reuse the cached t8 blur without CPU fallback.
	drwMuted.drawerScroll = 40
	if _, ok := d.tryGPUUI(drwMuted, now.Add(332*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("scrolling GPU drawer over muted fresh canvas fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	d.gpuUI.resetDrawer(d.dev)
	d.gpuUI.drawerWasOpen = false

	// 5. Blocker #1 regression: Dashboard -> cloudy forecast -> Dashboard must not leak weather pixels via Mode B!
	if _, ok := d.tryGPUUI(boardS, now.Add(400*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "dash" {
		t.Fatalf("board before cloudy switch failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbBoardBefore, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	cloudySwitch := cloudyS
	cloudySwitch.now = now.Add(420 * time.Millisecond)
	if _, ok := d.tryGPUUI(cloudySwitch, cloudySwitch.now); !ok || d.gpuUI.prof.lastPath != "wx_cloudy" {
		t.Fatalf("cloudy switch failed: path=%q", d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(boardS, now.Add(440*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "dash" {
		t.Fatalf("board after cloudy switch failed: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbBoardAfter, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fbBoardBefore, fbBoardAfter) {
		t.Fatalf("board after cloudy switch differed in %d pixels (stale weather leaked into Mode B)",
			countChangedBytes(fbBoardBefore, fbBoardAfter))
	}

	// 6. Modern Now Playing with album art: opening Drawer swaps rd.Art to scaled copy, but GPU freeze still matches!
	thumb := image.NewRGBA(image.Rect(0, 0, 180, 180))
	artOrig := image.NewRGBA(image.Rect(0, 0, 320, 320))
	artScaled := image.NewRGBA(image.Rect(0, 0, dw, dh))
	modNP := scene{
		now:         now,
		phase:       "idle",
		nowPlaying:  true,
		modernMusic: true,
		playing:     true,
		radio:       home.Radio{Title: "Modern Track", Artist: "Artist", Thumb: thumb, Art: artOrig},
	}
	if _, ok := d.tryGPUUI(modNP, now.Add(500*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "nowplaying" {
		t.Fatalf("modern Now Playing failed: path=%q", d.gpuUI.prof.lastPath)
	}
	drwNP := modNP
	drwNP.radio.Art = artScaled // display.go scales rd.Art only when s.showDrawer is true
	drwNP.showDrawer = true
	drwNP.drawerTab = drawerRadio
	drwNP.radio.Configured = true
	drwNP.radio.Stations = []string{"Jazz FM", "News Radio"}
	if _, ok := d.tryGPUUI(drwNP, now.Add(520*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("opening Drawer over modern Now Playing fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	if !d.gpuUI.drawerUsedFreeze {
		t.Fatal("opening Drawer over modern Now Playing did not freeze t3")
	}
	d.gpuUI.resetDrawer(d.dev)
	d.gpuUI.drawerWasOpen = false

	// 7. Edit-mode bottom bar pulse routes through Mode B above t6 (visibly changes pixels) and
	// drawerLiveSource returns "" while editing a board.
	editBoardS := boardS
	editBoardS.drawn.Local = &dashboard.LocalBoard{Doc: doc, ViewPath: "main", Editing: true}
	if src := d.drawerLiveSource(editBoardS); src != "" {
		t.Fatalf("drawerLiveSource while editing = %q, want empty", src)
	}
	if _, ok := d.tryGPUUI(editBoardS, now.Add(600*time.Millisecond)); !ok {
		t.Fatal("edit board baseline failed")
	}
	d.dev.Settle()
	fbEdit1, _ := os.ReadFile(fbPath)
	boardFeedback.mu.Lock()
	boardFeedback.pulseRect = image.Rect(16, dh-52, 140, dh-8)
	boardFeedback.pulseRad = 12
	boardFeedback.pulseCol = color.RGBA{255, 255, 255, 255}
	boardFeedback.pulseStart = now.Add(610 * time.Millisecond)
	boardFeedback.pulseDur = 180 * time.Millisecond
	boardFeedback.mu.Unlock()
	if _, ok := d.tryGPUUI(editBoardS, now.Add(626*time.Millisecond)); !ok {
		t.Fatal("edit board pulse frame failed")
	}
	d.dev.Settle()
	fbEdit2, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbEdit1, fbEdit2); changed < 200 {
		t.Fatalf("edit-mode bottom bar pulse changed only %d pixels, want >= 200", changed)
	}
}
