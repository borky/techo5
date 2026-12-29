//go:build !dot && !spot

package display

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/lib/locale"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
)

// Rich, capability-driven More-Info popup card for ALL Local Dashboard entity types:
// lights (brightness, Kelvin color temp, rainbow hue spectrum + swatches, WLED presets & effects),
// climate (single or dual-setpoint steppers, HVAC/preset/fan modes), covers (capability-gated
// open/stop/close + position & tilt sliders), fans, media players, locks, switches/triggers,
// sensors with history sparklines, and weather with forecast.

const (
	boardPopupOpenDur  = 180 * time.Millisecond
	boardPopupCloseDur = 140 * time.Millisecond
	boardPopupOptTTL   = 1800 * time.Millisecond
)

type popupZoneKind int

const (
	popupZoneClose popupZoneKind = iota + 1
	popupZonePower
	popupZoneSliderBri
	popupZoneSliderCT
	popupZoneSliderHue
	popupZoneSliderPos
	popupZoneSliderTilt
	popupZoneSliderFan
	popupZoneSliderVol
	popupZoneSwatch
	popupZonePreset
	popupZoneEffect
	popupZoneService
	popupZoneClimateStep
)

type popupZone struct {
	r       image.Rectangle
	kind    popupZoneKind
	minV    float64
	maxV    float64
	strVal  string
	intVal  int
	fltVal  float64
	rgbVal  [3]int
	domain  string
	service string
	data    map[string]any
}

type pendingSliderSend struct {
	entity  string
	domain  string
	service string
	data    map[string]any
}

type boardPopupState struct {
	mu       sync.Mutex
	open     bool
	closing  bool
	boardID  string
	entity   string
	name     string
	openedAt time.Time
	closedAt time.Time
	scroll   int
	maxScr   int

	panelRect image.Rectangle
	zones     []popupZone

	// Cached dimmed dashboard backdrop so popup open/close/slider frames run in ~10ms on CPU.
	bgKey string
	bgImg *image.RGBA

	// Active finger gesture inside popup (disambiguates vertical scroll vs horizontal slider drag).
	pressActive   bool
	pressStart    image.Point
	pendingSlider *popupZone
	dragging      bool
	dragKind      popupZoneKind
	dragZone      popupZone
	dragVal       float64
	lastSendAt    time.Time
	scrolling     bool
	scrollBase    int

	// Optimistic slider & climate step targets (prevents snap-back & rapid-tap step loss).
	optSliderKind  popupZoneKind
	optSliderVal   float64
	optSliderUntil time.Time
	optTemp        float64
	optTempLow     float64
	optTempHigh    float64
	optTempUntil   time.Time
	optTempEntity  string

	// Serialized latest-wins-per-control slider dispatch queue so releasing brightness and tapping
	// color temp sends the latest value for BOTH controls without dropping either.
	sendMu     sync.Mutex
	sendActive bool
	sendMap    map[string]pendingSliderSend
	sendOrder  []string
}

var boardPopup boardPopupState

// openBoardPopup opens the rich capability-driven More-Info popup for entity.
// Alarm panels and vacuums delegate to TECHO5's full native alarm keypad / vacuum sheets.
func (d *Display) openBoardPopup(entity, name string) bool {
	if entity == "" {
		return false
	}
	if strings.HasPrefix(entity, "alarm_control_panel.") {
		return d.openAlarm(entity)
	}
	// Long-pressing a vacuum (or tapping an unavailable one) opens the capability-driven
	// More-Info vacuum popup (drawPopupVacuum), while tapping a live vacuum opens the native sheet.
	boardID := ""
	if doc, _ := boards.Get().Active(); doc != nil {
		boardID = doc.ID()
	}
	now := time.Now()
	boardPopup.mu.Lock()
	boardPopup.open = true
	boardPopup.closing = false
	boardPopup.boardID = boardID
	boardPopup.entity = entity
	boardPopup.name = name
	boardPopup.openedAt = now
	boardPopup.closedAt = time.Time{}
	boardPopup.scroll = 0
	boardPopup.maxScr = 0
	boardPopup.pressActive = false
	boardPopup.pendingSlider = nil
	boardPopup.dragging = false
	boardPopup.scrolling = false
	boardPopup.optSliderUntil = time.Time{}
	boardPopup.optTempUntil = time.Time{}
	boardPopup.bgKey = ""
	boardPopup.mu.Unlock()
	boardSoundDragPick()
	d.wake()
	return true
}

func (d *Display) closeBoardPopup() {
	boardPopup.mu.Lock()
	if !boardPopup.open || boardPopup.closing {
		boardPopup.mu.Unlock()
		return
	}
	boardPopup.closing = true
	boardPopup.closedAt = time.Now()
	boardPopup.pressActive = false
	boardPopup.pendingSlider = nil
	boardPopup.dragging = false
	boardPopup.scrolling = false
	boardPopup.mu.Unlock()
	boardSoundTap()
	d.wake()
}

// resetBoardPopup immediately clears all popup and cached backdrop state when leaving the
// dashboard, switching boards, timing out, or entering edit mode.
func resetBoardPopup() {
	boardPopup.mu.Lock()
	boardPopup.open = false
	boardPopup.closing = false
	boardPopup.boardID = ""
	boardPopup.entity = ""
	boardPopup.zones = nil
	boardPopup.pressActive = false
	boardPopup.pendingSlider = nil
	boardPopup.dragging = false
	boardPopup.scrolling = false
	boardPopup.bgKey = ""
	boardPopup.bgImg = nil
	boardPopup.mu.Unlock()
}

func boardPopupBoardID() string {
	boardPopup.mu.Lock()
	defer boardPopup.mu.Unlock()
	if !boardPopup.open {
		return ""
	}
	return boardPopup.boardID
}

func boardPopupVisible(now time.Time) bool {
	boardPopup.mu.Lock()
	defer boardPopup.mu.Unlock()
	if !boardPopup.open {
		return false
	}
	if boardPopup.closing && now.Sub(boardPopup.closedAt) >= boardPopupCloseDur {
		boardPopup.open = false
		boardPopup.closing = false
		boardPopup.zones = nil
		boardPopup.bgKey = ""
		boardPopup.bgImg = nil
		return false
	}
	return true
}

func boardPopupAnimating(now time.Time) bool {
	boardPopup.mu.Lock()
	defer boardPopup.mu.Unlock()
	if !boardPopup.open {
		return false
	}
	if boardPopup.closing {
		return now.Sub(boardPopup.closedAt) < boardPopupCloseDur
	}
	if now.Sub(boardPopup.openedAt) < boardPopupOpenDur {
		return true
	}
	return boardPopup.dragging || boardPopup.scrolling
}

func boardPopupProgress(now time.Time) (p float64, active bool) {
	boardPopup.mu.Lock()
	defer boardPopup.mu.Unlock()
	if !boardPopup.open {
		return 0, false
	}
	if boardPopup.closing {
		t := float64(now.Sub(boardPopup.closedAt)) / float64(boardPopupCloseDur)
		if t < 0 {
			t = 0
		}
		inv := 1 - t
		p = inv * inv
		if t >= 1 || p <= 0.01 {
			boardPopup.open = false
			boardPopup.closing = false
			boardPopup.zones = nil
			boardPopup.bgKey = ""
			boardPopup.bgImg = nil
			return 0, false
		}
		return p, true
	}
	t := float64(now.Sub(boardPopup.openedAt)) / float64(boardPopupOpenDur)
	if t >= 1 {
		return 1, true
	}
	if t < 0 {
		t = 0
	}
	inv := 1 - t
	p = 1 - inv*inv*inv
	if p < 0.02 {
		p = 0.02
	}
	return p, true
}

// boardPopupUseCachedBackdrop returns a cached copy of the underlying dashboard frame when the
// popup is open and the underlying board hasn't changed, avoiding 130ms full-screen redraws.
func boardPopupUseCachedBackdrop(key string, dst *image.RGBA) bool {
	boardPopup.mu.Lock()
	defer boardPopup.mu.Unlock()
	if !boardPopup.open || boardPopup.bgImg == nil || boardPopup.bgKey != key {
		return false
	}
	if boardPopup.bgImg.Rect != dst.Rect {
		return false
	}
	copy(dst.Pix, boardPopup.bgImg.Pix)
	return true
}

func boardPopupSaveBackdrop(key string, src *image.RGBA) {
	boardPopup.mu.Lock()
	defer boardPopup.mu.Unlock()
	if !boardPopup.open {
		return
	}
	if boardPopup.bgImg == nil || boardPopup.bgImg.Rect != src.Rect {
		boardPopup.bgImg = image.NewRGBA(src.Rect)
	}
	copy(boardPopup.bgImg.Pix, src.Pix)
	boardPopup.bgKey = key
}

// --- Touch Handling ---

func (d *Display) boardPopupTap(x, y int) bool {
	if !boardPopupVisible(time.Now()) {
		return false
	}
	pt := image.Pt(x, y)
	boardPopup.mu.Lock()
	panel := boardPopup.panelRect
	zones := append([]popupZone(nil), boardPopup.zones...)
	entity := boardPopup.entity
	boardPopup.mu.Unlock()

	if !pt.In(panel) {
		d.closeBoardPopup()
		return true
	}
	for i := len(zones) - 1; i >= 0; i-- {
		z := zones[i]
		if !pt.In(z.r) {
			continue
		}
		d.handlePopupZoneTap(entity, z, x)
		return true
	}
	return true
}

func (d *Display) boardPopupHold(x, y int) bool {
	if !boardPopupVisible(time.Now()) {
		return false
	}
	pt := image.Pt(x, y)
	boardPopup.mu.Lock()
	panel := boardPopup.panelRect
	zones := append([]popupZone(nil), boardPopup.zones...)
	scr := boardPopup.scroll
	boardPopup.mu.Unlock()

	if !pt.In(panel) {
		return true
	}
	var sliderZ *popupZone
	for i := len(zones) - 1; i >= 0; i-- {
		if pt.In(zones[i].r) && isPopupSlider(zones[i].kind) {
			zc := zones[i]
			sliderZ = &zc
			break
		}
	}
	// Do not immediately mutate a slider on initial touch down: wait until movement disambiguates
	// horizontal slider drag vs vertical popup scroll (or a clean tap on release).
	boardPopup.mu.Lock()
	boardPopup.pressActive = true
	boardPopup.pressStart = pt
	boardPopup.pendingSlider = sliderZ
	boardPopup.dragging = false
	boardPopup.scrolling = false
	boardPopup.scrollBase = scr
	boardPopup.mu.Unlock()
	return true
}

func (d *Display) boardPopupMove(x, y int) bool {
	if !boardPopupVisible(time.Now()) {
		return false
	}
	boardPopup.mu.Lock()
	if !boardPopup.pressActive && !boardPopup.dragging && !boardPopup.scrolling {
		boardPopup.mu.Unlock()
		return true
	}
	start := boardPopup.pressStart
	pend := boardPopup.pendingSlider
	dragging := boardPopup.dragging
	scrolling := boardPopup.scrolling
	maxScr := boardPopup.maxScr
	sBase := boardPopup.scrollBase
	entity := boardPopup.entity
	dx := x - start.X
	dy := y - start.Y

	if !dragging && !scrolling {
		if abs(dy) > 10 && abs(dy) > abs(dx) && maxScr > 0 {
			boardPopup.scrolling = true
			boardPopup.pendingSlider = nil
			scrolling = true
		} else if pend != nil && abs(dx) >= 6 && abs(dx) >= abs(dy) {
			boardPopup.dragging = true
			boardPopup.dragKind = pend.kind
			boardPopup.dragZone = *pend
			dragging = true
		}
	}
	dz := boardPopup.dragZone
	boardPopup.mu.Unlock()

	if dragging {
		v := popupSliderValAt(dz, x)
		boardPopup.mu.Lock()
		boardPopup.dragVal = v
		boardPopup.mu.Unlock()
		d.dispatchPopupSlider(entity, dz.kind, v, false)
		d.wake()
		return true
	}
	if scrolling && maxScr > 0 {
		next := min(max(sBase-dy, 0), maxScr)
		boardPopup.mu.Lock()
		boardPopup.scroll = next
		boardPopup.mu.Unlock()
		d.wake()
	}
	return true
}

func (d *Display) boardPopupRelease(x, y int) bool {
	if !boardPopupVisible(time.Now()) {
		return false
	}
	boardPopup.mu.Lock()
	pressActive := boardPopup.pressActive
	start := boardPopup.pressStart
	dragging := boardPopup.dragging
	dz := boardPopup.dragZone
	entity := boardPopup.entity
	scrolling := boardPopup.scrolling
	boardPopup.pressActive = false
	boardPopup.pendingSlider = nil
	boardPopup.dragging = false
	boardPopup.scrolling = false
	boardPopup.mu.Unlock()

	if dragging {
		v := popupSliderValAt(dz, x)
		boardPopup.mu.Lock()
		boardPopup.optSliderKind = dz.kind
		boardPopup.optSliderVal = v
		boardPopup.optSliderUntil = time.Now().Add(boardPopupOptTTL)
		boardPopup.mu.Unlock()
		if dz.kind == popupZoneSliderBri {
			boardSetOptimisticLevel(entity, clamp01(v/100.0))
		}
		d.dispatchPopupSlider(entity, dz.kind, v, true)
		boardSoundTap()
		d.wake()
		return true
	}
	if pressActive && !scrolling {
		if abs(x-start.X) <= 18 && abs(y-start.Y) <= 18 {
			d.boardPopupTap(x, y)
		}
	}
	return true
}

func isPopupSlider(k popupZoneKind) bool {
	switch k {
	case popupZoneSliderBri, popupZoneSliderCT, popupZoneSliderHue,
		popupZoneSliderPos, popupZoneSliderTilt, popupZoneSliderFan, popupZoneSliderVol:
		return true
	}
	return false
}

func popupSliderValAt(z popupZone, x int) float64 {
	if z.r.Dx() <= 0 {
		return z.minV
	}
	frac := float64(x-z.r.Min.X) / float64(z.r.Dx())
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	return z.minV + frac*(z.maxV-z.minV)
}

func (d *Display) handlePopupZoneTap(entity string, z popupZone, x int) {
	if z.kind == popupZoneClose {
		d.closeBoardPopup()
		return
	}
	if isPopupSlider(z.kind) {
		v := popupSliderValAt(z, x)
		boardPopup.mu.Lock()
		boardPopup.optSliderKind = z.kind
		boardPopup.optSliderVal = v
		boardPopup.optSliderUntil = time.Now().Add(boardPopupOptTTL)
		boardPopup.mu.Unlock()
		if z.kind == popupZoneSliderBri {
			boardSetOptimisticLevel(entity, clamp01(v/100.0))
		}
		d.dispatchPopupSlider(entity, z.kind, v, true)
		boardSoundButton()
		triggerBoardPulse(z.r, 12, color.RGBA{255, 255, 255, 255}, boardTapPulseDur)
		d.wake()
		return
	}
	boardSoundButton()
	triggerBoardPulse(z.r, 12, color.RGBA{255, 255, 255, 255}, boardTapPulseDur)
	switch z.kind {
	case popupZonePower:
		dom, _, _ := strings.Cut(entity, ".")
		if dom == "" {
			dom = "homeassistant"
		}
		d.callBoardServiceAsync(dom, "toggle", map[string]any{"entity_id": entity})
	case popupZoneSwatch:
		if z.intVal > 0 {
			d.callBoardServiceAsync("light", "turn_on", map[string]any{
				"entity_id":         entity,
				"color_temp_kelvin": z.intVal,
			})
		} else {
			d.callBoardServiceAsync("light", "turn_on", map[string]any{
				"entity_id": entity,
				"rgb_color": []int{z.rgbVal[0], z.rgbVal[1], z.rgbVal[2]},
			})
		}
	case popupZonePreset:
		data := map[string]any{"entity_id": entity}
		if z.intVal > 0 {
			data["preset_id"] = z.intVal
		}
		if z.strVal != "" {
			data["preset"] = z.strVal
		}
		d.callBoardServiceAsync("light", "turn_on", data)
	case popupZoneEffect:
		d.callBoardServiceAsync("light", "turn_on", map[string]any{
			"entity_id": entity,
			"effect":    z.strVal,
		})
	case popupZoneClimateStep:
		d.handlePopupClimateStep(entity, z)
	case popupZoneService:
		data := map[string]any{"entity_id": entity}
		for k, v := range z.data {
			data[k] = v
		}
		d.callBoardServiceAsync(z.domain, z.service, data)
	}
	d.wake()
}

func (d *Display) handlePopupClimateStep(entity string, z popupZone) {
	rec, _ := boards.Get().EntitiesStore().Get(entity)
	step, okStep := toFloatAny(rec.Attributes["target_temp_step"])
	if !okStep || step <= 0 {
		step = 0.5
	}
	minT, okMin := toFloatAny(rec.Attributes["min_temp"])
	if !okMin {
		minT = 10
	}
	maxT, okMax := toFloatAny(rec.Attributes["max_temp"])
	if !okMax {
		maxT = 30
	}
	delta := z.fltVal * step
	now := time.Now()

	boardPopup.mu.Lock()
	validOpt := boardPopup.optTempEntity == entity && now.Before(boardPopup.optTempUntil)
	switch z.strVal {
	case "low", "high":
		lo, _ := toFloatAny(rec.Attributes["target_temp_low"])
		hi, _ := toFloatAny(rec.Attributes["target_temp_high"])
		if validOpt && boardPopup.optTempLow > 0 && boardPopup.optTempHigh > 0 {
			lo, hi = boardPopup.optTempLow, boardPopup.optTempHigh
		}
		if z.strVal == "low" {
			lo = min(max(lo+delta, minT), hi-step)
		} else {
			hi = max(min(hi+delta, maxT), lo+step)
		}
		boardPopup.optTempEntity = entity
		boardPopup.optTempLow = lo
		boardPopup.optTempHigh = hi
		boardPopup.optTempUntil = now.Add(boardPopupOptTTL)
		boardPopup.mu.Unlock()
		d.enqueueSliderSend(entity+"|climate_dual", entity, "climate", "set_temperature", map[string]any{
			"entity_id":        entity,
			"target_temp_low":  lo,
			"target_temp_high": hi,
		})
	default:
		cur, _ := toFloatAny(rec.Attributes["temperature"])
		if validOpt && boardPopup.optTemp > 0 {
			cur = boardPopup.optTemp
		}
		next := min(max(cur+delta, minT), maxT)
		boardPopup.optTempEntity = entity
		boardPopup.optTemp = next
		boardPopup.optTempUntil = now.Add(boardPopupOptTTL)
		boardPopup.mu.Unlock()
		d.enqueueSliderSend(entity+"|climate", entity, "climate", "set_temperature", map[string]any{
			"entity_id":   entity,
			"temperature": next,
		})
	}
}

func (d *Display) dispatchPopupSlider(entity string, kind popupZoneKind, val float64, final bool) {
	now := time.Now()
	boardPopup.mu.Lock()
	if !final && now.Sub(boardPopup.lastSendAt) < 120*time.Millisecond {
		boardPopup.mu.Unlock()
		return
	}
	boardPopup.lastSendAt = now
	boardPopup.mu.Unlock()

	switch kind {
	case popupZoneSliderBri:
		bri := min(max(int(math.Round(val*2.55)), 0), 255)
		if bri <= 0 {
			d.enqueueSliderSend(entity+"|bri", entity, "light", "turn_off", map[string]any{"entity_id": entity})
		} else {
			d.enqueueSliderSend(entity+"|bri", entity, "light", "turn_on", map[string]any{"entity_id": entity, "brightness": bri})
		}
	case popupZoneSliderCT:
		k := int(math.Round(val/50.0)) * 50
		d.enqueueSliderSend(entity+"|ct", entity, "light", "turn_on", map[string]any{"entity_id": entity, "color_temp_kelvin": k})
	case popupZoneSliderHue:
		// Send ONLY hs_color: Home Assistant marks hs_color and rgb_color mutually exclusive
		// (vol.Exclusive), and direct LAN drivers already convert hs_color to RGB.
		hue := math.Mod(val, 360)
		if hue < 0 {
			hue += 360
		}
		d.enqueueSliderSend(entity+"|hue", entity, "light", "turn_on", map[string]any{
			"entity_id": entity,
			"hs_color":  []float64{math.Round(hue), 100},
		})
	case popupZoneSliderPos:
		pos := min(max(int(math.Round(val)), 0), 100)
		d.enqueueSliderSend(entity+"|pos", entity, "cover", "set_cover_position", map[string]any{"entity_id": entity, "position": pos})
	case popupZoneSliderTilt:
		pos := min(max(int(math.Round(val)), 0), 100)
		d.enqueueSliderSend(entity+"|tilt", entity, "cover", "set_cover_tilt_position", map[string]any{"entity_id": entity, "tilt_position": pos})
	case popupZoneSliderFan:
		pct := min(max(int(math.Round(val)), 0), 100)
		if pct <= 0 {
			d.enqueueSliderSend(entity+"|fan", entity, "fan", "turn_off", map[string]any{"entity_id": entity})
		} else {
			d.enqueueSliderSend(entity+"|fan", entity, "fan", "set_percentage", map[string]any{"entity_id": entity, "percentage": pct})
		}
	case popupZoneSliderVol:
		vol := math.Round(min(max(val, 0), 1)*100) / 100
		d.enqueueSliderSend(entity+"|vol", entity, "media_player", "volume_set", map[string]any{"entity_id": entity, "volume_level": vol})
	}
}

// enqueueSliderSend serializes slider & stepper calls latest-wins per control slot (entity|control)
// so fast drags on one control coalesce cleanly without dropping edits to another control.
func (d *Display) enqueueSliderSend(slotKey, entity, domain, service string, data map[string]any) {
	boardPopup.sendMu.Lock()
	if boardPopup.sendMap == nil {
		boardPopup.sendMap = make(map[string]pendingSliderSend, 4)
	}
	if _, exists := boardPopup.sendMap[slotKey]; exists {
		// Move re-queued control to the tail so chronological ordering is preserved (e.g. color_temp
		// queued before brightness=0/turn_off still sends turn_off last).
		for i, k := range boardPopup.sendOrder {
			if k == slotKey {
				boardPopup.sendOrder = append(boardPopup.sendOrder[:i], boardPopup.sendOrder[i+1:]...)
				break
			}
		}
	}
	boardPopup.sendOrder = append(boardPopup.sendOrder, slotKey)
	boardPopup.sendMap[slotKey] = pendingSliderSend{entity: entity, domain: domain, service: service, data: data}
	if boardPopup.sendActive {
		boardPopup.sendMu.Unlock()
		return
	}
	boardPopup.sendActive = true
	boardPopup.sendMu.Unlock()

	safe.Go("board popup slider send", func() {
		for {
			boardPopup.sendMu.Lock()
			if len(boardPopup.sendOrder) == 0 {
				boardPopup.sendActive = false
				boardPopup.sendMu.Unlock()
				return
			}
			key := boardPopup.sendOrder[0]
			boardPopup.sendOrder = boardPopup.sendOrder[1:]
			job := boardPopup.sendMap[key]
			delete(boardPopup.sendMap, key)
			boardPopup.sendMu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := boards.Get().CallService(ctx, job.domain, job.service, job.data); err != nil {
				slog.Warn("board popup slider service failed", "entity", job.entity, "service", job.domain+"."+job.service, "err", err)
			}
			cancel()
		}
	})
}

func (d *Display) callBoardServiceAsync(domain, service string, data map[string]any) {
	safe.Go("board popup service", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := boards.Get().CallService(ctx, domain, service, data); err != nil {
			slog.Warn("board popup service failed", "service", domain+"."+service, "err", err)
		}
	})
}

// --- Rendering ---

// popupSliderSpec captures a slider's settled layout in panel coordinates so GPU Set 2
// (fxProgQuadSDF) and Set 1 (gpuGlyphAtlas) can animate fills, knobs, and live numeric values
// at 60 fps with zero CPU t4 repaints.
type popupSliderSpec struct {
	kind       popupZoneKind
	barR       image.Rectangle
	frac       float64
	fillCol    color.RGBA
	isGradient bool
	valRightX  int
	valBaseY   int
	valUnit    string // "%", "K", or ""
	minV, maxV float64
}

type boardPopupLayoutInfo struct {
	entity     string
	name       string
	dom        string
	rec        boards.EntityRecord
	accent     color.RGBA
	panel      image.Rectangle // settled panel rect (slideY=0)
	slideY     int
	p          float64
	dimA       float64
	popTh      boardTheme
	rad        float64
	pad        int
	hdrH       int
	divGap     int
	bodyH      int
	scr        int
	maxScr     int
	dragging   bool
	dragKind   popupZoneKind
	dragVal    float64
	optActive  bool
	optKind    popupZoneKind
	optVal     float64
	optUntil   time.Time
	optTempKey string
}

func (r *paint) computeBoardPopupLayout(area image.Rectangle, th boardTheme, m boardMetrics, opts boardRenderOpts) (boardPopupLayoutInfo, bool) {
	var info boardPopupLayoutInfo
	if opts.EditMode {
		return info, false
	}
	p, active := boardPopupProgress(opts.Now)
	if !active || p <= 0.01 {
		return info, false
	}
	boardPopup.mu.Lock()
	info.entity = boardPopup.entity
	fallbackName := boardPopup.name
	info.scr = boardPopup.scroll
	info.dragging = boardPopup.dragging
	info.dragKind = boardPopup.dragKind
	info.dragVal = boardPopup.dragVal
	info.optKind = boardPopup.optSliderKind
	info.optVal = boardPopup.optSliderVal
	info.optUntil = boardPopup.optSliderUntil
	info.optActive = opts.Now.Before(boardPopup.optSliderUntil)
	if boardPopup.optTempEntity == info.entity && opts.Now.Before(boardPopup.optTempUntil) {
		info.optTempKey = fmt.Sprintf("%.2f/%.2f/%.2f", boardPopup.optTemp, boardPopup.optTempLow, boardPopup.optTempHigh)
	}
	boardPopup.mu.Unlock()

	rec, hasRec := opts.States[info.entity]
	if !hasRec {
		rec, hasRec = boards.Get().EntitiesStore().Get(info.entity)
	}
	info.rec = rec
	info.dom, _, _ = strings.Cut(info.entity, ".")
	info.name = fallbackName
	if fn, _ := rec.Attributes["friendly_name"].(string); fn != "" {
		info.name = fn
	}
	if info.name == "" {
		info.name = boardEntityName(nil, info.entity, opts.States)
	}
	info.p = p
	info.dimA = 0.56 * p
	if !th.Dark {
		info.dimA = 0.34 * p
	}
	pw := min(area.Dx()-m.sc(36), max(m.sc(440), area.Dx()*62/100))
	if area.Dx() < m.sc(540) {
		pw = area.Dx() - m.sc(24)
	}
	maxPH := area.Dy() - m.sc(32)
	info.slideY = int(math.Round((1.0 - p) * float64(m.sc(28))))
	info.pad = m.sc(18)
	info.hdrH = m.sc(64)
	info.divGap = m.sc(14)
	innerW := pw - info.pad*2

	info.accent = boardDomainColor(info.entity, "", th)
	if rgbAny, ok := rec.Attributes["rgb_color"].([]any); ok && len(rgbAny) == 3 {
		rv, _ := toFloatAny(rgbAny[0])
		gv, _ := toFloatAny(rgbAny[1])
		bv, _ := toFloatAny(rgbAny[2])
		info.accent = color.RGBA{uint8(min(max(rv, 0), 255)), uint8(min(max(gv, 0), 255)), uint8(min(max(bv, 0), 255)), 255}
	}

	measureClip := image.Rect(0, 0, innerW, 4096)
	bodyH := r.drawPopupDomainContent(info.dom, info.entity, rec, info.accent, measureClip, 0, th, m, opts, false, 0, 0, false, 0, 0, nil, true)
	if bodyH < m.sc(60) {
		bodyH = m.sc(60)
	}
	info.bodyH = bodyH
	ph := min(maxPH, info.hdrH+info.divGap+bodyH+info.pad*2)
	px := area.Min.X + (area.Dx()-pw)/2
	py := area.Min.Y + (area.Dy()-ph)/2
	info.panel = image.Rect(px, py, px+pw, py+ph)

	popTh := th
	switch {
	case th.SkinID == "techo5" || th.SkinID == "techo5-glass":
		// Derive popup modal fill strictly from CardFill/CardFillBot (never BgTop/BgBottom) so an
		// opposing-polarity custom wallpaper color cannot wash out popup readability.
		if th.Dark {
			popTh.CardFill = lerp(th.CardFill, color.RGBA{0, 0, 0, 255}, 0.14)
			popTh.CardFillBot = lerp(th.CardFillBot, color.RGBA{0, 0, 0, 255}, 0.24)
		} else {
			popTh.CardFill = lerp(th.CardFill, color.RGBA{255, 255, 255, 255}, 0.40)
			popTh.CardFillBot = lerp(th.CardFillBot, color.RGBA{255, 255, 255, 255}, 0.20)
		}
	case th.Dark:
		popTh.CardFill = color.RGBA{22, 27, 40, 255}
		popTh.CardFillBot = color.RGBA{16, 20, 32, 255}
	default:
		popTh.CardFill = color.RGBA{248, 250, 255, 255}
		popTh.CardFillBot = color.RGBA{238, 242, 252, 255}
	}
	popTh.ShadowAlpha = max(th.ShadowAlpha, 0.34)
	info.popTh = popTh
	info.rad = float64(m.sc(22))
	bodyHVis := ph - info.pad*2 - info.hdrH - info.divGap
	info.maxScr = max(0, bodyH-bodyHVis)
	if info.scr > info.maxScr {
		info.scr = info.maxScr
	}
	return info, true
}

func (r *paint) drawBoardPopup(area image.Rectangle, blurred *image.RGBA, th boardTheme, m boardMetrics, opts boardRenderOpts) {
	info, ok := r.computeBoardPopupLayout(area, th, m, opts)
	if !ok {
		return
	}
	// Backdrop dim smoothly fades with p.
	r.roundBlend(area, 0, color.RGBA{0, 0, 0, 255}, info.dimA)
	panel := info.panel.Add(image.Pt(0, info.slideY))
	// Frosted glass card surface + crisp rim.
	r.drawBoardSurface(panel, info.rad, blurred, info.popTh, color.RGBA{}, false, 0.94*info.p)
	zones := r.drawBoardPopupForeground(panel, info, th, m, opts)
	boardPopupPublishState(panel, zones, info.maxScr, info.scr)
}

func boardPopupPublishState(panel image.Rectangle, zones []popupZone, maxScr, scr int) {
	boardPopup.mu.Lock()
	boardPopup.panelRect = panel
	boardPopup.zones = zones
	boardPopup.maxScr = maxScr
	boardPopup.scroll = scr
	boardPopup.mu.Unlock()
}

// drawBoardPopupForeground paints ONLY the transparent popup controls/text/icons/scrollbar inside
// panel (shared identically between CPU drawBoardPopup and GPU t4 popup cache).
func (r *paint) drawBoardPopupForeground(panel image.Rectangle, info boardPopupLayoutInfo, th boardTheme, m boardMetrics, opts boardRenderOpts) []popupZone {
	pad := info.pad
	hdrH := info.hdrH
	divGap := info.divGap
	entity := info.entity
	name := info.name
	dom := info.dom
	rec := info.rec
	accent := info.accent
	scr := info.scr
	maxScr := info.maxScr
	bodyH := info.bodyH
	dragging := info.dragging
	dragKind := info.dragKind
	dragVal := info.dragVal
	optActive := info.optActive
	optKind := info.optKind
	optVal := info.optVal

	var zones []popupZone

	// --- Header ---
	hdrR := image.Rect(panel.Min.X+pad, panel.Min.Y+pad, panel.Max.X-pad, panel.Min.Y+pad+hdrH)
	closeSz := max(m.touchMin(), m.sc(42))
	closeR := image.Rect(hdrR.Max.X-closeSz, hdrR.Min.Y+(hdrH-closeSz)/2, hdrR.Max.X, hdrR.Min.Y+(hdrH+closeSz)/2)
	r.roundBlend(closeR, float64(closeSz/2), th.Text, 0.10)
	r.boardIconInPx(opts, "close", closeR, m.sc(22), th.Text)
	zones = append(zones, popupZone{r: closeR, kind: popupZoneClose})

	rightLimit := closeR.Min.X - m.sc(10)
	isOn := strings.EqualFold(rec.State, "on")

	// Power toggle pill in header for toggleable domains.
	if dom == "light" || dom == "switch" || dom == "fan" || dom == "input_boolean" {
		pwrW := m.sc(74)
		pwrH := max(m.touchMin(), m.sc(40))
		pwrR := image.Rect(rightLimit-pwrW, hdrR.Min.Y+(hdrH-pwrH)/2, rightLimit, hdrR.Min.Y+(hdrH+pwrH)/2)
		if isOn {
			r.roundBlend(pwrR, float64(pwrH/2), accent, 0.28)
			r.roundStroke(pwrR, float64(pwrH/2), 1.5, accent)
			r.boardIconInPx(opts, "power", pwrR, m.sc(22), boardReadableIconColor(accent, th))
		} else {
			r.roundBlend(pwrR, float64(pwrH/2), th.Text, 0.08)
			r.boardIconInPx(opts, "power", pwrR, m.sc(22), th.Sub)
		}
		zones = append(zones, popupZone{r: pwrR, kind: popupZonePower})
		rightLimit = pwrR.Min.X - m.sc(10)
	}

	// Domain icon badge + Title + Live status subtitle.
	icSz := m.sc(44)
	icR := image.Rect(hdrR.Min.X, hdrR.Min.Y+(hdrH-icSz)/2, hdrR.Min.X+icSz, hdrR.Min.Y+(hdrH+icSz)/2)
	if isOn || dom == "climate" || dom == "weather" {
		r.roundBlend(icR, float64(icSz/2), accent, 0.20)
		r.boardIconInPx(opts, trimMDI(boardEntityIcon(nil, entity, opts.States)), icR, m.sc(24), boardReadableIconColor(accent, th))
	} else {
		r.roundBlend(icR, float64(icSz/2), th.Text, 0.08)
		r.boardIconInPx(opts, trimMDI(boardEntityIcon(nil, entity, opts.States)), icR, m.sc(24), th.Sub)
	}

	titleX := icR.Max.X + m.sc(12)
	titleW := max(m.sc(80), rightLimit-titleX)
	titleFace := r.boardTextFace(opts, true, m.fontPx(20))
	subFace := r.boardTextFace(opts, false, m.fontPx(14))
	if titleFace != nil {
		r.text(titleFace, r.fit(titleFace, name, titleW), titleX, textBaselineCenter(titleFace, hdrR.Min.Y+m.sc(4), hdrR.Min.Y+m.sc(34)), th.Text)
	}
	subTxt := boardEntityStateText(entity, opts.States)
	if dp, _ := rec.Attributes["direct_protocol"].(string); dp != "" {
		subTxt = fmt.Sprintf("%s · %s", strings.ToUpper(dp), subTxt)
	}
	if subFace != nil {
		r.text(subFace, r.fit(subFace, subTxt, titleW), titleX, textBaselineCenter(subFace, hdrR.Min.Y+m.sc(34), hdrR.Max.Y-m.sc(4)), th.Sub)
	}

	// Subtle divider line below header.
	divY := hdrR.Max.Y + m.sc(4)
	r.roundBlend(image.Rect(panel.Min.X+pad, divY, panel.Max.X-pad, divY+1), 0, th.Text, 0.12)

	// Scrollable content viewport inside popup.
	bodyClip := image.Rect(panel.Min.X+pad, hdrR.Max.Y+divGap, panel.Max.X-pad, panel.Max.Y-pad)
	maxScr = max(0, bodyH-bodyClip.Dy())
	if scr > maxScr {
		scr = maxScr
	}

	savedDst := r.dst
	clipSub := bodyClip.Intersect(savedDst.Rect)
	if !clipSub.Empty() {
		r.dst = savedDst.SubImage(clipSub).(*image.RGBA)
		r.drawPopupDomainContent(dom, entity, rec, accent, bodyClip, bodyClip.Min.Y-scr, th, m, opts, dragging, dragKind, dragVal, optActive, optKind, optVal, &zones, false)
		r.dst = savedDst
	}

	// Subtle scrollbar indicator when popup content exceeds the screen height (e.g., Show 5 480px).
	if maxScr > 0 && bodyClip.Dy() > m.sc(32) {
		trackH := bodyClip.Dy()
		thumbH := max(m.sc(24), trackH*trackH/max(1, bodyH))
		thumbY := bodyClip.Min.Y + int(math.Round(float64(scr)/float64(maxScr)*float64(trackH-thumbH)))
		sbR := image.Rect(panel.Max.X-m.sc(7), thumbY, panel.Max.X-m.sc(3), thumbY+thumbH)
		r.roundBlend(sbR, float64(m.sc(2)), th.Text, 0.28)
	}

	// Clip body zones to bodyClip so scrolled-off controls never intercept taps.
	var finalZones []popupZone
	for _, z := range zones {
		if z.kind == popupZoneClose || z.kind == popupZonePower {
			finalZones = append(finalZones, z)
			continue
		}
		cr := z.r.Intersect(bodyClip)
		if !cr.Empty() {
			z.r = cr
			finalZones = append(finalZones, z)
		}
	}

	return finalZones
}

func (r *paint) drawPopupDomainContent(dom, entity string, rec boards.EntityRecord, accent color.RGBA, clip image.Rectangle, y int, th boardTheme, m boardMetrics, opts boardRenderOpts, dragging bool, dragKind popupZoneKind, dragVal float64, optActive bool, optKind popupZoneKind, optVal float64, zones *[]popupZone, dryRun bool) int {
	startY := y
	var endY int
	switch dom {
	case "light":
		endY = r.drawPopupLight(clip, y, entity, rec, accent, th, m, opts, dragging, dragKind, dragVal, optActive, optKind, optVal, zones, dryRun)
	case "climate":
		endY = r.drawPopupClimate(clip, y, entity, rec, th, m, opts, zones, dryRun)
	case "cover":
		endY = r.drawPopupCover(clip, y, entity, rec, th, m, opts, dragging, dragKind, dragVal, optActive, optKind, optVal, zones, dryRun)
	case "fan":
		endY = r.drawPopupFan(clip, y, entity, rec, th, m, opts, dragging, dragKind, dragVal, optActive, optKind, optVal, zones, dryRun)
	case "media_player":
		endY = r.drawPopupMedia(clip, y, entity, rec, th, m, opts, dragging, dragKind, dragVal, optActive, optKind, optVal, zones, dryRun)
	case "lock":
		endY = r.drawPopupLock(clip, y, entity, rec, th, m, opts, zones, dryRun)
	case "vacuum":
		endY = r.drawPopupVacuum(clip, y, entity, rec, th, m, opts, zones, dryRun)
	case "switch", "input_boolean", "scene", "script", "button", "input_button":
		endY = r.drawPopupSwitchOrTrigger(clip, y, dom, entity, rec, accent, th, m, opts, zones, dryRun)
	case "weather":
		endY = r.drawPopupWeather(clip, y, entity, rec, th, m, opts, dryRun)
	default:
		endY = r.drawPopupSensorGeneric(clip, y, entity, rec, th, m, opts, dryRun)
	}
	return endY - startY
}

// --- Capability Helpers ---

// lightColorModes treats supported_color_modes as authoritative when present (HA populates hs_color
// and rgb_color on white-spectrum color_temp bulbs too!). Falls back to attributes only when absent.
func lightColorModes(rec boards.EntityRecord) (hasBri, hasCT, hasColor bool, minK, maxK int) {
	minK, maxK = 2000, 6500
	if mk, ok := toFloatAny(rec.Attributes["min_color_temp_kelvin"]); ok && mk >= 1500 {
		minK = int(mk)
	}
	if mk, ok := toFloatAny(rec.Attributes["max_color_temp_kelvin"]); ok && mk > float64(minK) {
		maxK = int(mk)
	}
	if modes, ok := rec.Attributes["supported_color_modes"].([]any); ok && len(modes) > 0 {
		for _, md := range modes {
			s, _ := md.(string)
			switch strings.ToLower(s) {
			case "brightness":
				hasBri = true
			case "color_temp":
				hasBri, hasCT = true, true
			case "hs", "rgb", "rgbw", "rgbww", "xy":
				hasBri, hasColor = true, true
			}
		}
		return
	}
	if _, ok := rec.Attributes["brightness"]; ok {
		hasBri = true
	}
	if _, ok := rec.Attributes["color_temp_kelvin"]; ok {
		hasBri, hasCT = true, true
	}
	if _, ok := rec.Attributes["rgb_color"]; ok {
		hasBri, hasColor = true, true
	}
	if _, ok := rec.Attributes["hs_color"]; ok {
		hasBri, hasColor = true, true
	}
	return
}

func supportedFeatureMask(rec boards.EntityRecord) (int, bool) {
	if sf, ok := toFloatAny(rec.Attributes["supported_features"]); ok && sf >= 0 {
		return int(sf), true
	}
	return 0, false
}

func attrStringList(attrs map[string]any, key string) []string {
	raw, ok := attrs[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, it := range raw {
		if s, ok := it.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

type popupPresetItem struct {
	ID   int
	Name string
}

func lightPresetList(attrs map[string]any) []popupPresetItem {
	raw, ok := attrs["preset_list"].([]any)
	if !ok {
		return nil
	}
	var out []popupPresetItem
	for _, it := range raw {
		switch tv := it.(type) {
		case map[string]any:
			id, _ := toFloatAny(tv["id"])
			name, _ := tv["name"].(string)
			if name != "" {
				out = append(out, popupPresetItem{ID: int(id), Name: name})
			}
		case string:
			if tv != "" {
				out = append(out, popupPresetItem{Name: tv})
			}
		}
	}
	return out
}

func popupTitleWord(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "_", " "))
	if s == "" {
		return ""
	}
	runes := []rune(s)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

// --- Domain Popup Drawers (each returns exact endY for zero-clipping layout) ---

func (r *paint) drawPopupSectionLabel(clip image.Rectangle, y int, leftText, rightText string, th boardTheme, m boardMetrics, opts boardRenderOpts, dryRun bool) int {
	rowH := m.sc(22)
	if !dryRun {
		face := r.boardTextFace(opts, true, m.fontPx(14))
		valFace := r.boardTextFace(opts, false, m.fontPx(14))
		if face != nil {
			r.text(face, leftText, clip.Min.X, textBaselineCenter(face, y, y+rowH), th.Sub)
		}
		if valFace != nil && rightText != "" {
			w := r.width(valFace, rightText)
			r.text(valFace, rightText, clip.Max.X-w, textBaselineCenter(valFace, y, y+rowH), th.Text)
		}
	}
	return y + rowH + m.sc(6)
}

func (r *paint) drawPopupLight(clip image.Rectangle, y int, entity string, rec boards.EntityRecord, accent color.RGBA, th boardTheme, m boardMetrics, opts boardRenderOpts, dragging bool, dragKind popupZoneKind, dragVal float64, optActive bool, optKind popupZoneKind, optVal float64, zones *[]popupZone, dryRun bool) int {
	hasBri, hasCT, hasColor, minK, maxK := lightColorModes(rec)

	// 1. Brightness slider
	if hasBri {
		pct := 0.0
		if strings.EqualFold(rec.State, "on") {
			pct = 100
			if b, ok := toFloatAny(rec.Attributes["brightness"]); ok {
				pct = min(max(b/2.55, 0), 100)
			}
		}
		if !opts.GPUSliderLive {
			if dragging && dragKind == popupZoneSliderBri {
				pct = dragVal
			} else if optActive && optKind == popupZoneSliderBri {
				pct = optVal
			}
		}
		lblY := y
		valTxt := fmt.Sprintf("%d%%", int(math.Round(pct)))
		if opts.GPUSliderLive {
			valTxt = ""
		}
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_brightness"), valTxt, th, m, opts, dryRun)
		barH := max(m.touchMin()-m.sc(4), m.sc(38))
		barR := image.Rect(clip.Min.X, y, clip.Max.X, y+barH)
		if !dryRun {
			if opts.GPUSliderLive {
				r.drawCapsuleBar(barR, 0, accent, th)
				if opts.PopupSliders != nil {
					vf := r.boardTextFace(opts, false, m.fontPx(14))
					baseY := lblY + m.sc(16)
					if vf != nil {
						baseY = textBaselineCenter(vf, lblY, lblY+m.sc(22))
					}
					*opts.PopupSliders = append(*opts.PopupSliders, popupSliderSpec{
						kind: popupZoneSliderBri, barR: barR, frac: clamp01(pct / 100.0), fillCol: accent,
						valRightX: clip.Max.X, valBaseY: baseY, valUnit: "%", minV: 0, maxV: 100,
					})
				}
			} else {
				r.drawCapsuleBar(barR, pct/100.0, accent, th)
			}
			*zones = append(*zones, popupZone{r: barR, kind: popupZoneSliderBri, minV: 0, maxV: 100})
		}
		y += barH + m.sc(14)
	}

	// 2. Color Temperature slider (warm <-> cool Kelvin gradient)
	if hasCT {
		curK := float64(minK+maxK) / 2
		if k, ok := toFloatAny(rec.Attributes["color_temp_kelvin"]); ok && k > 0 {
			curK = k
		}
		if !opts.GPUSliderLive {
			if dragging && dragKind == popupZoneSliderCT {
				curK = dragVal
			} else if optActive && optKind == popupZoneSliderCT {
				curK = optVal
			}
		}
		lblY := y
		valTxt := fmt.Sprintf("%dK", int(math.Round(curK)))
		if opts.GPUSliderLive {
			valTxt = ""
		}
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_color_temp"), valTxt, th, m, opts, dryRun)
		barH := max(m.touchMin()-m.sc(4), m.sc(38))
		barR := image.Rect(clip.Min.X, y, clip.Max.X, y+barH)
		if !dryRun {
			fracCT := clamp01((curK - float64(minK)) / max(1, float64(maxK-minK)))
			r.drawPopupGradientBarOpt(barR, func(frac float64) color.RGBA {
				return kelvinRGBA(float64(minK) + frac*float64(maxK-minK))
			}, fracCT, th, !opts.GPUSliderLive)
			if opts.GPUSliderLive && opts.PopupSliders != nil {
				vf := r.boardTextFace(opts, false, m.fontPx(14))
				baseY := lblY + m.sc(16)
				if vf != nil {
					baseY = textBaselineCenter(vf, lblY, lblY+m.sc(22))
				}
				*opts.PopupSliders = append(*opts.PopupSliders, popupSliderSpec{
					kind: popupZoneSliderCT, barR: barR, frac: fracCT, isGradient: true,
					valRightX: clip.Max.X, valBaseY: baseY, valUnit: "K", minV: float64(minK), maxV: float64(maxK),
				})
			}
			*zones = append(*zones, popupZone{r: barR, kind: popupZoneSliderCT, minV: float64(minK), maxV: float64(maxK)})
		}
		y += barH + m.sc(14)
	}

	// 3. Color spectrum bar + quick color swatches
	if hasColor {
		curHue := 36.0
		if hs, ok := rec.Attributes["hs_color"].([]any); ok && len(hs) >= 1 {
			if h, ok := toFloatAny(hs[0]); ok {
				curHue = h
			}
		}
		if !opts.GPUSliderLive {
			if dragging && dragKind == popupZoneSliderHue {
				curHue = dragVal
			} else if optActive && optKind == popupZoneSliderHue {
				curHue = optVal
			}
		}
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_color"), "", th, m, opts, dryRun)
		barH := max(m.touchMin()-m.sc(6), m.sc(36))
		barR := image.Rect(clip.Min.X, y, clip.Max.X, y+barH)
		if !dryRun {
			fracHue := clamp01(curHue / 360.0)
			r.drawPopupGradientBarOpt(barR, func(frac float64) color.RGBA {
				rv, gv, bv := hsToRGBA(frac*360.0, 100)
				return color.RGBA{rv, gv, bv, 255}
			}, fracHue, th, !opts.GPUSliderLive)
			if opts.GPUSliderLive && opts.PopupSliders != nil {
				*opts.PopupSliders = append(*opts.PopupSliders, popupSliderSpec{
					kind: popupZoneSliderHue, barR: barR, frac: fracHue, isGradient: true,
					minV: 0, maxV: 360,
				})
			}
			*zones = append(*zones, popupZone{r: barR, kind: popupZoneSliderHue, minV: 0, maxV: 360})
		}
		y += barH + m.sc(12)

		swatches := []struct {
			rgb    [3]int
			kelvin int
		}{
			{[3]int{255, 200, 130}, 2700},
			{[3]int{245, 248, 255}, 5500},
			{[3]int{255, 58, 58}, 0},
			{[3]int{255, 148, 36}, 0},
			{[3]int{255, 224, 52}, 0},
			{[3]int{52, 211, 104}, 0},
			{[3]int{38, 208, 232}, 0},
			{[3]int{64, 132, 255}, 0},
			{[3]int{186, 86, 255}, 0},
		}
		gap := m.sc(8)
		swSz := min(m.sc(42), (clip.Dx()-gap*(len(swatches)-1))/len(swatches))
		if !dryRun {
			totalW := swSz*len(swatches) + gap*(len(swatches)-1)
			sx := clip.Min.X + (clip.Dx()-totalW)/2
			strokeCol := color.RGBA{255, 255, 255, 80}
			if !th.Dark {
				strokeCol = color.RGBA{0, 0, 0, 62}
			}
			for _, sw := range swatches {
				sr := image.Rect(sx, y, sx+swSz, y+swSz)
				col := color.RGBA{uint8(sw.rgb[0]), uint8(sw.rgb[1]), uint8(sw.rgb[2]), 255}
				r.roundBlend(sr, float64(swSz/2), col, 1.0)
				r.roundStroke(sr, float64(swSz/2), 1.5, strokeCol)
				// Only pass kelvin swatch if the bulb supports color_temp; otherwise use RGB white.
				kVal := sw.kelvin
				if !hasCT {
					kVal = 0
				}
				*zones = append(*zones, popupZone{r: sr, kind: popupZoneSwatch, rgbVal: sw.rgb, intVal: kVal})
				sx += swSz + gap
			}
		}
		y += swSz + m.sc(16)
	}

	// 4. Presets (e.g. WLED /presets.json)
	if presets := lightPresetList(rec.Attributes); len(presets) > 0 {
		activeP, _ := rec.Attributes["preset"].(string)
		activePID, _ := toFloatAny(rec.Attributes["preset_id"])
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_presets"), activeP, th, m, opts, dryRun)
		lim := min(len(presets), 16)
		chips := make([]popupChip, 0, lim)
		for i := 0; i < lim; i++ {
			p := presets[i]
			act := (p.ID > 0 && p.ID == int(activePID)) || (activeP != "" && strings.EqualFold(activeP, p.Name))
			chips = append(chips, popupChip{
				label: p.Name, active: act,
				zone: popupZone{kind: popupZonePreset, intVal: p.ID, strVal: p.Name},
			})
		}
		y = r.drawPopupChipGrid(clip, y, chips, th, m, opts, zones, dryRun)
	}

	// 5. Effects (HA effect_list / WLED /json/eff)
	if effs := attrStringList(rec.Attributes, "effect_list"); len(effs) > 0 {
		activeE, _ := rec.Attributes["effect"].(string)
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_effects"), activeE, th, m, opts, dryRun)
		lim := min(len(effs), 18)
		chips := make([]popupChip, 0, lim)
		for i := 0; i < lim; i++ {
			e := effs[i]
			chips = append(chips, popupChip{
				label: e, active: activeE != "" && strings.EqualFold(activeE, e),
				zone: popupZone{kind: popupZoneEffect, strVal: e},
			})
		}
		y = r.drawPopupChipGrid(clip, y, chips, th, m, opts, zones, dryRun)
	}

	// Simple on/off fallback if the light exposes no brightness, color, CT, presets, or effects.
	if !hasBri && !hasCT && !hasColor && len(lightPresetList(rec.Attributes)) == 0 && len(attrStringList(rec.Attributes, "effect_list")) == 0 {
		y = r.drawPopupSwitchOrTrigger(clip, y, "light", entity, rec, accent, th, m, opts, zones, dryRun)
	}
	return y
}

func (r *paint) drawPopupClimate(clip image.Rectangle, y int, entity string, rec boards.EntityRecord, th boardTheme, m boardMetrics, opts boardRenderOpts, zones *[]popupZone, dryRun bool) int {
	tgt, hasTgt := toFloatAny(rec.Attributes["temperature"])
	loT, hasLo := toFloatAny(rec.Attributes["target_temp_low"])
	hiT, hasHi := toFloatAny(rec.Attributes["target_temp_high"])
	cur, hasCur := toFloatAny(rec.Attributes["current_temperature"])

	// Apply optimistic climate steps so rapid +/+ taps accumulate immediately.
	boardPopup.mu.Lock()
	if boardPopup.optTempEntity == entity && opts.Now.Before(boardPopup.optTempUntil) {
		if hasTgt && boardPopup.optTemp > 0 {
			tgt = boardPopup.optTemp
		}
		if hasLo && hasHi && boardPopup.optTempLow > 0 && boardPopup.optTempHigh > 0 {
			loT, hiT = boardPopup.optTempLow, boardPopup.optTempHigh
		}
	}
	boardPopup.mu.Unlock()

	if !hasTgt && hasLo && hasHi {
		// Dual-setpoint thermostat: Low and High stepper rows side by side!
		rowH := m.sc(66)
		gap := m.sc(12)
		halfW := (clip.Dx() - gap) / 2
		drawHalf := func(box image.Rectangle, key string, val float64) {
			if dryRun {
				return
			}
			r.roundBlend(box, float64(m.sc(14)), th.Text, 0.06)
			btnSz := max(m.touchMin()-m.sc(4), m.sc(42))
			minR := image.Rect(box.Min.X+m.sc(8), box.Min.Y+(box.Dy()-btnSz)/2, box.Min.X+m.sc(8)+btnSz, box.Min.Y+(box.Dy()+btnSz)/2)
			plsR := image.Rect(box.Max.X-m.sc(8)-btnSz, box.Min.Y+(box.Dy()-btnSz)/2, box.Max.X-m.sc(8), box.Min.Y+(box.Dy()+btnSz)/2)
			r.roundBlend(minR, float64(btnSz/2), th.Text, 0.12)
			r.boardIconInPx(opts, "minus", minR, m.sc(22), th.Text)
			r.roundBlend(plsR, float64(btnSz/2), th.Text, 0.12)
			r.boardIconInPx(opts, "plus", plsR, m.sc(22), th.Text)
			*zones = append(*zones,
				popupZone{r: minR, kind: popupZoneClimateStep, strVal: key, fltVal: -1},
				popupZone{r: plsR, kind: popupZoneClimateStep, strVal: key, fltVal: 1},
			)
			bf := r.boardTextFace(opts, true, m.fontPx(24))
			if bf != nil {
				vt := fmt.Sprintf("%.1f°", val)
				r.text(bf, vt, box.Min.X+(box.Dx()-r.width(bf, vt))/2, textBaselineCenter(bf, box.Min.Y, box.Max.Y), th.Text)
			}
		}
		drawHalf(image.Rect(clip.Min.X, y, clip.Min.X+halfW, y+rowH), "low", loT)
		drawHalf(image.Rect(clip.Min.X+halfW+gap, y, clip.Max.X, y+rowH), "high", hiT)
		y += rowH + m.sc(14)
	} else {
		rowH := m.sc(68)
		if !dryRun {
			btnSz := max(m.touchMin(), m.sc(52))
			minusR := image.Rect(clip.Min.X+m.sc(24), y+(rowH-btnSz)/2, clip.Min.X+m.sc(24)+btnSz, y+(rowH+btnSz)/2)
			plusR := image.Rect(clip.Max.X-m.sc(24)-btnSz, y+(rowH-btnSz)/2, clip.Max.X-m.sc(24), y+(rowH+btnSz)/2)
			if hasTgt {
				r.roundBlend(minusR, float64(btnSz/2), th.Text, 0.12)
				r.boardIconInPx(opts, "minus", minusR, m.sc(26), th.Text)
				r.roundBlend(plusR, float64(btnSz/2), th.Text, 0.12)
				r.boardIconInPx(opts, "plus", plusR, m.sc(26), th.Text)
				*zones = append(*zones,
					popupZone{r: minusR, kind: popupZoneClimateStep, strVal: "single", fltVal: -1},
					popupZone{r: plusR, kind: popupZoneClimateStep, strVal: "single", fltVal: 1},
				)
			}
			bigFace := r.boardTextFace(opts, true, m.fontPx(34))
			subFace := r.boardTextFace(opts, false, m.fontPx(14))
			valTxt := "—"
			if hasTgt {
				valTxt = fmt.Sprintf("%.1f°", tgt)
			} else if hasCur {
				valTxt = fmt.Sprintf("%.1f°", cur)
			}
			if bigFace != nil {
				w := r.width(bigFace, valTxt)
				r.text(bigFace, valTxt, clip.Min.X+(clip.Dx()-w)/2, textBaselineCenter(bigFace, y, y+m.sc(44)), th.Text)
			}
			if subFace != nil && hasCur {
				sub := fmt.Sprintf(tr("board_now_temp"), cur)
				w := r.width(subFace, sub)
				r.text(subFace, sub, clip.Min.X+(clip.Dx()-w)/2, textBaselineCenter(subFace, y+m.sc(44), y+rowH), th.Sub)
			}
		}
		y += rowH + m.sc(14)
	}

	if modes := attrStringList(rec.Attributes, "hvac_modes"); len(modes) > 0 {
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_mode"), boardClimateWord(screenLang(), rec.State), th, m, opts, dryRun)
		chips := make([]popupChip, 0, len(modes))
		for _, md := range modes {
			chips = append(chips, popupChip{
				label: boardClimateWord(screenLang(), md), active: strings.EqualFold(rec.State, md),
				zone: popupZone{kind: popupZoneService, domain: "climate", service: "set_hvac_mode", data: map[string]any{"hvac_mode": md}},
			})
		}
		y = r.drawPopupChipGrid(clip, y, chips, th, m, opts, zones, dryRun)
	}

	if presets := attrStringList(rec.Attributes, "preset_modes"); len(presets) > 0 {
		curP, _ := rec.Attributes["preset_mode"].(string)
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_presets"), popupTitleWord(curP), th, m, opts, dryRun)
		chips := make([]popupChip, 0, len(presets))
		for _, pr := range presets {
			chips = append(chips, popupChip{
				label: popupTitleWord(pr), active: strings.EqualFold(curP, pr),
				zone: popupZone{kind: popupZoneService, domain: "climate", service: "set_preset_mode", data: map[string]any{"preset_mode": pr}},
			})
		}
		y = r.drawPopupChipGrid(clip, y, chips, th, m, opts, zones, dryRun)
	}

	if fans := attrStringList(rec.Attributes, "fan_modes"); len(fans) > 0 {
		curF, _ := rec.Attributes["fan_mode"].(string)
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_fan_mode"), popupTitleWord(curF), th, m, opts, dryRun)
		chips := make([]popupChip, 0, len(fans))
		for _, fm := range fans {
			chips = append(chips, popupChip{
				label: popupTitleWord(fm), active: strings.EqualFold(curF, fm),
				zone: popupZone{kind: popupZoneService, domain: "climate", service: "set_fan_mode", data: map[string]any{"fan_mode": fm}},
			})
		}
		y = r.drawPopupChipGrid(clip, y, chips, th, m, opts, zones, dryRun)
	}
	return y
}

func (r *paint) drawPopupCover(clip image.Rectangle, y int, entity string, rec boards.EntityRecord, th boardTheme, m boardMetrics, opts boardRenderOpts, dragging bool, dragKind popupZoneKind, dragVal float64, optActive bool, optKind popupZoneKind, optVal float64, zones *[]popupZone, dryRun bool) int {
	sf, hasSF := supportedFeatureMask(rec)
	type coverBtn struct{ icon, label, svc string }
	var defs []coverBtn
	if !hasSF || sf&1 != 0 {
		defs = append(defs, coverBtn{"arrow-up", tr("board_cover_open"), "open_cover"})
	}
	if !hasSF || sf&8 != 0 {
		defs = append(defs, coverBtn{"stop", tr("board_cover_stop"), "stop_cover"})
	}
	if !hasSF || sf&2 != 0 {
		defs = append(defs, coverBtn{"arrow-down", tr("board_cover_close"), "close_cover"})
	}
	if len(defs) > 0 {
		btnH := max(m.touchMin(), m.sc(48))
		if !dryRun {
			gap := m.sc(10)
			bw := (clip.Dx() - gap*(len(defs)-1)) / len(defs)
			face := r.boardTextFace(opts, true, m.fontPx(15))
			for i, bd := range defs {
				br := image.Rect(clip.Min.X+i*(bw+gap), y, clip.Min.X+i*(bw+gap)+bw, y+btnH)
				r.roundBlend(br, float64(m.sc(12)), th.Text, 0.11)
				if face != nil {
					icPx := m.sc(20)
					tw := r.width(face, bd.label)
					tot := icPx + m.sc(6) + tw
					sx := br.Min.X + (br.Dx()-tot)/2
					r.boardIconInPx(opts, bd.icon, image.Rect(sx, br.Min.Y, sx+icPx, br.Max.Y), icPx, th.Text)
					r.text(face, bd.label, sx+icPx+m.sc(6), textBaselineCenter(face, br.Min.Y, br.Max.Y), th.Text)
				}
				*zones = append(*zones, popupZone{r: br, kind: popupZoneService, domain: "cover", service: bd.svc})
			}
		}
		y += btnH + m.sc(16)
	}

	pos, hasPos := toFloatAny(rec.Attributes["current_position"])
	showPos := hasPos
	if hasSF {
		showPos = sf&4 != 0
	}
	if showPos {
		if !opts.GPUSliderLive {
			if dragging && dragKind == popupZoneSliderPos {
				pos = dragVal
			} else if optActive && optKind == popupZoneSliderPos {
				pos = optVal
			}
		}
		lblY := y
		valTxt := fmt.Sprintf("%d%%", int(math.Round(pos)))
		if opts.GPUSliderLive {
			valTxt = ""
		}
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_position"), valTxt, th, m, opts, dryRun)
		barH := max(m.touchMin()-m.sc(4), m.sc(38))
		barR := image.Rect(clip.Min.X, y, clip.Max.X, y+barH)
		if !dryRun {
			if opts.GPUSliderLive {
				r.drawCapsuleBar(barR, 0, th.Accent, th)
				if opts.PopupSliders != nil {
					vf := r.boardTextFace(opts, false, m.fontPx(14))
					baseY := lblY + m.sc(16)
					if vf != nil {
						baseY = textBaselineCenter(vf, lblY, lblY+m.sc(22))
					}
					*opts.PopupSliders = append(*opts.PopupSliders, popupSliderSpec{
						kind: popupZoneSliderPos, barR: barR, frac: clamp01(pos / 100.0), fillCol: th.Accent,
						valRightX: clip.Max.X, valBaseY: baseY, valUnit: "%", minV: 0, maxV: 100,
					})
				}
			} else {
				r.drawCapsuleBar(barR, clamp01(pos/100.0), th.Accent, th)
			}
			*zones = append(*zones, popupZone{r: barR, kind: popupZoneSliderPos, minV: 0, maxV: 100})
		}
		y += barH + m.sc(14)
	}

	tilt, hasTilt := toFloatAny(rec.Attributes["current_tilt_position"])
	showTilt := hasTilt
	if hasSF {
		showTilt = sf&128 != 0
	}
	if showTilt {
		if !opts.GPUSliderLive {
			if dragging && dragKind == popupZoneSliderTilt {
				tilt = dragVal
			} else if optActive && optKind == popupZoneSliderTilt {
				tilt = optVal
			}
		}
		lblY := y
		valTxt := fmt.Sprintf("%d%%", int(math.Round(tilt)))
		if opts.GPUSliderLive {
			valTxt = ""
		}
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_tilt"), valTxt, th, m, opts, dryRun)
		barH := max(m.touchMin()-m.sc(4), m.sc(38))
		barR := image.Rect(clip.Min.X, y, clip.Max.X, y+barH)
		if !dryRun {
			if opts.GPUSliderLive {
				r.drawCapsuleBar(barR, 0, th.Accent, th)
				if opts.PopupSliders != nil {
					vf := r.boardTextFace(opts, false, m.fontPx(14))
					baseY := lblY + m.sc(16)
					if vf != nil {
						baseY = textBaselineCenter(vf, lblY, lblY+m.sc(22))
					}
					*opts.PopupSliders = append(*opts.PopupSliders, popupSliderSpec{
						kind: popupZoneSliderTilt, barR: barR, frac: clamp01(tilt / 100.0), fillCol: th.Accent,
						valRightX: clip.Max.X, valBaseY: baseY, valUnit: "%", minV: 0, maxV: 100,
					})
				}
			} else {
				r.drawCapsuleBar(barR, clamp01(tilt/100.0), th.Accent, th)
			}
			*zones = append(*zones, popupZone{r: barR, kind: popupZoneSliderTilt, minV: 0, maxV: 100})
		}
		y += barH + m.sc(14)
	}
	return y
}

func (r *paint) drawPopupFan(clip image.Rectangle, y int, entity string, rec boards.EntityRecord, th boardTheme, m boardMetrics, opts boardRenderOpts, dragging bool, dragKind popupZoneKind, dragVal float64, optActive bool, optKind popupZoneKind, optVal float64, zones *[]popupZone, dryRun bool) int {
	sf, hasSF := supportedFeatureMask(rec)
	pct, hasPct := toFloatAny(rec.Attributes["percentage"])
	showSpeed := hasPct
	if hasSF {
		showSpeed = sf&1 != 0
	}
	if showSpeed {
		if !opts.GPUSliderLive {
			if dragging && dragKind == popupZoneSliderFan {
				pct = dragVal
			} else if optActive && optKind == popupZoneSliderFan {
				pct = optVal
			}
		}
		lblY := y
		valTxt := fmt.Sprintf("%d%%", int(math.Round(pct)))
		if opts.GPUSliderLive {
			valTxt = ""
		}
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_speed"), valTxt, th, m, opts, dryRun)
		barH := max(m.touchMin()-m.sc(4), m.sc(38))
		barR := image.Rect(clip.Min.X, y, clip.Max.X, y+barH)
		fanCol := color.RGBA{45, 212, 191, 255}
		if !dryRun {
			if opts.GPUSliderLive {
				r.drawCapsuleBar(barR, 0, fanCol, th)
				if opts.PopupSliders != nil {
					vf := r.boardTextFace(opts, false, m.fontPx(14))
					baseY := lblY + m.sc(16)
					if vf != nil {
						baseY = textBaselineCenter(vf, lblY, lblY+m.sc(22))
					}
					*opts.PopupSliders = append(*opts.PopupSliders, popupSliderSpec{
						kind: popupZoneSliderFan, barR: barR, frac: clamp01(pct / 100.0), fillCol: fanCol,
						valRightX: clip.Max.X, valBaseY: baseY, valUnit: "%", minV: 0, maxV: 100,
					})
				}
			} else {
				r.drawCapsuleBar(barR, clamp01(pct/100.0), fanCol, th)
			}
			*zones = append(*zones, popupZone{r: barR, kind: popupZoneSliderFan, minV: 0, maxV: 100})
		}
		y += barH + m.sc(16)
	}

	if osc, ok := rec.Attributes["oscillating"].(bool); ok {
		chips := []popupChip{{
			label:  tr("board_popup_oscillate"),
			active: osc,
			zone:   popupZone{kind: popupZoneService, domain: "fan", service: "oscillate", data: map[string]any{"oscillating": !osc}},
		}}
		y = r.drawPopupChipGrid(clip, y, chips, th, m, opts, zones, dryRun)
	}
	if presets := attrStringList(rec.Attributes, "preset_modes"); len(presets) > 0 {
		curP, _ := rec.Attributes["preset_mode"].(string)
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_presets"), popupTitleWord(curP), th, m, opts, dryRun)
		chips := make([]popupChip, 0, len(presets))
		for _, pr := range presets {
			chips = append(chips, popupChip{
				label: popupTitleWord(pr), active: strings.EqualFold(curP, pr),
				zone: popupZone{kind: popupZoneService, domain: "fan", service: "set_preset_mode", data: map[string]any{"preset_mode": pr}},
			})
		}
		y = r.drawPopupChipGrid(clip, y, chips, th, m, opts, zones, dryRun)
	}
	return y
}

func (r *paint) drawPopupMedia(clip image.Rectangle, y int, entity string, rec boards.EntityRecord, th boardTheme, m boardMetrics, opts boardRenderOpts, dragging bool, dragKind popupZoneKind, dragVal float64, optActive bool, optKind popupZoneKind, optVal float64, zones *[]popupZone, dryRun bool) int {
	sf, hasSF := supportedFeatureMask(rec)
	title, _ := rec.Attributes["media_title"].(string)
	artist, _ := rec.Attributes["media_artist"].(string)
	if title == "" {
		title = tr("board_nothing_playing")
	}
	if !dryRun {
		titleFace := r.boardTextFace(opts, true, m.fontPx(18))
		subFace := r.boardTextFace(opts, false, m.fontPx(14))
		if titleFace != nil {
			r.text(titleFace, r.fit(titleFace, title, clip.Dx()), clip.Min.X, textBaselineCenter(titleFace, y, y+m.sc(24)), th.Text)
		}
		if subFace != nil && artist != "" {
			r.text(subFace, r.fit(subFace, artist, clip.Dx()), clip.Min.X, textBaselineCenter(subFace, y+m.sc(24), y+m.sc(42)), th.Sub)
		}
	}
	y += m.sc(48)

	// Transport buttons filtered by supported_features when present.
	type mediaBtn struct {
		ic, svc string
		primary bool
	}
	var trans []mediaBtn
	if !hasSF || sf&16 != 0 {
		trans = append(trans, mediaBtn{"skip-previous", "media_previous_track", false})
	}
	if !hasSF || sf&(1|16384) != 0 {
		playIc := "play"
		if strings.EqualFold(rec.State, "playing") {
			playIc = "pause"
		}
		trans = append(trans, mediaBtn{playIc, "media_play_pause", true})
	}
	if !hasSF || sf&32 != 0 {
		trans = append(trans, mediaBtn{"skip-next", "media_next_track", false})
	}
	if len(trans) > 0 {
		btnSz := max(m.touchMin(), m.sc(48))
		if !dryRun {
			gap := m.sc(18)
			totW := btnSz*len(trans) + gap*(len(trans)-1)
			sx := clip.Min.X + (clip.Dx()-totW)/2
			for i, trn := range trans {
				br := image.Rect(sx+i*(btnSz+gap), y, sx+i*(btnSz+gap)+btnSz, y+btnSz)
				if trn.primary {
					r.roundBlend(br, float64(btnSz/2), th.Accent, 0.90)
					r.boardIconInPx(opts, trn.ic, br, m.sc(24), boardOnColor(th.Accent))
				} else {
					r.roundBlend(br, float64(btnSz/2), th.Text, 0.12)
					r.boardIconInPx(opts, trn.ic, br, m.sc(22), th.Text)
				}
				*zones = append(*zones, popupZone{r: br, kind: popupZoneService, domain: "media_player", service: trn.svc})
			}
		}
		y += btnSz + m.sc(16)
	}

	// Volume slider + mute toggle (supported_features authoritative when present)
	vol, hasVol := toFloatAny(rec.Attributes["volume_level"])
	showVol := hasVol
	if hasSF {
		showVol = sf&4 != 0
	}
	if showVol {
		vol = clamp01(vol)
		if !opts.GPUSliderLive {
			if dragging && dragKind == popupZoneSliderVol {
				vol = clamp01(dragVal)
			} else if optActive && optKind == popupZoneSliderVol {
				vol = clamp01(optVal)
			}
		}
		muted, _ := rec.Attributes["is_volume_muted"].(bool)
		lblY := y
		valTxt := fmt.Sprintf("%d%%", int(math.Round(vol*100)))
		if opts.GPUSliderLive {
			valTxt = ""
		}
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_volume"), valTxt, th, m, opts, dryRun)
		barH := max(m.touchMin()-m.sc(4), m.sc(38))
		if !dryRun {
			barMinX := clip.Min.X
			if !hasSF || sf&8 != 0 {
				muteR := image.Rect(clip.Min.X, y, clip.Min.X+barH, y+barH)
				r.roundBlend(muteR, float64(barH/2), th.Text, 0.10)
				muteIc := "volume-high"
				if muted {
					muteIc = "volume-off"
				}
				r.boardIconInPx(opts, muteIc, muteR, m.sc(20), th.Text)
				*zones = append(*zones, popupZone{r: muteR, kind: popupZoneService, domain: "media_player", service: "volume_mute", data: map[string]any{"is_volume_muted": !muted}})
				barMinX = muteR.Max.X + m.sc(10)
			}
			barR := image.Rect(barMinX, y, clip.Max.X, y+barH)
			if opts.GPUSliderLive {
				r.drawCapsuleBar(barR, 0, th.Accent, th)
				if opts.PopupSliders != nil {
					vf := r.boardTextFace(opts, false, m.fontPx(14))
					baseY := lblY + m.sc(16)
					if vf != nil {
						baseY = textBaselineCenter(vf, lblY, lblY+m.sc(22))
					}
					*opts.PopupSliders = append(*opts.PopupSliders, popupSliderSpec{
						kind: popupZoneSliderVol, barR: barR, frac: vol, fillCol: th.Accent,
						valRightX: clip.Max.X, valBaseY: baseY, valUnit: "%", minV: 0, maxV: 1,
					})
				}
			} else {
				r.drawCapsuleBar(barR, vol, th.Accent, th)
			}
			*zones = append(*zones, popupZone{r: barR, kind: popupZoneSliderVol, minV: 0, maxV: 1})
		}
		y += barH + m.sc(14)
	}

	if srcs := attrStringList(rec.Attributes, "source_list"); len(srcs) > 0 && (!hasSF || sf&2048 != 0) {
		curS, _ := rec.Attributes["source"].(string)
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_source"), curS, th, m, opts, dryRun)
		lim := min(len(srcs), 12)
		chips := make([]popupChip, 0, lim)
		for i := 0; i < lim; i++ {
			s := srcs[i]
			chips = append(chips, popupChip{
				label: s, active: strings.EqualFold(curS, s),
				zone: popupZone{kind: popupZoneService, domain: "media_player", service: "select_source", data: map[string]any{"source": s}},
			})
		}
		y = r.drawPopupChipGrid(clip, y, chips, th, m, opts, zones, dryRun)
	}
	return y
}

func (r *paint) drawPopupLock(clip image.Rectangle, y int, entity string, rec boards.EntityRecord, th boardTheme, m boardMetrics, opts boardRenderOpts, zones *[]popupZone, dryRun bool) int {
	btnH := max(m.touchMin(), m.sc(52))
	if !dryRun {
		gap := m.sc(12)
		bw := (clip.Dx() - gap) / 2
		st := strings.ToLower(rec.State)
		locked := st == "locked"
		unlocked := st == "unlocked"
		lockR := image.Rect(clip.Min.X, y+m.sc(8), clip.Min.X+bw, y+m.sc(8)+btnH)
		unlockR := image.Rect(lockR.Max.X+gap, y+m.sc(8), clip.Max.X, y+m.sc(8)+btnH)

		face := r.boardTextFace(opts, true, m.fontPx(16))
		drawBtn := func(br image.Rectangle, ic, lbl string, active bool, col color.RGBA) {
			if active {
				r.roundBlend(br, float64(m.sc(14)), col, 0.28)
				r.roundStroke(br, float64(m.sc(14)), 1.5, col)
			} else {
				r.roundBlend(br, float64(m.sc(14)), th.Text, 0.10)
			}
			if face != nil {
				icPx := m.sc(22)
				tw := r.width(face, lbl)
				sx := br.Min.X + (br.Dx()-(icPx+m.sc(8)+tw))/2
				r.boardIconInPx(opts, ic, image.Rect(sx, br.Min.Y, sx+icPx, br.Max.Y), icPx, th.Text)
				r.text(face, lbl, sx+icPx+m.sc(8), textBaselineCenter(face, br.Min.Y, br.Max.Y), th.Text)
			}
		}
		drawBtn(lockR, "lock", tr("board_popup_lock"), locked, color.RGBA{52, 211, 153, 255})
		drawBtn(unlockR, "lock-open", tr("board_popup_unlock"), unlocked, color.RGBA{251, 191, 36, 255})
		*zones = append(*zones,
			popupZone{r: lockR, kind: popupZoneService, domain: "lock", service: "lock"},
			popupZone{r: unlockR, kind: popupZoneService, domain: "lock", service: "unlock"},
		)
	}
	return y + m.sc(8) + btnH + m.sc(12)
}

func (r *paint) drawPopupVacuum(clip image.Rectangle, y int, entity string, rec boards.EntityRecord, th boardTheme, m boardMetrics, opts boardRenderOpts, zones *[]popupZone, dryRun bool) int {
	sf, hasSF := supportedFeatureMask(rec)
	st := strings.ToLower(rec.State)
	cleaning := st == "cleaning"
	type vacBtn struct {
		icon, label, svc string
		primary          bool
	}
	var defs []vacBtn
	if cleaning {
		if !hasSF || sf&vacuumPause != 0 {
			defs = append(defs, vacBtn{"pause", vacuumWord("pause"), "pause", true})
		} else if sf&vacuumStop != 0 {
			defs = append(defs, vacBtn{"stop", vacuumWord("stop"), "stop", true})
		}
	} else if !hasSF || sf&vacuumStart != 0 {
		defs = append(defs, vacBtn{"play", vacuumWord("start"), "start", true})
	}
	if !hasSF || sf&vacuumReturnHome != 0 {
		defs = append(defs, vacBtn{"home-import-outline", vacuumWord("dock"), "return_to_base", false})
	}
	if hasSF && sf&vacuumLocate != 0 {
		defs = append(defs, vacBtn{"map-marker", vacuumWord("locate"), "locate", false})
	}
	if len(defs) > 0 {
		btnH := max(m.touchMin(), m.sc(48))
		if !dryRun {
			gap := m.sc(10)
			bw := (clip.Dx() - gap*(len(defs)-1)) / len(defs)
			face := r.boardTextFace(opts, true, m.fontPx(15))
			for i, bd := range defs {
				br := image.Rect(clip.Min.X+i*(bw+gap), y, clip.Min.X+i*(bw+gap)+bw, y+btnH)
				if bd.primary {
					r.roundBlend(br, float64(m.sc(12)), th.Accent, 0.28)
					r.roundStroke(br, float64(m.sc(12)), 1.5, th.Accent)
				} else {
					r.roundBlend(br, float64(m.sc(12)), th.Text, 0.11)
				}
				if face != nil {
					icPx := m.sc(20)
					lbl := r.fit(face, bd.label, br.Dx()-icPx-m.sc(14))
					tot := icPx + m.sc(6) + r.width(face, lbl)
					sx := br.Min.X + (br.Dx()-tot)/2
					r.boardIconInPx(opts, bd.icon, image.Rect(sx, br.Min.Y, sx+icPx, br.Max.Y), icPx, th.Text)
					r.text(face, lbl, sx+icPx+m.sc(6), textBaselineCenter(face, br.Min.Y, br.Max.Y), th.Text)
				}
				*zones = append(*zones, popupZone{r: br, kind: popupZoneService, domain: "vacuum", service: bd.svc})
			}
		}
		y += btnH + m.sc(16)
	}

	if speeds := attrStringList(rec.Attributes, "fan_speed_list"); len(speeds) > 0 && (!hasSF || sf&vacuumFanSpeed != 0) {
		curSpd, _ := rec.Attributes["fan_speed"].(string)
		y = r.drawPopupSectionLabel(clip, y, tr("board_popup_speed"), popupTitleWord(curSpd), th, m, opts, dryRun)
		chips := make([]popupChip, 0, len(speeds))
		for _, sp := range speeds {
			chips = append(chips, popupChip{
				label:  popupTitleWord(sp),
				active: strings.EqualFold(curSpd, sp),
				zone:   popupZone{kind: popupZoneService, domain: "vacuum", service: "set_fan_speed", data: map[string]any{"fan_speed": sp}},
			})
		}
		y = r.drawPopupChipGrid(clip, y, chips, th, m, opts, zones, dryRun)
	}
	return y
}

func (r *paint) drawPopupSwitchOrTrigger(clip image.Rectangle, y int, dom, entity string, rec boards.EntityRecord, accent color.RGBA, th boardTheme, m boardMetrics, opts boardRenderOpts, zones *[]popupZone, dryRun bool) int {
	btnH := max(m.touchMin(), m.sc(52))
	if dom == "scene" || dom == "script" || dom == "button" || dom == "input_button" {
		if !dryRun {
			svc := "turn_on"
			if dom == "button" || dom == "input_button" {
				svc = "press"
			}
			br := image.Rect(clip.Min.X, y+m.sc(8), clip.Max.X, y+m.sc(8)+btnH)
			r.roundBlend(br, float64(m.sc(14)), th.Accent, 0.28)
			r.roundStroke(br, float64(m.sc(14)), 1.5, th.Accent)
			face := r.boardTextFace(opts, true, m.fontPx(16))
			if face != nil {
				lbl := tr("board_popup_activate")
				tw := r.width(face, lbl)
				r.text(face, lbl, br.Min.X+(br.Dx()-tw)/2, textBaselineCenter(face, br.Min.Y, br.Max.Y), th.Text)
			}
			*zones = append(*zones, popupZone{r: br, kind: popupZoneService, domain: dom, service: svc})
		}
		return y + m.sc(8) + btnH + m.sc(12)
	}

	if !dryRun {
		gap := m.sc(12)
		bw := (clip.Dx() - gap) / 2
		st := strings.ToLower(rec.State)
		isOn := st == "on"
		isOff := st == "off"
		onR := image.Rect(clip.Min.X, y+m.sc(8), clip.Min.X+bw, y+m.sc(8)+btnH)
		offR := image.Rect(onR.Max.X+gap, y+m.sc(8), clip.Max.X, y+m.sc(8)+btnH)

		onLbl, _ := locale.State(screenLang(), dom, "on")
		if onLbl == "" {
			onLbl = "On"
		}
		offLbl, _ := locale.State(screenLang(), dom, "off")
		if offLbl == "" {
			offLbl = "Off"
		}
		if isOn {
			r.roundBlend(onR, float64(m.sc(14)), accent, 0.28)
			r.roundStroke(onR, float64(m.sc(14)), 1.5, accent)
			r.roundBlend(offR, float64(m.sc(14)), th.Text, 0.09)
		} else if isOff {
			r.roundBlend(onR, float64(m.sc(14)), th.Text, 0.09)
			r.roundBlend(offR, float64(m.sc(14)), th.Text, 0.18)
			r.roundStroke(offR, float64(m.sc(14)), 1.5, th.Sub)
		} else {
			r.roundBlend(onR, float64(m.sc(14)), th.Text, 0.09)
			r.roundBlend(offR, float64(m.sc(14)), th.Text, 0.09)
		}
		face := r.boardTextFace(opts, true, m.fontPx(16))
		if face != nil {
			r.text(face, onLbl, onR.Min.X+(onR.Dx()-r.width(face, onLbl))/2, textBaselineCenter(face, onR.Min.Y, onR.Max.Y), th.Text)
			r.text(face, offLbl, offR.Min.X+(offR.Dx()-r.width(face, offLbl))/2, textBaselineCenter(face, offR.Min.Y, offR.Max.Y), th.Text)
		}
		*zones = append(*zones,
			popupZone{r: onR, kind: popupZoneService, domain: dom, service: "turn_on"},
			popupZone{r: offR, kind: popupZoneService, domain: dom, service: "turn_off"},
		)
	}
	y += m.sc(8) + btnH + m.sc(10)

	if pw, ok := toFloatAny(rec.Attributes["power_w"]); ok {
		if !dryRun {
			subFace := r.boardTextFace(opts, false, m.fontPx(14))
			if subFace != nil {
				r.text(subFace, fmt.Sprintf("%.1f W", pw), clip.Min.X, textBaselineCenter(subFace, y, y+m.sc(22)), th.Sub)
			}
		}
		y += m.sc(26)
	}
	return y
}

func (r *paint) drawPopupWeather(clip image.Rectangle, y int, entity string, rec boards.EntityRecord, th boardTheme, m boardMetrics, opts boardRenderOpts, dryRun bool) int {
	if !dryRun {
		bigFace := r.boardTextFace(opts, true, m.fontPx(32))
		subFace := r.boardTextFace(opts, false, m.fontPx(15))
		tempTxt := "—"
		if t, ok := toFloatAny(rec.Attributes["temperature"]); ok {
			u, _ := rec.Attributes["temperature_unit"].(string)
			if u == "" {
				u = "°C"
			}
			tempTxt = fmt.Sprintf("%.1f %s", t, u)
		}
		if bigFace != nil {
			r.text(bigFace, tempTxt, clip.Min.X, textBaselineCenter(bigFace, y, y+m.sc(42)), th.Text)
		}
		var bits []string
		if hum, ok := toFloatAny(rec.Attributes["humidity"]); ok {
			bits = append(bits, fmt.Sprintf("%d%%", int(math.Round(hum))))
		}
		if ws, ok := toFloatAny(rec.Attributes["wind_speed"]); ok {
			wu, _ := rec.Attributes["wind_speed_unit"].(string)
			bits = append(bits, fmt.Sprintf("%.0f %s", ws, wu))
		}
		if subFace != nil && len(bits) > 0 {
			r.text(subFace, strings.Join(bits, " · "), clip.Min.X, textBaselineCenter(subFace, y+m.sc(44), y+m.sc(66)), th.Sub)
		}
	}
	y += m.sc(74)
	fc := boards.Get().Forecast(entity)
	for i := 0; i < min(len(fc), 5); i++ {
		if !dryRun {
			day := fc[i]
			rowR := image.Rect(clip.Min.X, y, clip.Max.X, y+m.sc(30))
			r.roundBlend(rowR, float64(m.sc(8)), th.Text, 0.05)
			subFace := r.boardTextFace(opts, false, m.fontPx(15))
			if subFace != nil {
				lbl := locale.ShortWeekday(day.When, screenLang())
				r.text(subFace, lbl, rowR.Min.X+m.sc(10), textBaselineCenter(subFace, rowR.Min.Y, rowR.Max.Y), th.Text)
				hiLo := fmt.Sprintf("%.0f° / %.0f°", day.High, day.Low)
				r.text(subFace, hiLo, rowR.Max.X-m.sc(10)-r.width(subFace, hiLo), textBaselineCenter(subFace, rowR.Min.Y, rowR.Max.Y), th.Text)
			}
		}
		y += m.sc(34)
	}
	return y
}

func (r *paint) drawPopupSensorGeneric(clip image.Rectangle, y int, entity string, rec boards.EntityRecord, th boardTheme, m boardMetrics, opts boardRenderOpts, dryRun bool) int {
	if !dryRun {
		bigFace := r.boardTextFace(opts, true, m.fontPx(32))
		val := boardEntityStateText(entity, opts.States)
		if bigFace != nil {
			r.text(bigFace, r.fit(bigFace, val, clip.Dx()), clip.Min.X, textBaselineCenter(bigFace, y, y+m.sc(48)), th.Text)
		}
	}
	y += m.sc(56)
	pts := boards.Get().History(entity)
	if len(pts) >= 2 {
		graphR := image.Rect(clip.Min.X, y, clip.Max.X, y+m.sc(96))
		if !dryRun {
			r.roundBlend(graphR, float64(m.sc(12)), th.Text, 0.05)
			r.drawPopupSparkline(graphR.Inset(m.sc(8)), pts, th.Accent)
		}
		y = graphR.Max.Y + m.sc(12)
	}
	if !dryRun {
		subFace := r.boardTextFace(opts, false, m.fontPx(14))
		if subFace != nil {
			r.text(subFace, entity, clip.Min.X, textBaselineCenter(subFace, y, y+m.sc(22)), th.Sub)
		}
	}
	return y + m.sc(26)
}

// --- Shared Popup Visual Widgets ---

type popupChip struct {
	label  string
	active bool
	zone   popupZone
}

func (r *paint) drawPopupChipGrid(clip image.Rectangle, y int, chips []popupChip, th boardTheme, m boardMetrics, opts boardRenderOpts, zones *[]popupZone, dryRun bool) int {
	if len(chips) == 0 {
		return y
	}
	cols := 3
	if len(chips) == 4 && clip.Dx() >= m.sc(420) {
		cols = 4
	} else if clip.Dx() < m.sc(340) {
		cols = 2
	}
	gap := m.sc(8)
	cw := (clip.Dx() - gap*(cols-1)) / cols
	ch := max(m.sc(38), m.touchMin()-m.sc(6))
	if !dryRun {
		face := r.boardTextFace(opts, true, m.fontPx(13))
		for i, c := range chips {
			col := i % cols
			row := i / cols
			cr := image.Rect(clip.Min.X+col*(cw+gap), y+row*(ch+gap), clip.Min.X+col*(cw+gap)+cw, y+row*(ch+gap)+ch)
			if c.active {
				r.roundBlend(cr, float64(m.sc(10)), th.Accent, 0.28)
				r.roundStroke(cr, float64(m.sc(10)), 1.5, th.Accent)
			} else {
				r.roundBlend(cr, float64(m.sc(10)), th.Text, 0.08)
			}
			if face != nil {
				lbl := r.fit(face, c.label, cr.Dx()-m.sc(12))
				r.text(face, lbl, cr.Min.X+(cr.Dx()-r.width(face, lbl))/2, textBaselineCenter(face, cr.Min.Y, cr.Max.Y), th.Text)
			}
			z := c.zone
			z.r = cr
			*zones = append(*zones, z)
		}
	}
	rows := (len(chips) + cols - 1) / cols
	return y + rows*(ch+gap) + m.sc(6)
}

func (r *paint) drawPopupGradientBar(barR image.Rectangle, sample func(frac float64) color.RGBA, posFrac float64, th boardTheme) {
	r.drawPopupGradientBarOpt(barR, sample, posFrac, th, true)
}

func (r *paint) drawPopupGradientBarOpt(barR image.Rectangle, sample func(frac float64) color.RGBA, posFrac float64, th boardTheme, drawThumb bool) {
	if barR.Empty() {
		return
	}
	w := barR.Dx()
	rad := float64(barR.Dy()) / 2
	for dx := 0; dx < w; dx++ {
		c := sample(float64(dx) / float64(max(1, w-1)))
		for dy := 0; dy < barR.Dy(); dy++ {
			px := barR.Min.X + dx
			py := barR.Min.Y + dy
			if !image.Pt(px, py).In(r.dst.Rect) {
				continue
			}
			cx := float64(barR.Min.X) + float64(w)/2
			cy := float64(barR.Min.Y) + float64(barR.Dy())/2
			hx := float64(w)/2 - rad
			qx := math.Abs(float64(px)+0.5-cx) - max(0, hx)
			qy := math.Abs(float64(py) + 0.5 - cy)
			dist := math.Hypot(max(0, qx), qy) - rad
			if dist > 0.5 {
				continue
			}
			a := clamp01(0.5 - dist)
			if a > 0 {
				r.blendPix(px, py, c, a)
			}
		}
	}
	if !drawThumb {
		return
	}
	kx := barR.Min.X + int(math.Round(clamp01(posFrac)*float64(max(1, w-barR.Dy())))) + barR.Dy()/2
	kr := max(6, barR.Dy()/2-3)
	thumb := image.Rect(kx-kr, barR.Min.Y+barR.Dy()/2-kr, kx+kr, barR.Min.Y+barR.Dy()/2+kr)
	r.roundBlend(thumb, float64(kr), color.RGBA{255, 255, 255, 255}, 0.95)
	r.roundStroke(thumb, float64(kr), 1.5, color.RGBA{0, 0, 0, 120})
}

func (r *paint) drawPopupSparkline(b image.Rectangle, pts []boards.HistoryPoint, accent color.RGBA) {
	if len(pts) < 2 || b.Dx() < 8 || b.Dy() < 8 {
		return
	}
	minV, maxV := pts[0].Value, pts[0].Value
	for _, p := range pts[1:] {
		if p.Value < minV {
			minV = p.Value
		}
		if p.Value > maxV {
			maxV = p.Value
		}
	}
	span := maxV - minV
	if span < 1e-6 {
		span = 1
	}
	for i := 0; i < len(pts)-1; i++ {
		x0 := b.Min.X + i*b.Dx()/(len(pts)-1)
		x1 := b.Min.X + (i+1)*b.Dx()/(len(pts)-1)
		y0 := b.Max.Y - int(math.Round((pts[i].Value-minV)/span*float64(b.Dy()-4))) - 2
		y1 := b.Max.Y - int(math.Round((pts[i+1].Value-minV)/span*float64(b.Dy()-4))) - 2
		r.drawThickLine(x0, y0, x1, y1, 2, accent)
	}
}

func (r *paint) drawThickLine(x0, y0, x1, y1, thick int, col color.RGBA) {
	dx := x1 - x0
	dy := y1 - y0
	steps := max(abs(dx), abs(dy))
	if steps == 0 {
		return
	}
	for i := 0; i <= steps; i++ {
		x := x0 + dx*i/steps
		y := y0 + dy*i/steps
		for ox := -thick / 2; ox <= thick/2; ox++ {
			for oy := -thick / 2; oy <= thick/2; oy++ {
				if image.Pt(x+ox, y+oy).In(r.dst.Rect) {
					r.blendPix(x+ox, y+oy, col, 0.95)
				}
			}
		}
	}
}

func (r *paint) blendPix(x, y int, c color.RGBA, alpha float64) {
	// Delegate to Porter-Duff premultiplied blendAt so transparent GPU surfaces (t4) keep exact
	// edge alpha with zero dark fringes on light themes.
	r.blendAt(x, y, c, alpha)
}

func hsToRGBA(h, s float64) (uint8, uint8, uint8) {
	h = math.Mod(h, 360)
	if h < 0 {
		h += 360
	}
	sf := clamp01(s / 100.0)
	c := sf
	x := c * (1 - math.Abs(math.Mod(h/60.0, 2)-1))
	m := 1 - c
	var rf, gf, bf float64
	switch {
	case h < 60:
		rf, gf, bf = c, x, 0
	case h < 120:
		rf, gf, bf = x, c, 0
	case h < 180:
		rf, gf, bf = 0, c, x
	case h < 240:
		rf, gf, bf = 0, x, c
	case h < 300:
		rf, gf, bf = x, 0, c
	default:
		rf, gf, bf = c, 0, x
	}
	return uint8(math.Round((rf + m) * 255)), uint8(math.Round((gf + m) * 255)), uint8(math.Round((bf + m) * 255))
}

func kelvinRGBA(k float64) color.RGBA {
	t := min(max(k, 1800), 7000) / 100.0
	var r, g, b float64
	if t <= 66 {
		r = 255
		g = 99.4708025861*math.Log(t) - 161.1195681661
		if t <= 19 {
			b = 0
		} else {
			b = 138.5177312231*math.Log(t-10) - 305.0447927307
		}
	} else {
		r = 329.698727446 * math.Pow(t-60, -0.1332047592)
		g = 288.1221695283 * math.Pow(t-60, -0.0755148492)
		b = 255
	}
	return color.RGBA{
		uint8(min(max(math.Round(r), 0), 255)),
		uint8(min(max(math.Round(g), 0), 255)),
		uint8(min(max(math.Round(b), 0), 255)),
		255,
	}
}
