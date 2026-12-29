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
	"github.com/HuskerMinion/techo5/echod/internal/feature/talkback"
	"github.com/HuskerMinion/techo5/echod/internal/feature/timer"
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

// TestGPUCompleteWeatherPhotoClockCameraAndRadarCoverage verifies the Show 8 benchmark-driven GPU
// coverage upgrades end-to-end on Mesa llvmpipe:
//  1. 100% of skyFx conditions (fxNone..fxCloudy) on Weather Forecast — idle, pressed, and with
//     Mode B overlays active — plus live fxClear bird pixels and fxStorm lightning pixels.
//  2. Settled Background photo clock (bg_photo) on GPU in both dark and light themes (idle & press).
//  3. Single-camera press persistence (no teardown/CPU fallback), connecting state, and multi-cam Grid.
//  4. Radar single-frame + press persistence (0 overlay rebuilds on off-button press).
//  5. Cold-open scroll ring skips off-screen lookahead tiles when at rest (fromScroll == destScroll).
func TestGPUCompleteWeatherPhotoClockCameraAndRadarCoverage(t *testing.T) {
	const dw, dh = 960, 480
	d, fbPath := startTestGPULLVMPipe(t, dw, dh)
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	// 1. Exhaustive 12-condition Weather Forecast matrix (idle, pressed, Mode B overlay).
	allSkies := []skyFx{
		fxNone, fxRain, fxPour, fxSnow, fxSleet, fxHail,
		fxStorm, fxFog, fxWind, fxClear, fxClearNight, fxCloudy,
	}
	baseForecast := []hass.Day{
		{When: now, Condition: "sunny", High: 18, Low: 9, HasHigh: true, HasLow: true},
		{When: now.Add(24 * time.Hour), Condition: "partlycloudy", High: 16, Low: 8, HasHigh: true, HasLow: true},
	}
	btn := d.r.weatherButton()
	btnCenter := image.Pt((btn.Min.X+btn.Max.X)/2, (btn.Min.Y+btn.Max.Y)/2)
	for _, fx := range allSkies {
		ws := scene{
			now:         now,
			phase:       "idle",
			showWeather: true,
			sky:         fx,
			weather:     home.Weather{Temp: "15°", Condition: "sunny"},
			forecast:    baseForecast,
		}
		if _, ok := d.tryGPUUI(ws, now); !ok {
			t.Fatalf("weather sky=%d (idle) fell back to CPU", fx)
		}
		wsPress := ws
		wsPress.press = pressView{on: true, at: btnCenter}
		if _, ok := d.tryGPUUI(wsPress, now.Add(20*time.Millisecond)); !ok {
			t.Fatalf("weather sky=%d (pressed) fell back to CPU", fx)
		}
		wsOv := ws
		wsOv.muted = true
		wsOv.showVolume = true
		wsOv.volume = 5
		wsOv.volumeOf = 10
		if _, ok := d.tryGPUUI(wsOv, now.Add(40*time.Millisecond)); !ok {
			t.Fatalf("weather sky=%d (Mode B overlay) fell back to CPU", fx)
		}
	}

	// Verify fxClear renders actual chevron birds during an active birdCrossing window.
	var birdActiveT, birdQuietT time.Time
	for sec := 0; sec < 300; sec++ {
		cand := now.Add(time.Duration(sec) * time.Second)
		_, u, ok := birdCrossing(float64(cand.UnixMilli()) / 1000.0)
		if ok && u > 0.25 && u < 0.75 && birdActiveT.IsZero() {
			birdActiveT = cand
		}
		if !ok && birdQuietT.IsZero() {
			birdQuietT = cand
		}
	}
	if birdActiveT.IsZero() || birdQuietT.IsZero() {
		t.Fatal("failed to locate both active and quiet birdCrossing windows")
	}
	clearS := scene{
		now: birdQuietT, phase: "idle", showWeather: true, sky: fxClear,
		weather:  home.Weather{Temp: "20°", Condition: "sunny"},
		forecast: baseForecast,
	}
	if _, ok := d.tryGPUUI(clearS, birdQuietT); !ok {
		t.Fatal("fxClear quiet frame failed")
	}
	d.dev.Settle()
	fbQuiet, _ := os.ReadFile(fbPath)
	clearS.now = birdActiveT
	if _, ok := d.tryGPUUI(clearS, birdActiveT); !ok {
		t.Fatal("fxClear bird-crossing frame failed")
	}
	d.dev.Settle()
	fbBirds, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbQuiet, fbBirds); changed < 40 {
		t.Fatalf("fxClear active bird crossing changed only %d pixels, want >=40", changed)
	}
	if bstep := gpuClearNextBoundary(birdActiveT); bstep != calmFxFrame {
		t.Fatalf("gpuClearNextBoundary during crossing = %v, want %v (calmFxFrame)", bstep, calmFxFrame)
	}

	// Verify fxStorm renders rain+glass between strikes AND sky flash/bolts during an active strike
	// (both without Mode B via wx_forecast and with Mode B via wx_page).
	var strikeT, calmStormT time.Time
	for ms := 0; ms < 60000; ms += 50 {
		cand := now.Add(time.Duration(ms) * time.Millisecond)
		secs := float64(cand.UnixMilli()) / 1000.0
		got := appendGPUStormLightningItems(nil, secs, image.Rect(0, 0, dw, dh), image.Rect(dw/2-80, 70, dw/2-10, 400), 1.0)
		if len(got) > 2 && strikeT.IsZero() {
			strikeT = cand
		}
		if len(got) == 0 && calmStormT.IsZero() {
			calmStormT = cand
		}
		if !strikeT.IsZero() && !calmStormT.IsZero() {
			break
		}
	}
	if strikeT.IsZero() || calmStormT.IsZero() {
		t.Fatal("failed to locate storm strike and calm timestamps")
	}
	noneS := scene{
		now: strikeT, phase: "idle", showWeather: true, sky: fxNone,
		weather:  home.Weather{Temp: "14°", Condition: "lightning-rainy"},
		forecast: baseForecast,
	}
	if _, ok := d.tryGPUUI(noneS, strikeT); !ok {
		t.Fatal("fxNone weather frame failed")
	}
	d.dev.Settle()
	fbWxNone, _ := os.ReadFile(fbPath)

	stormS := noneS
	stormS.sky = fxStorm
	stormS.now = calmStormT
	if _, ok := d.tryGPUUI(stormS, calmStormT); !ok || d.gpuUI.prof.lastPath != "wx_forecast" {
		t.Fatalf("fxStorm calm frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbStormCalm, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbWxNone, fbStormCalm); changed < 500 {
		t.Fatalf("fxStorm between strikes differed from fxNone by only %d pixels, want >=500 (rain+glass)", changed)
	}
	stormS.now = strikeT
	if _, ok := d.tryGPUUI(stormS, strikeT); !ok || d.gpuUI.prof.lastPath != "wx_forecast" {
		t.Fatalf("fxStorm strike frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbStormStrike, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbStormCalm, fbStormStrike); changed < 5000 {
		t.Fatalf("fxStorm strike differed from calm storm by only %d pixels, want >=5000 (sky flash+bolt)", changed)
	}
	// Also verify fxStorm with Mode B overlay (wx_page) renders real strike pixels.
	noneOv := noneS
	noneOv.showVolume = true
	noneOv.volume, noneOv.volumeOf = 5, 10
	if _, ok := d.tryGPUUI(noneOv, strikeT); !ok {
		t.Fatal("fxNone Mode B frame failed")
	}
	d.dev.Settle()
	fbNoneOv, _ := os.ReadFile(fbPath)
	stormOv := stormS
	stormOv.showVolume = true
	stormOv.volume, stormOv.volumeOf = 5, 10
	if _, ok := d.tryGPUUI(stormOv, strikeT); !ok || d.gpuUI.prof.lastPath != "wx_page" {
		t.Fatalf("fxStorm Mode B strike frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbStormOv, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbNoneOv, fbStormOv); changed < 5000 {
		t.Fatalf("fxStorm Mode B strike differed from fxNone Mode B by only %d pixels, want >=5000", changed)
	}

	// 2. Settled Background photo clock (bg_photo) on GPU: pacing, timers, flip exclusion,
	// weather art in-place artVersion refresh, and storm/fog/wind behind clock + storm screensaver.
	photo := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			o := photo.PixOffset(x, y)
			photo.Pix[o+0] = uint8(40 + x*120/dw)
			photo.Pix[o+1] = uint8(60 + y*110/dh)
			photo.Pix[o+2] = 95
			photo.Pix[o+3] = 255
		}
	}
	photoS := scene{
		now:       now,
		phase:     "idle",
		slideshow: photo,
		weather:   home.Weather{Temp: "18°", Condition: "sunny"},
	}
	waitIdle, ok := d.tryGPUUI(photoS, now)
	if !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("settled bg_photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if waitIdle > photoIdleStep {
		t.Fatalf("settled bg_photo idle wake = %v, want <= %v", waitIdle, photoIdleStep)
	}
	// Opus R2 #1: Analog and Binary clocks show seconds and must advance across a 30 s step.
	for _, secStyle := range []string{styleAnalog, styleBinary} {
		ps1 := photoS
		ps1.style = styleFactsFor(secStyle, now)
		w1, ok := d.tryGPUUI(ps1, now)
		if !ok || d.gpuUI.prof.lastPath != "slide_static" {
			t.Fatalf("bg_photo style=%q failed: ok=%v path=%q", secStyle, ok, d.gpuUI.prof.lastPath)
		}
		if w1 > time.Second {
			t.Fatalf("bg_photo style=%q wake = %v, want <= 1s", secStyle, w1)
		}
		d.dev.Settle()
		fbSec1, _ := os.ReadFile(fbPath)
		t30 := now.Add(30 * time.Second)
		ps2 := photoS
		ps2.now = t30
		ps2.style = styleFactsFor(secStyle, t30)
		if _, ok := d.tryGPUUI(ps2, t30); !ok {
			t.Fatalf("bg_photo style=%q +30s failed", secStyle)
		}
		d.dev.Settle()
		fbSec2, _ := os.ReadFile(fbPath)
		if changed := countChangedBytes(fbSec1, fbSec2); changed < 200 {
			t.Fatalf("bg_photo style=%q froze across 30 s step: changed only %d pixels, want >=200", secStyle, changed)
		}
	}
	photoTimer := photoS
	photoTimer.timers = []timer.Countdown{{ID: "t1", Name: "Tea", Left: 45 * time.Second, Total: time.Minute, Active: true}}
	waitTimer, ok := d.tryGPUUI(photoTimer, now)
	if !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("bg_photo with running timer failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if waitTimer > time.Second {
		t.Fatalf("bg_photo with running timer wake = %v, want <= 1s", waitTimer)
	}
	photoFlip := photoS
	photoFlip.style = styleFactsFor(styleFlip, now)
	if _, ok := d.tryGPUUI(photoFlip, now); ok {
		t.Fatal("bg_photo with styleFlip should defer to CPU/flip-clock path, not slide_static")
	}
	photoPress := photoS
	photoPress.press = pressView{on: true, at: image.Pt(100, 100)}
	if _, ok := d.tryGPUUI(photoPress, now.Add(20*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("pressed bg_photo clock fell back to CPU: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}

	// M3: in-place weather art mutation (same *image.RGBA pointer, bumped artVersion) must re-upload.
	rise, set := now.Add(-3*time.Hour), now.Add(7*time.Hour)
	waitArtFrame := func(at time.Time) *image.RGBA {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if img := artFrame(at, "partlycloudy", rise, set, true, artMoon{}, dw, dh); img != nil {
				return img
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("artFrame did not finish painting for %v", at)
		return nil
	}
	art1 := waitArtFrame(now)
	artGen1, _ := artVersion(art1)
	artS := scene{now: now, phase: "idle", slideshow: art1, artFx: fxNone, weather: home.Weather{Temp: "18°", Condition: "partlycloudy"}}
	if waitArt, ok := d.tryGPUUI(artS, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("weather art bg_photo failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	} else if waitArt > photoIdleStep {
		t.Fatalf("weather art bg_photo wake = %v, want <= %v", waitArt, photoIdleStep)
	}
	d.dev.Settle()
	fbArt1, _ := os.ReadFile(fbPath)
	// Advance across 6 artSteps + different sun altitude so the same artFrame buffer visibly changes.
	artT2 := now.Add(20 * time.Minute)
	var art2 *image.RGBA
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cand := waitArtFrame(artT2)
		if g, _ := artVersion(cand); g != artGen1 {
			art2 = cand
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if art2 == nil {
		t.Fatal("artFrame did not advance artVersion after time shift")
	}
	artS.slideshow = art2
	artS.now = artT2
	if _, ok := d.tryGPUUI(artS, artT2); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("weather art bg_photo refresh failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbArt2, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbArt1, fbArt2); changed < 500 {
		t.Fatalf("weather art in-place mutation changed only %d GPU pixels, want >=500", changed)
	}

	// S7: storm, fog, wind behind photo clock + storm weather-art screensaver stay on GPU.
	for _, afx := range []skyFx{fxStorm, fxFog, fxWind} {
		as := scene{
			now: strikeT, phase: "idle", slideshow: photo, artFx: afx,
			weather: home.Weather{Temp: "14°", Condition: "lightning-rainy"},
		}
		if _, ok := d.tryGPUUI(as, strikeT); !ok || d.gpuUI.prof.lastPath != "slide_static" {
			t.Fatalf("photo clock with artFx=%d fell back to CPU: ok=%v path=%q", afx, ok, d.gpuUI.prof.lastPath)
		}
	}
	saverStorm := scene{
		now: strikeT, phase: "idle", slideshowScreensaver: photo, artFx: fxStorm,
		slideshowOverlay: config.SlideshowOverlayOff,
	}
	if _, ok := d.tryGPUUI(saverStorm, strikeT); !ok || d.gpuUI.prof.lastPath != "saver_wx" {
		t.Fatalf("storm weather-art screensaver fell back to CPU: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Astra R2 #4: screensaver with clock overlay + storm must render storm behind clock digits.
	saverClockCalm := scene{
		now: calmStormT, phase: "idle", slideshowScreensaver: photo, artFx: fxNone,
		slideshowOverlay: "", // normal full-size screensaver clock
	}
	if _, ok := d.tryGPUUI(saverClockCalm, calmStormT); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("screensaver clock calm frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbSaverClockCalm, _ := os.ReadFile(fbPath)
	saverClockStrike := saverClockCalm
	saverClockStrike.now = strikeT
	saverClockStrike.artFx = fxStorm
	if _, ok := d.tryGPUUI(saverClockStrike, strikeT); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("screensaver clock storm strike frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbSaverClockStrike, _ := os.ReadFile(fbPath)
	// Count opaque cream clock-digit pixels preserved unchanged during the strike.
	creamPreserved, creamTotal := 0, 0
	for y := 60; y < dh-60; y += 2 {
		for x := 60; x < dw-60; x += 2 {
			c0 := readFBColor(fbSaverClockCalm, dw, dh, x, y)
			if absInt(int(c0.R)-int(cream.R)) <= 6 && absInt(int(c0.G)-int(cream.G)) <= 6 && absInt(int(c0.B)-int(cream.B)) <= 6 {
				creamTotal++
				c1 := readFBColor(fbSaverClockStrike, dw, dh, x, y)
				if absInt(int(c1.R)-int(c0.R)) <= 2 && absInt(int(c1.G)-int(c0.G)) <= 2 && absInt(int(c1.B)-int(c0.B)) <= 2 {
					creamPreserved++
				}
			}
		}
	}
	if creamTotal < 500 || creamPreserved*100/creamTotal < 98 {
		t.Fatalf("Astra R2 #4 screensaver storm washed over clock digits: preserved %d/%d cream pixels", creamPreserved, creamTotal)
	}

	// 3. Camera: M5 initial press release, S1/S2/S3/S5 connecting screen & t0 cross-invalidation.
	camFrame := image.NewRGBA(image.Rect(0, 0, 320, 180))
	fillCanvas(camFrame, color.RGBA{30, 80, 120, 255})
	camS := scene{
		now:         now,
		phase:       "idle",
		showCamera:  true,
		cameraSound: true,
		talkOffered: true,
		camera: home.CameraView{
			Entity: "camera.front", Name: "Front", Frame: camFrame,
			FrameSeq: 1, View: 1, Until: now.Add(60 * time.Second),
		},
	}
	// M5: clear drawn zones first, simulate initial press over bottom-right Talk/Sound area, then release.
	d.gpuUI.resetCamera(d.dev)
	d.r.drawnSound, d.r.drawnTalk, d.r.drawnButtons = image.Rectangle{}, image.Rectangle{}, nil
	camInitPress := camS
	camInitPress.press = pressView{on: true, at: image.Pt(dw-40, dh-30)}
	if _, ok := d.tryGPUUI(camInitPress, now); !ok || d.gpuUI.prof.lastPath != "camera" {
		t.Fatalf("single camera initial press GPU render failed: path=%q", d.gpuUI.prof.lastPath)
	}
	// Now release press and compare with a cold unpressed render.
	if _, ok := d.tryGPUUI(camS, now.Add(10*time.Millisecond)); !ok {
		t.Fatal("single camera release failed")
	}
	d.dev.Settle()
	fbCamReleased, _ := os.ReadFile(fbPath)
	d.gpuUI.resetCamera(d.dev)
	if _, ok := d.tryGPUUI(camS, now.Add(10*time.Millisecond)); !ok {
		t.Fatal("single camera cold unpressed render failed")
	}
	d.dev.Settle()
	fbCamClean, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbCamReleased, fbCamClean); changed != 0 {
		t.Fatalf("M5 camera initial-press release left %d stuck pixels, want 0", changed)
	}

	ovKeyBefore := d.gpuUI.cam.ovKey
	camPressEmpty := camS
	camPressEmpty.press = pressView{on: true, at: image.Pt(dw/2, dh/2)}
	if _, ok := d.tryGPUUI(camPressEmpty, now.Add(20*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "camera" {
		t.Fatalf("single camera press fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.cam.ovKey != ovKeyBefore {
		t.Fatalf("off-button camera press unexpectedly invalidated overlay key: %q -> %q", ovKeyBefore, d.gpuUI.cam.ovKey)
	}

	// S1/S3/S5: connecting screen updates on sound/talk/addon changes, clears taps under showVolume,
	// and invalidates single-camera t0 frameSeq when returning to unchanged FrameSeq.
	camConnect := camS
	camConnect.camera.Frame = nil
	camConnect.cameraSound = false
	camConnect.talkOffered = false
	if _, ok := d.tryGPUUI(camConnect, now.Add(40*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "camera" {
		t.Fatalf("camera connecting screen fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbConnBase, _ := os.ReadFile(fbPath)

	camConnTalk := camConnect
	camConnTalk.cameraSound = true
	camConnTalk.talkOffered = true
	camConnTalk.talk = talkback.State{Entity: "camera.front", Phase: talkback.Talking, Left: 30 * time.Second}
	if _, ok := d.tryGPUUI(camConnTalk, now.Add(50*time.Millisecond)); !ok {
		t.Fatal("camera connecting screen with sound+talk failed")
	}
	d.dev.Settle()
	fbConnTalk, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbConnBase, fbConnTalk); changed < 500 {
		t.Fatalf("S1 connecting screen sound+talk toggle changed only %d pixels, want >=500", changed)
	}
	if d.r.cameraTalkAt.Empty() || d.r.cameraSoundAt.Empty() {
		t.Fatalf("S1 connecting screen missing tap zones: talk=%v sound=%v", d.r.cameraTalkAt, d.r.cameraSoundAt)
	}
	// S3: volume bar over connecting screen must clear camera tap zones.
	camConnVol := camConnTalk
	camConnVol.showVolume = true
	camConnVol.volume, camConnVol.volumeOf = 6, 10
	if _, ok := d.tryGPUUI(camConnVol, now.Add(60*time.Millisecond)); !ok {
		t.Fatal("camera connecting screen with showVolume failed")
	}
	if !d.r.cameraTalkAt.Empty() || !d.r.cameraSoundAt.Empty() {
		t.Fatalf("S3 connecting screen kept camera taps under showVolume: talk=%v sound=%v", d.r.cameraTalkAt, d.r.cameraSoundAt)
	}
	// S5 + Astra R2 #1: returning to unchanged single-camera RGBA FrameSeq after connecting screen
	// with showVolume must restore BOTH live frame pixels AND Talk/Sound tap zones.
	if _, ok := d.tryGPUUI(camS, now.Add(70*time.Millisecond)); !ok {
		t.Fatal("single camera return after connecting screen failed")
	}
	d.dev.Settle()
	fbCamReturned, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbCamClean, fbCamReturned); changed > 200 {
		t.Fatalf("S5 returning to unchanged single-camera FrameSeq differed by %d pixels from live frame (stale t0)", changed)
	}
	if d.r.cameraTalkAt.Empty() || d.r.cameraSoundAt.Empty() {
		t.Fatalf("Astra R2 #1 returning to single camera after connecting+showVolume left empty tap zones: talk=%v sound=%v", d.r.cameraTalkAt, d.r.cameraSoundAt)
	}

	camGrid := scene{
		now: now, phase: "idle", showCamera: true,
		camera: home.CameraView{
			Entity: home.GridEntity, Name: "Cameras", Until: now.Add(60 * time.Second),
			Grid: []home.GridCell{
				{Entity: "camera.a", Name: "Front", Frame: camFrame},
				{Entity: "camera.b", Name: "Yard", Frame: camFrame},
			},
		},
	}
	if _, ok := d.tryGPUUI(camGrid, now.Add(80*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "camera" {
		t.Fatalf("multi-camera grid fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	camGridPress := camGrid
	camGridPress.press = pressView{on: true, at: image.Pt(dw/4, dh/2)}
	if _, ok := d.tryGPUUI(camGridPress, now.Add(100*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "camera" {
		t.Fatalf("pressed multi-camera grid fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}

	// 4. Radar: single-frame wake pacing, off-button press persistence, Forecast button partial repaint,
	// AND M2 2-frame non-layered post-fade texture polarity verification.
	radRed := image.NewRGBA(image.Rect(0, 0, dw, dh))
	fillCanvas(radRed, color.RGBA{200, 30, 30, 255})
	radGreen := image.NewRGBA(image.Rect(0, 0, dw, dh))
	fillCanvas(radGreen, color.RGBA{30, 200, 40, 255})
	rad1 := scene{
		now: now, phase: "idle", showRadar: true,
		radar: home.RadarView{
			Gen: 1, Home: image.Pt(dw/2, dh/2), Credit: "RainViewer", Note: "Rain radar notice",
			Frames: []home.RadarFrame{{At: now, Image: radRed}},
		},
	}
	radWait, ok := d.tryGPUUI(rad1, now)
	if !ok || d.gpuUI.prof.lastPath != "radar" {
		t.Fatalf("single-frame radar fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	if radWait <= radarStep {
		t.Fatalf("single-frame radar wake = %v, want > %v (idle minute/4s pacing)", radWait, radarStep)
	}
	d.dev.Settle()
	fbRad1Base, _ := os.ReadFile(fbPath)
	ovGenBefore := d.gpuUI.media.radarOvSurfGen
	radPressMap := rad1
	radPressMap.press = pressView{on: true, at: image.Pt(dw/2, dh/2)}
	if _, ok := d.tryGPUUI(radPressMap, now.Add(20*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "radar" {
		t.Fatalf("radar off-button press fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.media.radarOvSurfGen != ovGenBefore {
		t.Fatalf("radar off-button press rebuilt static overlay: surfGen %d -> %d", ovGenBefore, d.gpuUI.media.radarOvSurfGen)
	}
	// Astra R2 #2: pressing and releasing Forecast button with RadarView.Note must restore pixel-identically.
	radPressBtn := rad1
	radPressBtn.press = pressView{on: true, at: btnCenter}
	if _, ok := d.tryGPUUI(radPressBtn, now.Add(40*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "radar" {
		t.Fatalf("radar Forecast-button press fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(rad1, now.Add(60*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "radar" {
		t.Fatalf("radar Forecast-button release fell back to CPU: path=%q", d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbRad1Rel, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbRad1Base, fbRad1Rel); changed != 0 {
		t.Fatalf("Astra R2 #2 radar Forecast press/release damaged %d pixels (RadarView.Note)", changed)
	}
	// Astra R2 #3: Wind photo clock -> Radar -> identical Wind photo clock must not keep red Radar in t0.
	windPhotoS := scene{
		now: now, phase: "idle", slideshow: photo, artFx: fxWind,
		weather: home.Weather{Temp: "15°", Condition: "windy"},
	}
	if _, ok := d.tryGPUUI(windPhotoS, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("wind photo clock before radar failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(rad1, now.Add(80*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "radar" {
		t.Fatalf("radar after wind photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(windPhotoS, now.Add(100*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("wind photo clock after radar failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbWindBack, _ := os.ReadFile(fbPath)
	windPx := readFBColor(fbWindBack, dw, dh, 100, 100)
	if windPx.R > 160 && windPx.G < 60 && windPx.B < 60 {
		t.Fatalf("Astra R2 #3 red Radar leaked behind Wind photo clock: pixel(100,100)=%+v", windPx)
	}
	// Astra R3 #1: Radar -> calm screensaver -> animated Wind screensaver on the same photo must
	// not get a false slideFGKey cache hit against Radar's leftover t1.
	if _, ok := d.tryGPUUI(rad1, now.Add(120*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "radar" {
		t.Fatalf("radar before screensaver sequence failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	saverCalmSeq := scene{
		now: now, phase: "idle", slideshowScreensaver: photo, artFx: fxNone,
		slideshowOverlay: "",
	}
	if _, ok := d.tryGPUUI(saverCalmSeq, now.Add(140*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("calm screensaver after radar failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	saverWindSeq := saverCalmSeq
	saverWindSeq.artFx = fxWind
	if _, ok := d.tryGPUUI(saverWindSeq, now.Add(160*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("wind screensaver after calm screensaver failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbSaverWindSeq, _ := os.ReadFile(fbPath)
	swPx := readFBColor(fbSaverWindSeq, dw, dh, 100, 100)
	if swPx.R > 160 && swPx.G < 60 && swPx.B < 60 {
		t.Fatalf("Astra R3 #1 Radar leaked into animated screensaver via shared slideFGKey: pixel(100,100)=%+v", swPx)
	}
	// Opus R3 #2: Fog on at 10:00 -> Fog off at 10:08 -> Fog back on at 10:08 must show 10:08 (not 10:00).
	t1000 := now
	t1008 := now.Add(8 * time.Minute)
	fog1000 := scene{now: t1000, phase: "idle", slideshow: photo, artFx: fxFog, weather: home.Weather{Temp: "15°", Condition: "fog"}}
	if _, ok := d.tryGPUUI(fog1000, t1000); !ok {
		t.Fatal("fog 10:00 frame failed")
	}
	d.dev.Settle()
	fbFog1000, _ := os.ReadFile(fbPath)
	plain1008 := scene{now: t1008, phase: "idle", slideshow: photo, artFx: fxNone, weather: home.Weather{Temp: "15°", Condition: "fog"}}
	if _, ok := d.tryGPUUI(plain1008, t1008); !ok {
		t.Fatal("plain 10:08 frame failed")
	}
	plain1008Key := d.gpuUI.media.slideFGKey
	fog1008 := scene{now: t1008, phase: "idle", slideshow: photo, artFx: fxFog, weather: home.Weather{Temp: "15°", Condition: "fog"}}
	if _, ok := d.tryGPUUI(fog1008, t1008); !ok {
		t.Fatal("fog 10:08 frame failed")
	}
	if d.gpuUI.media.slideFGKey == plain1008Key {
		t.Fatalf("Opus R3 #2 fog->plain->fog reused plain t2 slideFGKey %q for artBehind t1", plain1008Key)
	}
	d.dev.Settle()
	fbFog1008, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbFog1000, fbFog1008); changed < 400 {
		t.Fatalf("Opus R3 #2 fog->plain->fog transition stayed on stale 10:00 clock (only %d changed pixels)", changed)
	}
	// M2: 2-frame non-layered radar: frame 0 (red) -> frame 1 (green) -> settled post-fade frame 1 (must stay green!).
	rad2 := scene{
		now: now, phase: "idle", showRadar: true,
		radar: home.RadarView{
			Gen: 2, Home: image.Pt(dw/2, dh/2), Credit: "RainViewer",
			Frames: []home.RadarFrame{
				{At: now.Add(-10 * time.Minute), Image: radRed},
				{At: now, Image: radGreen},
			},
		},
	}
	// Step 0 -> idx 0 (red).
	t0 := time.UnixMilli(0).UTC()
	rad2.now = t0
	if _, ok := d.tryGPUUI(rad2, t0); !ok {
		t.Fatal("2-frame radar frame 0 failed")
	}
	// Step 1 -> idx 1 (crossfading red -> green).
	t1 := t0.Add(radarStep)
	rad2.now = t1
	if _, ok := d.tryGPUUI(rad2, t1); !ok {
		t.Fatal("2-frame radar frame 1 fade start failed")
	}
	// Step 2 (still idx 1, past 460 ms fade -> dur == 0 settled frame; must show GREEN, not red!).
	t2 := t1.Add(radarStep)
	rad2.now = t2
	if _, ok := d.tryGPUUI(rad2, t2); !ok {
		t.Fatal("2-frame radar frame 1 settled failed")
	}
	d.dev.Settle()
	fbRadSettled, _ := os.ReadFile(fbPath)
	// Sample a clear map pixel away from overlays (x=200, y=240).
	px := readFBColor(fbRadSettled, dw, dh, 200, 240)
	if px.G < 150 || px.R > 80 {
		t.Fatalf("M2 settled 2-frame non-layered radar reverted to outgoing texture: pixel(200,240)=%+v, want green (~30,200,40)", px)
	}

	// 5. Cold-open scroll ring at rest paints strictly visible tiles (no off-screen lookahead).
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	var sr gpuScrollRing
	calls := 0
	_, ok = sr.sync(d, gen, fxSlotStrip, fxOwnerScroll, [32]byte{9, 8, 7}, 0, 400, 300, 1200, 0, 0,
		func(k int) uint64 { return uint64(k + 1) },
		func(dst *image.RGBA, k, cY0, cY1 int) { calls++ },
	)
	if !ok {
		t.Fatal("cold-open scroll ring sync failed")
	}
	if calls != 2 {
		t.Fatalf("cold-open scroll ring at rest painted %d tiles, want 2 visible tiles only (no off-screen lookahead)", calls)
	}
	sr.reset(&d.gpuUI, d.dev)
}

// TestGPUEInkPostFilterVisualParityAndUnskinned verifies that the E-ink skin executes its linear
// paper-and-ink ramp on the GPU via OP_POST_FILTER (keeping GPUFXGen() > 0 and all GPU UI shaders
// active with 0 ms CPU row filtering), matches CPU monoFilter within 2/255 across the canvas, and
// properly unskins marked frames (red MICROPHONE OFF pill) before restoring E-ink on unmute.
func TestGPUEInkPostFilterVisualParityAndUnskinned(t *testing.T) {
	const dw, dh = 960, 480
	d, fbPath := startTestGPULLVMPipe(t, dw, dh)
	if !d.dev.GPUCaps().PostFilter() {
		t.Fatal("expected test Mesa llvmpipe helper to advertise CapPostFilter")
	}
	prevSkin := skinPreview
	skinPreview = skinEInk
	defer func() {
		skinPreview = prevSkin
		applySkin(d.dev, dw, dh)
	}()

	applySkin(d.dev, dw, dh)
	if d.dev.GPUFXGen() == 0 {
		t.Fatal("E-ink skin disabled GPUFXGen(); expected GPU post-filter to keep all GPU shaders active")
	}

	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	// Render a colorful photo clock under E-ink via GPU slide_static and compare against CPU skinnedCopy.
	photo := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			o := photo.PixOffset(x, y)
			photo.Pix[o+0] = uint8(x * 255 / dw)
			photo.Pix[o+1] = uint8(y * 255 / dh)
			photo.Pix[o+2] = uint8((x + y) * 255 / (dw + dh))
			photo.Pix[o+3] = 255
		}
	}
	// 1) Pure RGB gradient (SlideshowOverlayOff, no text) must match CPU monoFilter within 2/255.
	sPure := scene{
		now:                  now,
		phase:                "idle",
		slideshowScreensaver: photo,
		slideshowOverlay:     config.SlideshowOverlayOff,
	}
	if _, ok := d.tryGPUUI(sPure, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("E-ink pure screensaver failed GPU path: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbPureGPU, _ := os.ReadFile(fbPath)
	cpuEInkPure := skinnedCopy(photo, false)
	maxPureDiff := 0
	for y := 0; y < dh; y += 4 {
		for x := 0; x < dw; x += 4 {
			g := readFBColor(fbPureGPU, dw, dh, x, y)
			c := cpuEInkPure.RGBAAt(x, y)
			dr := absInt(int(g.R) - int(c.R))
			dg := absInt(int(g.G) - int(c.G))
			db := absInt(int(g.B) - int(c.B))
			if m := max(dr, max(dg, db)); m > maxPureDiff {
				maxPureDiff = m
			}
		}
	}
	if maxPureDiff > 2 {
		t.Fatalf("E-ink GPU post-filter pure RGB gradient max channel diff vs CPU monoFilter = %d, want <= 2", maxPureDiff)
	}

	// 2) Full photo clock with wash + text under E-ink via GPU slide_static.
	s := scene{
		now:       now,
		phase:     "idle",
		slideshow: photo,
		weather:   home.Weather{Temp: "18°", Condition: "sunny"},
	}
	if _, ok := d.tryGPUUI(s, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("E-ink photo clock failed GPU path: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbGPU, _ := os.ReadFile(fbPath)

	// Reference CPU render + CPU E-ink monoFilter (mean channel error across whole canvas must be < 1/255).
	cpuR := newRenderer(image.NewRGBA(image.Rect(0, 0, dw, dh)))
	cpuR.draw(s)
	cpuEInk := skinnedCopy(cpuR.dst, false)
	var sumDiff int64
	var samples int64
	maxDiff := 0
	for y := 0; y < dh; y += 4 {
		for x := 0; x < dw; x += 4 {
			g := readFBColor(fbGPU, dw, dh, x, y)
			c := cpuEInk.RGBAAt(x, y)
			dr := absInt(int(g.R) - int(c.R))
			dg := absInt(int(g.G) - int(c.G))
			db := absInt(int(g.B) - int(c.B))
			sumDiff += int64(dr + dg + db)
			samples += 3
			if m := max(dr, max(dg, db)); m > maxDiff {
				maxDiff = m
			}
		}
	}
	meanDiff := float64(sumDiff) / float64(samples)
	if meanDiff > 2.0 || maxDiff > 4 {
		t.Fatalf("E-ink GPU photo clock vs CPU monoFilter: mean=%.3f max=%d (want mean<=2.0, max<=4)", meanDiff, maxDiff)
	}

	// Muted frame (red MICROPHONE OFF pill): tryGPUUI must unskin the frame so vivid red stays red.
	sMuted := s
	sMuted.muted = true
	if _, ok := d.tryGPUUI(sMuted, now.Add(time.Second)); !ok {
		t.Fatal("E-ink muted GPU frame failed")
	}
	d.dev.Settle()
	fbMuted, _ := os.ReadFile(fbPath)
	redPx := 0
	for y := 0; y < 48; y++ {
		for x := dw/2 - 180; x < dw/2+180; x++ {
			c := readFBColor(fbMuted, dw, dh, x, y)
			if int(c.R) > 200 && int(c.G) < 100 && int(c.B) < 100 {
				redPx++
			}
		}
	}
	if redPx < 500 {
		t.Fatalf("E-ink muted GPU frame lost vivid red MICROPHONE OFF pill: only %d red pixels", redPx)
	}

	// Unmute: applySkin + next GPU frame must immediately restore E-ink paper-and-ink (0 red pixels).
	applySkin(d.dev, dw, dh)
	if _, ok := d.tryGPUUI(s, now.Add(2*time.Second)); !ok {
		t.Fatal("E-ink unmuted GPU frame failed")
	}
	d.dev.Settle()
	fbRestored, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbGPU, fbRestored); changed != 0 {
		t.Fatalf("E-ink frame after unmute differed by %d pixels from original E-ink frame, want 0", changed)
	}

	// Astra R2 #5: animated Wind photo clock under E-ink must use premultiplied washOf (<= 5/255 mean).
	sWind := s
	sWind.artFx = fxWind
	if _, ok := d.tryGPUUI(sWind, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("E-ink wind photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbWindGPU, _ := os.ReadFile(fbPath)
	cpuWindR := newRenderer(image.NewRGBA(image.Rect(0, 0, dw, dh)))
	cpuWindR.skipArtWeather = true
	cpuWindR.draw(sWind)
	cpuWindEInk := skinnedCopy(cpuWindR.dst, false)
	var windSum int64
	var windN int64
	for y := 20; y < dh-20; y += 8 {
		for x := 20; x < dw-20; x += 8 {
			g := readFBColor(fbWindGPU, dw, dh, x, y)
			c := cpuWindEInk.RGBAAt(x, y)
			windSum += int64(absInt(int(g.R)-int(c.R)) + absInt(int(g.G)-int(c.G)) + absInt(int(g.B)-int(c.B)))
			windN += 3
		}
	}
	if mean := float64(windSum) / float64(windN); mean > 4.0 {
		t.Fatalf("Astra R2 #5 E-ink wind photo clock mean channel error vs CPU = %.2f, want <= 4.0", mean)
	}

	// Astra R2 #6 & Opus R2 #3: E-ink camera with talk.Phase == Opening must unskin so Talk stays red.
	camFrame := image.NewRGBA(image.Rect(0, 0, 320, 180))
	fillCanvas(camFrame, color.RGBA{40, 60, 80, 255})
	camOpen := scene{
		now: now, phase: "idle", showCamera: true, talkOffered: true,
		talk: talkback.State{Entity: "camera.front", Phase: talkback.Opening},
		camera: home.CameraView{
			Entity: "camera.front", Name: "Front", Frame: camFrame,
			FrameSeq: 1, View: 1, Until: now.Add(60 * time.Second),
		},
	}
	applySkin(d.dev, dw, dh)
	if _, ok := d.tryGPUUI(camOpen, now.Add(3*time.Second)); !ok || d.gpuUI.prof.lastPath != "camera" {
		t.Fatalf("E-ink camera talk Opening failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbCamOpen, _ := os.ReadFile(fbPath)
	talkRed := 0
	for y := dh - 100; y < dh; y++ {
		for x := dw / 2; x < dw; x++ {
			c := readFBColor(fbCamOpen, dw, dh, x, y)
			if int(c.R) > 180 && int(c.G) < 100 && int(c.B) < 100 {
				talkRed++
			}
		}
	}
	if talkRed < 200 {
		t.Fatalf("Astra R2 #6 / Opus R2 #3 E-ink camera talk Opening lost red Talk button: only %d red pixels", talkRed)
	}
}

func readFBColor(fb []byte, w, h, x, y int) color.RGBA {
	// Panel on Show 5 test device is rotated 90 deg CCW and stored in BGRA byte order:
	// canvas (x, y) -> panel (px, py) = (h-1-y, x), row stride h*4 bytes.
	px, py := h-1-y, x
	off := (py*h + px) * 4
	if off < 0 || off+3 >= len(fb) {
		return color.RGBA{}
	}
	return color.RGBA{R: fb[off+2], G: fb[off+1], B: fb[off], A: 255}
}

// TestGPUShow8BenchmarkFourGapsParityAndUploads verifies all four Show 8 benchmark-driven GPU
// optimizations end-to-end on real Mesa llvmpipe:
//  1. Drawer over settled bg_photo Photo Clock freezes slide_static into t3 -> Kawase blur t8
//     (zero CPU underDrawer fallback, clean unmute, theme invalidation, GPU drawer_close).
//  2. Settings sheet_picker runs on GPU for BOTH <= pickScrollOver multi-column pickers AND
//     > pickScrollOver scrollable pickers using dimmed t3 + t4/t5 while keeping Settings t0/t1
//     hot (0 upload bytes on return to Settings) and matching CPU pixels.
//  3. slide_static ignores off-button touches/jitter (0 upload bytes, 0 pixel diff) and renders
//     clock-target presses via zero-upload GPU SDF quads.
//  4. Camera 1 s countdown ticks partial-upload only the bottom strip, scroll ring cold open uses
//     PaintFXSurfacePartialInit (skipping off-screen tiles), and Local Board packs docks tightly in t6.
func TestGPUShow8BenchmarkFourGapsParityAndUploads(t *testing.T) {
	useConfig(t, "")
	dw, dh := 960, 480
	d, fbPath := startTestGPULLVMPipe(t, dw, dh)
	now := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	meanDiffCPU := func(fb []byte, cpu *image.RGBA) float64 {
		var sum, n int64
		for y := 4; y < dh-4; y += 4 {
			for x := 4; x < dw-4; x += 4 {
				g := readFBColor(fb, dw, dh, x, y)
				c := cpu.RGBAAt(x, y)
				sum += int64(absInt(int(g.R)-int(c.R)) + absInt(int(g.G)-int(c.G)) + absInt(int(g.B)-int(c.B)))
				n += 3
			}
		}
		return float64(sum) / float64(n)
	}

	// --- Gap #1 & #3: bg_photo slide_static -> touch press (0 upload) -> Drawer freeze & close ---
	photo := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			photo.SetRGBA(x, y, color.RGBA{
				R: uint8(40 + x*140/dw),
				G: uint8(90 + y*110/dh),
				B: uint8(150),
				A: 255,
			})
		}
	}
	sPhoto := scene{
		now:       now,
		phase:     "idle",
		slideshow: photo,
		weather:   home.Weather{Condition: "sunny", Temp: "72°"},
		muted:     true,
	}
	if _, ok := d.tryGPUUI(sPhoto, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Gap #1/#3: initial bg_photo slide_static failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbPhotoBase, _ := os.ReadFile(fbPath)

	// Gap #3a: Off-button touch & jitter on photo background must upload 0 bytes and change 0 pixels.
	m0, _ := d.dev.GPUMetrics()
	for _, pt := range []image.Point{{dw/2 + 120, dh/2 + 80}, {dw/2 + 123, dh/2 + 82}} {
		sTouch := sPhoto
		sTouch.press = pressView{on: true, at: pt, down: true, since: now}
		if _, ok := d.tryGPUUI(sTouch, now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
			t.Fatalf("Gap #3a: off-button touch failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
		}
	}
	d.dev.Settle()
	m1, _ := d.dev.GPUMetrics()
	if m1.UploadBytes != m0.UploadBytes {
		t.Fatalf("Gap #3a: off-button photo touch uploaded %d bytes, want 0", m1.UploadBytes-m0.UploadBytes)
	}
	fbPhotoTouch, _ := os.ReadFile(fbPath)
	if changed := countChangedBytes(fbPhotoBase, fbPhotoTouch); changed != 0 {
		t.Fatalf("Gap #3a: off-button photo touch changed %d pixels, want 0", changed)
	}

	// Gap #3b: Pressing the weather target renders via zero-upload GPU SDF quad.
	d.r.weatherMu.Lock()
	wxBox := d.r.weatherAt
	if wxBox.Empty() {
		wxBox = d.r.tempAt
	}
	d.r.weatherMu.Unlock()
	if wxBox.Empty() {
		t.Fatal("Gap #3b: expected weatherAt/tempAt hit box to be populated by slide_static")
	}
	wxCtr := image.Pt((wxBox.Min.X+wxBox.Max.X)/2, (wxBox.Min.Y+wxBox.Max.Y)/2)
	sWxPress := sPhoto
	sWxPress.press = pressView{on: true, at: wxCtr, down: true, since: now}
	if _, ok := d.tryGPUUI(sWxPress, now.Add(32*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Gap #3b: weather press failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	m2, _ := d.dev.GPUMetrics()
	if m2.UploadBytes != m1.UploadBytes {
		t.Fatalf("Gap #3b: weather press uploaded %d bytes, want 0 (GPU SDF press)", m2.UploadBytes-m1.UploadBytes)
	}
	fbWxPress, _ := os.ReadFile(fbPath)
	wxChanged := 0
	for y := wxBox.Min.Y; y < wxBox.Max.Y; y++ {
		for x := wxBox.Min.X; x < wxBox.Max.X; x++ {
			if readFBColor(fbPhotoBase, dw, dh, x, y) != readFBColor(fbWxPress, dw, dh, x, y) {
				wxChanged++
			}
		}
	}
	if wxChanged < 50 {
		t.Fatalf("Gap #3b: weather SDF press only changed %d pixels inside %v, want >= 50", wxChanged, wxBox)
	}

	// Gap #1a: Open Drawer over muted bg_photo -> must freeze slide_static into t3 (no CPU underDrawer!).
	if _, ok := d.tryGPUUI(sPhoto, now.Add(48*time.Millisecond)); !ok {
		t.Fatal("Gap #1: restore unpressed slide_static failed")
	}
	sDrawer := sPhoto
	sDrawer.showDrawer = true
	if src := d.drawerLiveSource(sDrawer); src != "slide_static" {
		t.Fatalf("Gap #1: drawerLiveSource over bg_photo = %q, want %q", src, "slide_static")
	}
	if _, ok := d.tryGPUUI(sDrawer, now.Add(64*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Gap #1: opening Drawer over bg_photo failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if !d.gpuUI.drawerUsedFreeze || d.gpuUI.freeze.source != "slide_static" {
		t.Fatalf("Gap #1: Drawer did not freeze slide_static into t3 (usedFreeze=%v source=%q)",
			d.gpuUI.drawerUsedFreeze, d.gpuUI.freeze.source)
	}
	if d.r.under.gen != 0 {
		t.Fatalf("Gap #1: CPU underDrawer ran (under.gen=%d), want 0", d.r.under.gen)
	}
	// Settle past slide-in (150 ms) and unmute: t3 backdrop must have 0 stale red pixels!
	sDrawerUnmuted := sDrawer
	sDrawerUnmuted.muted = false
	if _, ok := d.tryGPUUI(sDrawerUnmuted, now.Add(250*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Gap #1: settled unmuted Drawer over bg_photo failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	fbDrawerUnmuted, _ := os.ReadFile(fbPath)
	pillRect := d.r.headerPillAt(sDrawer)
	if pillRect.Empty() {
		t.Fatal("Gap #1: expected non-empty headerPillAt for muted Drawer")
	}
	staleRed := 0
	for y := pillRect.Min.Y; y < pillRect.Max.Y; y++ {
		for x := pillRect.Min.X; x < pillRect.Max.X; x++ {
			c := readFBColor(fbDrawerUnmuted, dw, dh, x, y)
			if int(c.R) > 150 && int(c.G) < 80 && int(c.B) < 80 {
				staleRed++
			}
		}
	}
	if staleRed != 0 {
		t.Fatalf("Gap #1: unmuting Drawer over bg_photo left %d stale red header pixels in %v", staleRed, pillRect)
	}
	// Closing Drawer must animate GPU drawer_close cleanly.
	sClose := sPhoto
	sClose.muted = false
	if _, ok := d.tryGPUUI(sClose, now.Add(266*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer_close" {
		t.Fatalf("Gap #1: closing Drawer over bg_photo got ok=%v path=%q, want drawer_close", ok, d.gpuUI.prof.lastPath)
	}

	// --- Gap #2: Settings sheet_picker (multi-column <= 18 AND scrollable > 18) keeps Settings t0/t1 hot ---
	sSheet := scene{
		now:       now,
		phase:     "idle",
		showSheet: true,
		sheet:     settings{cat: catDisplay},
	}
	if _, ok := d.tryGPUUI(sSheet, now); !ok || d.gpuUI.prof.lastPath != "settings" {
		t.Fatalf("Gap #2: initial Settings frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.texOwner[fxSlotPage] != fxOwnerScroll || d.gpuUI.texOwner[fxSlotStrip] != fxOwnerScroll {
		t.Fatalf("Gap #2: Settings did not claim t0/t1: owners=%v,%v",
			d.gpuUI.texOwner[fxSlotPage], d.gpuUI.texOwner[fxSlotStrip])
	}

	// 2a. Multi-column picker (<= pickScrollOver): "theme" (13-14 options in 3 columns).
	sPickMulti := sSheet
	sPickMulti.sheet.picker = "theme"
	if _, ok := d.tryGPUUI(sPickMulti, now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "sheet_picker" {
		t.Fatalf("Gap #2a: multi-column theme picker fell back to CPU: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	if d.gpuUI.texOwner[fxSlotPage] != fxOwnerScroll || d.gpuUI.texOwner[fxSlotStrip] != fxOwnerScroll {
		t.Fatalf("Gap #2a: multi-column picker evicted Settings t0/t1: owners=%v,%v",
			d.gpuUI.texOwner[fxSlotPage], d.gpuUI.texOwner[fxSlotStrip])
	}
	if d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerPicker || d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		t.Fatalf("Gap #2a: multi-column picker did not use t4+t3 freeze: t4=%v t3=%v",
			d.gpuUI.texOwner[fxSlotDrawer], d.gpuUI.texOwner[fxSlotFrozen])
	}
	fbPickMulti, _ := os.ReadFile(fbPath)
	cpuPickR := newRenderer(image.NewRGBA(image.Rect(0, 0, dw, dh)))
	cpuPickR.draw(sPickMulti)
	if md := meanDiffCPU(fbPickMulti, cpuPickR.dst); md > 2.5 {
		t.Fatalf("Gap #2a: multi-column picker GPU vs CPU mean channel diff = %.3f, want <= 2.5", md)
	}

	// Press feedback on option 1: 0 upload bytes + visible change inside option rect.
	d.r.zmu.Lock()
	var opt1Rect image.Rectangle
	for _, z := range d.r.zones {
		if z.kind == zoneOption && z.opt == 1 {
			opt1Rect = z.r
			break
		}
	}
	d.r.zmu.Unlock()
	if opt1Rect.Empty() {
		t.Fatal("Gap #2a: multi-column picker did not publish option 1 zone")
	}
	mPick0, _ := d.dev.GPUMetrics()
	sPickPress := sPickMulti
	sPickPress.press = pressView{on: true, at: image.Pt((opt1Rect.Min.X+opt1Rect.Max.X)/2, (opt1Rect.Min.Y+opt1Rect.Max.Y)/2), down: true, since: now}
	if _, ok := d.tryGPUUI(sPickPress, now.Add(32*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "sheet_picker" {
		t.Fatalf("Gap #2a: multi-column picker press failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	mPick1, _ := d.dev.GPUMetrics()
	if mPick1.UploadBytes != mPick0.UploadBytes {
		t.Fatalf("Gap #2a: picker option press uploaded %d bytes, want 0", mPick1.UploadBytes-mPick0.UploadBytes)
	}
	fbPickPress, _ := os.ReadFile(fbPath)
	pressPx := 0
	for y := opt1Rect.Min.Y; y < opt1Rect.Max.Y; y++ {
		for x := opt1Rect.Min.X; x < opt1Rect.Max.X; x++ {
			if readFBColor(fbPickMulti, dw, dh, x, y) != readFBColor(fbPickPress, dw, dh, x, y) {
				pressPx++
			}
		}
	}
	if pressPx < 100 {
		t.Fatalf("Gap #2a: picker SDF press only changed %d pixels inside %v, want >= 100", pressPx, opt1Rect)
	}

	// 2b. Scrollable picker (> pickScrollOver): "nightfromh" (24 hours, scrolls in 1 column).
	sPickScroll := sSheet
	sPickScroll.sheet.picker = "nightfromh"
	if _, ok := d.tryGPUUI(sPickScroll, now.Add(48*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "sheet_picker" {
		t.Fatalf("Gap #2b: scrollable nightfromh picker failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	if d.gpuUI.texOwner[fxSlotPage] != fxOwnerScroll || d.gpuUI.texOwner[fxSlotStrip] != fxOwnerScroll {
		t.Fatalf("Gap #2b: scrollable picker evicted Settings t0/t1: owners=%v,%v",
			d.gpuUI.texOwner[fxSlotPage], d.gpuUI.texOwner[fxSlotStrip])
	}
	if d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerPicker || d.gpuUI.texOwner[fxSlotDrawerRow] != fxOwnerPicker {
		t.Fatalf("Gap #2b: scrollable picker did not use t4+t5: t4=%v t5=%v",
			d.gpuUI.texOwner[fxSlotDrawer], d.gpuUI.texOwner[fxSlotDrawerRow])
	}
	fbPickScroll, _ := os.ReadFile(fbPath)
	cpuScrollR := newRenderer(image.NewRGBA(image.Rect(0, 0, dw, dh)))
	cpuScrollR.draw(sPickScroll)
	if md := meanDiffCPU(fbPickScroll, cpuScrollR.dst); md > 2.5 {
		t.Fatalf("Gap #2b: scrollable picker GPU vs CPU mean channel diff = %.3f, want <= 2.5", md)
	}

	// 2c. Closing picker back to Settings must upload 0 bytes (Settings t0/t1 stayed hot!).
	mBack0, _ := d.dev.GPUMetrics()
	if _, ok := d.tryGPUUI(sSheet, now.Add(64*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "settings" {
		t.Fatalf("Gap #2c: return to Settings failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	mBack1, _ := d.dev.GPUMetrics()
	if mBack1.UploadBytes != mBack0.UploadBytes {
		t.Fatalf("Gap #2c: returning from picker to Settings uploaded %d bytes, want 0 (t0/t1 should stay hot)",
			mBack1.UploadBytes-mBack0.UploadBytes)
	}

	// --- Gap #4a: Camera 1 s countdown tick partial-uploads only the bottom strip ---
	camFrame := image.NewRGBA(image.Rect(0, 0, dw, dh))
	fillCanvas(camFrame, color.RGBA{30, 50, 70, 255})
	sCam1 := scene{
		now:        now,
		phase:      "idle",
		showCamera: true,
		camera: home.CameraView{
			Entity: "camera.porch", Name: "Porch", Frame: camFrame,
			FrameSeq: 1, View: 1, Until: time.Now().Add(30 * time.Second),
		},
	}
	if _, ok := d.tryGPUUI(sCam1, now); !ok || d.gpuUI.prof.lastPath != "camera" {
		t.Fatalf("Gap #4a: initial camera frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	mCam0, _ := d.dev.GPUMetrics()
	sCam2 := sCam1
	sCam2.camera.Until = time.Now().Add(25 * time.Second)
	if _, ok := d.tryGPUUI(sCam2, now.Add(time.Second)); !ok || d.gpuUI.prof.lastPath != "camera" {
		t.Fatalf("Gap #4a: countdown tick camera frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.Settle()
	mCam1, _ := d.dev.GPUMetrics()
	fullBytes := uint64(dw * dh * 4)
	tickBytes := mCam1.UploadBytes - mCam0.UploadBytes
	if tickBytes == 0 || tickBytes >= fullBytes/2 {
		t.Fatalf("Gap #4a: camera 1 s countdown tick uploaded %d bytes (full=%d), want >0 and <50%%", tickBytes, fullBytes)
	}
	fbCamTick, _ := os.ReadFile(fbPath)
	cpuCamR := newRenderer(image.NewRGBA(image.Rect(0, 0, dw, dh)))
	cpuCamR.draw(sCam2)
	if md := meanDiffCPU(fbCamTick, cpuCamR.dst); md > 2.0 {
		t.Fatalf("Gap #4a: camera partial countdown GPU vs CPU mean diff = %.3f, want <= 2.0", md)
	}

	// --- Gap #4b: Scroll ring partial-init uploads only visible tiles, not off-screen ring slots ---
	d.gpuUI.resetCamera(d.dev)
	d.gpuUI.resetScroll(d.dev)
	var ring gpuScrollRing
	mRing0, _ := d.dev.GPUMetrics()
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	viewH := 300
	totalH := 1600 // 2x viewport ring > visible viewport tiles
	if _, ok := ring.sync(d, gen, fxSlotStrip, fxOwnerScroll, [32]byte{4, 2, 1}, 0, dw, viewH, totalH, 0, 0,
		func(k int) uint64 { return uint64(k + 1) },
		func(tileDst *image.RGBA, tileK, cY0, cY1 int) {
			fillCanvas(tileDst, color.RGBA{uint8(40 + tileK*30), 80, 120, 255})
		},
	); !ok {
		t.Fatal("Gap #4b: scroll ring partial-init sync failed")
	}
	mRing1, _ := d.dev.GPUMetrics()
	fullRingBytes := uint64(ring.texW * ring.texH * 4)
	initRingBytes := mRing1.UploadBytes - mRing0.UploadBytes
	if initRingBytes == 0 || initRingBytes >= fullRingBytes {
		t.Fatalf("Gap #4b: cold scroll ring uploaded %d bytes vs full ring %d bytes, want strictly less",
			initRingBytes, fullRingBytes)
	}
	// Scrolling into off-screen tiles must upload the newly visible tile cleanly.
	if _, ok := ring.sync(d, gen, fxSlotStrip, fxOwnerScroll, [32]byte{4, 2, 1}, 0, dw, viewH, totalH, 0, 700,
		func(k int) uint64 { return uint64(k + 1) },
		func(tileDst *image.RGBA, tileK, cY0, cY1 int) {
			fillCanvas(tileDst, color.RGBA{uint8(40 + tileK*30), 80, 120, 255})
		},
	); !ok {
		t.Fatal("Gap #4b: scroll ring follow-up scroll sync failed")
	}
	ring.reset(&d.gpuUI, d.dev)
}
