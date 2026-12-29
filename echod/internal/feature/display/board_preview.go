//go:build !dot && !spot

package display

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/picscale"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
	"golang.org/x/image/draw"
)

// ErrPreviewSuperseded is returned when a newer preview request supersedes a queued one.
var ErrPreviewSuperseded = errors.New("superseded")

const (
	previewMinW     = 240
	previewMaxW     = 3840
	previewMinH     = 240
	previewMaxH     = 2160
	previewIdleDrop = 90 * time.Second
)

// PreviewHost renders local dashboards offscreen into JPEG/PNG + EditCanvasReport using the
// exact same board layout and card renderer as the device screen, serialized newest-wins.
// Uses its own private boardFaceCache so it never shares opentype.Face with the screen goroutine.
type PreviewHost struct {
	seqMu    sync.Mutex
	seqs     map[string]*atomic.Uint64
	renderMu sync.Mutex

	cacheMu   sync.Mutex
	buf       *image.RGBA
	bufW      int
	bufH      int
	faces     *boardFaceCache
	idleTimer *time.Timer
	pixelCap  int
}

var defaultPreviewHost = newPreviewHost()

func init() {
	boards.Get().SetPreviewHandler(defaultPreviewHost.Render)
	boards.Get().SetScreenShotHook(func(ctx context.Context) ([]byte, error) {
		img, err := Get().Screenshot(ctx)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	})
}

// boardDeviceTheme returns the active TECHO5 device theme palette in a goroutine-safe way without
// reading the display goroutine's mutable global palette variables (which onPhoto temporarily
// inverts while drawing clock/weather art). When darkOverride is nil, it follows the exact active
// device theme (or active add-on skin palette). When darkOverride is non-nil (from board theme.mode
// or Studio's dark/light toggle), it selects the device's configured theme for that polarity.
func boardDeviceTheme(darkOverride *bool) theme {
	if darkOverride == nil {
		t := current()
		if st := skinLookOf(skin()).theme; st != nil {
			t = *st
		}
		return t
	}
	wantDark := *darkOverride
	if st := skinLookOf(skin()).theme; st != nil && themeIsDark(*st) == wantDark {
		return *st
	}
	wantLight := !wantDark
	name := config.Get().Screen.ThemeFor(wantLight)
	var t theme
	if name == customName {
		if ct, ok := savedCustom(wantLight); ok {
			t = ct
		} else {
			t = themes[0]
		}
	} else {
		t = themes[themeIndex(name)]
	}
	if themeIsDark(t) != wantDark {
		if wantDark {
			t = themes[themeIndex("Walnut")]
		} else {
			t = themes[themeIndex("Paper")]
		}
	}
	return t
}

// boardSystemDark computes whether the device's configured theme is dark in a goroutine-safe way.
func boardSystemDark() bool {
	return themeIsDark(boardDeviceTheme(nil))
}

func newPreviewHost() *PreviewHost {
	return &PreviewHost{
		seqs:     make(map[string]*atomic.Uint64),
		pixelCap: detectPreviewPixelBudget(),
	}
}

func (h *PreviewHost) clientSeq(clientID string) *atomic.Uint64 {
	if clientID == "" {
		clientID = "default"
	}
	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	if h.seqs == nil {
		h.seqs = make(map[string]*atomic.Uint64)
	}
	if s, ok := h.seqs[clientID]; ok {
		return s
	}
	if len(h.seqs) >= 64 {
		clear(h.seqs)
	}
	s := &atomic.Uint64{}
	h.seqs[clientID] = s
	return s
}

func detectPreviewPixelBudget() int {
	// Memory-tier pixel budget: 1 MP (<=512 MB), 2 MP (<=1.2 GB), 4 MP (>1.2 GB).
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 2_000_000
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.Atoi(fields[1]); err == nil {
					mb := kb / 1024
					switch {
					case mb <= 600:
						return 1_000_000
					case mb <= 1300:
						return 2_000_000
					default:
						return 4_000_000
					}
				}
			}
		}
	}
	return 2_000_000
}

// Render answers a dashboardPreview request. Newer requests from the same client supersede older
// queued ones without cancelling previews for other open browser tabs.
func (h *PreviewHost) Render(ctx context.Context, doc *dashdoc.Doc, req boards.PreviewRequest) (*boards.PreviewResult, error) {
	if doc == nil {
		return nil, errors.New("nil document")
	}
	cseq := h.clientSeq(req.ClientID)
	mySeq := cseq.Add(1)

	h.renderMu.Lock()
	defer h.renderMu.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if cseq.Load() != mySeq {
		return nil, ErrPreviewSuperseded
	}

	w := min(max(req.Width, previewMinW), previewMaxW)
	hgt := min(max(req.Height, previewMinH), previewMaxH)
	ratio := req.Ratio
	if ratio <= 0 || ratio > 3 {
		ratio = 1.0
	}

	// Render at true logical size so layout & EditCanvasReport geometry never distort,
	// using a lightweight offscreen paint + private boardFaceCache (never touching screen faces).
	canvas, faces := h.acquireCanvas(w, hgt)
	p := &paint{dst: canvas, w: w, h: hgt, sNum: w, sDen: drawnFor}
	k, _ := p.fontChanged()
	p.font, p.fontGen, p.textSize = k.name, k.gen, k.size

	now := time.Now()
	states := boards.Get().EntitiesStore().Snapshot()
	th := resolveBoardTheme(doc.Theme(), req.Dark, boardSystemDark())
	_, blurred := getBoardBackdrop(w, hgt, th)
	prePlan := layoutBoard(doc, req.View, canvas.Rect, th, blurred, states, req.Edit, false, now)
	if prePlan == nil {
		return nil, errors.New("view not found")
	}
	maxScroll := max(prePlan.ContentH-prePlan.ContentRect.Dy(), 0)
	scroll := min(max(req.Scroll, 0), maxScroll)

	opts := boardRenderOpts{
		Scroll:          scroll,
		EditMode:        req.Edit,
		OnDeviceEditBar: false, // browser renders its own native DOM studio controls
		DarkOverride:    req.Dark,
		Now:             now,
		States:          states,
		Faces:           faces,
		Unreachable:     boards.Get().EntitiesStore().Unreachable() && doc.HasHAOnlyEntities(),
	}
	plan, _ := p.renderBoard(doc, req.View, canvas.Rect, opts)
	if plan == nil {
		return nil, errors.New("view not found")
	}

	if cseq.Load() != mySeq {
		return nil, ErrPreviewSuperseded
	}

	report := shiftPreviewReport(plan.Report, plan.ContentRect, scroll)

	outImg := image.Image(canvas)
	outW := int(math.Round(float64(w) * ratio))
	outH := int(math.Round(float64(hgt) * ratio))
	if outW*outH > h.pixelCap {
		scale := math.Sqrt(float64(h.pixelCap) / float64(outW*outH))
		outW = max(previewMinW, int(math.Round(float64(outW)*scale)))
		outH = max(previewMinH, int(math.Round(float64(outH)*scale)))
	}
	if outW != w || outH != hgt {
		scaled := image.NewRGBA(image.Rect(0, 0, outW, outH))
		picscale.BiLinear.Scale(scaled, scaled.Rect, canvas, canvas.Rect, draw.Src)
		outImg = scaled
	}

	var buf bytes.Buffer
	mime := "image/jpeg"
	if err := jpeg.Encode(&buf, outImg, &jpeg.Options{Quality: 84}); err != nil {
		buf.Reset()
		mime = "image/png"
		if err := png.Encode(&buf, outImg); err != nil {
			return nil, err
		}
	}
	return &boards.PreviewResult{
		ImageBase64: base64.StdEncoding.EncodeToString(buf.Bytes()),
		MIME:        mime,
		Rev:         doc.Rev(),
		Scroll:      scroll,
		MaxScroll:   maxScroll,
		Report:      report,
	}, nil
}

// shiftPreviewReport converts document-Y coordinates of scrollable items in rep into viewport
// coordinates at scroll, ALWAYS clipping/dropping items outside contentRect (even at scroll 0)
// while leaving pinned dock geometry untouched.
func shiftPreviewReport(rep dashdoc.EditCanvasReport, contentRect image.Rectangle, scroll int) dashdoc.EditCanvasReport {
	clipRect := func(r dashdoc.Rect) (dashdoc.Rect, bool) {
		ir := image.Rect(r.X, r.Y-scroll, r.X+r.W, r.Y-scroll+r.H).Intersect(contentRect)
		if ir.Empty() {
			return dashdoc.Rect{}, false
		}
		return dashdoc.Rect{X: ir.Min.X, Y: ir.Min.Y, W: ir.Dx(), H: ir.Dy()}, true
	}
	out := rep
	out.Cards = make([]dashdoc.CardRect, 0, len(rep.Cards))
	for _, c := range rep.Cards {
		if c.InDock {
			out.Cards = append(out.Cards, c)
			continue
		}
		if r, ok := clipRect(c.Rect); ok {
			c.Rect = r
			out.Cards = append(out.Cards, c)
		}
	}
	out.AddSlots = make([]dashdoc.SlotRect, 0, len(rep.AddSlots))
	for _, sl := range rep.AddSlots {
		if sl.InDock {
			out.AddSlots = append(out.AddSlots, sl)
			continue
		}
		if r, ok := clipRect(sl.Rect); ok {
			sl.Rect = r
			out.AddSlots = append(out.AddSlots, sl)
		}
	}
	out.Sections = make([]dashdoc.SectionRect, 0, len(rep.Sections))
	for _, sec := range rep.Sections {
		if r, ok := clipRect(sec.Rect); ok {
			sec.Rect = r
			if tr, ok2 := clipRect(sec.TabRect); ok2 {
				sec.TabRect = tr
			} else {
				sec.TabRect = dashdoc.Rect{}
			}
			out.Sections = append(out.Sections, sec)
		}
	}
	out.Bands = make([]dashdoc.BandRect, 0, len(rep.Bands))
	for _, b := range rep.Bands {
		if r, ok := clipRect(b.Rect); ok {
			b.Rect = r
			out.Bands = append(out.Bands, b)
		}
	}
	out.GapGrips = make([]dashdoc.GapGrip, 0, len(rep.GapGrips))
	for _, g := range rep.GapGrips {
		if r, ok := clipRect(g.Rect); ok {
			g.Rect = r
			out.GapGrips = append(out.GapGrips, g)
		}
	}
	return out
}

// localBoardSheets implements sheetSource for local dashboards so long-press & more-info sheets
// (climate, light color, fan, media, alarm) read live state from boards.EntitiesStore and dispatch
// changes through boards.CallService without needing a legacy dashboard.drawn session.
type localBoardSheets struct{}

func (localBoardSheets) entity(id, wantDom string) (string, map[string]any, bool) {
	dom, _, ok := strings.Cut(id, ".")
	if !ok || (wantDom != "" && dom != wantDom) {
		return "", nil, false
	}
	rec, exists := boards.Get().EntitiesStore().Get(id)
	if !exists {
		return "", nil, false
	}
	return rec.State, rec.Attributes, true
}

func (localBoardSheets) call(domain, service string, data map[string]any) {
	safe.Go("local board sheet service", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = boards.Get().CallService(ctx, domain, service, data)
	})
}

func (s localBoardSheets) ClimateNow(entity string) (dashboard.ClimateNow, bool) {
	state, a, ok := s.entity(entity, "climate")
	if !ok {
		return dashboard.ClimateNow{}, false
	}
	return dashboard.ClimateOf(entity, state, a), true
}

func (s localBoardSheets) FanNow(entity string) (dashboard.FanNow, bool) {
	state, a, ok := s.entity(entity, "fan")
	if !ok {
		return dashboard.FanNow{}, false
	}
	return dashboard.FanOf(entity, state, a), true
}

func (s localBoardSheets) LightColor(entity string) (dashboard.LightColor, bool) {
	state, a, ok := s.entity(entity, "light")
	if !ok {
		return dashboard.LightColor{}, false
	}
	c := dashboard.LightColorOf(entity, state, a)
	return c, c.Some()
}

func (s localBoardSheets) MediaNow(entity string) (dashboard.MediaNow, bool) {
	state, a, ok := s.entity(entity, "media_player")
	if !ok {
		return dashboard.MediaNow{}, false
	}
	return dashboard.MediaOf(entity, state, a), true
}

func (s localBoardSheets) AlarmNow(entity string) (dashboard.AlarmNow, bool) {
	state, a, ok := s.entity(entity, "alarm_control_panel")
	if !ok {
		return dashboard.AlarmNow{}, false
	}
	return dashboard.AlarmOf(entity, state, a), true
}

func (s localBoardSheets) Alarm(entity, service, code string) {
	data := map[string]any{"entity_id": entity}
	if code != "" {
		data["code"] = code
	}
	dom, svc, ok := strings.Cut(service, ".")
	if !ok {
		dom, svc = "alarm_control_panel", service
	}
	s.call(dom, svc, data)
}

func (s localBoardSheets) Tap(a dashboard.Action) {
	dashboard.Get().Tap(a)
}

func (s localBoardSheets) SetClimate(entity string, low, high float64) {
	data := map[string]any{"entity_id": entity, "temperature": low}
	if high > 0 {
		data = map[string]any{"entity_id": entity, "target_temp_low": low, "target_temp_high": high}
	}
	s.call("climate", "set_temperature", data)
}

func (s localBoardSheets) SetHVACMode(entity, mode string) {
	s.call("climate", "set_hvac_mode", map[string]any{"entity_id": entity, "hvac_mode": mode})
}

func (s localBoardSheets) SetPresetMode(entity, preset string) {
	s.call("climate", "set_preset_mode", map[string]any{"entity_id": entity, "preset_mode": preset})
}

func (s localBoardSheets) VacuumState(entity string) (string, map[string]any, bool) {
	return s.entity(entity, "vacuum")
}

// boardMoreInfoTap handles tap_action: more-info (t.action == nil) for any entity on a local
// dashboard by opening its rich capability-driven More-Info popup card.
func (d *Display) boardMoreInfoTap(t *dashTile) {
	if t == nil || t.entity == "" || !boards.IsLocalPath(dashboard.Get().ActivePath()) {
		return
	}
	d.openBoardPopup(t.entity, t.name)
}

func (h *PreviewHost) acquireCanvas(w, hgt int) (*image.RGBA, *boardFaceCache) {
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	if h.buf == nil || h.bufW != w || h.bufH != hgt {
		h.buf = image.NewRGBA(image.Rect(0, 0, w, hgt))
		h.bufW, h.bufH = w, hgt
	}
	if h.faces == nil {
		h.faces = &boardFaceCache{}
	}
	if h.idleTimer != nil {
		h.idleTimer.Stop()
	}
	h.idleTimer = time.AfterFunc(previewIdleDrop, func() {
		h.cacheMu.Lock()
		h.buf = nil
		h.bufW, h.bufH = 0, 0
		h.faces = nil
		h.cacheMu.Unlock()
	})
	return h.buf, h.faces
}
