//go:build !dot && !spot

package display

import (
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only live frame profiler for diagnosing GPU hits, CPU fallbacks, and slow frames on real
// hardware. Completely inactive (zero allocations, zero logs) unless /tmp/techo5-gpu-prof exists;
// checked at most once every 2 seconds so toggling over SSH requires no restart.

const (
	gpuProfFlagPath = "/tmp/techo5-gpu-prof"
	simWeatherPath  = "/tmp/techo5-sim-weather"
)

var simWeatherState struct {
	mu        sync.Mutex
	checkedAt time.Time
	cond      string
}

// simWeatherCondition returns an optional local weather override from /tmp/techo5-sim-weather
// (e.g. "rainy", "pouring", "snowy") for testing weather FX without altering Home Assistant.
// Checked at most once every 2 seconds; completely inactive when the file does not exist.
func simWeatherCondition(now time.Time) string {
	simWeatherState.mu.Lock()
	defer simWeatherState.mu.Unlock()
	if !simWeatherState.checkedAt.IsZero() && now.Sub(simWeatherState.checkedAt) < 2*time.Second {
		return simWeatherState.cond
	}
	simWeatherState.checkedAt = now
	fi, err := os.Stat(simWeatherPath)
	if err != nil || fi.IsDir() || fi.Size() > 64 {
		simWeatherState.cond = ""
		return ""
	}
	b, err := os.ReadFile(simWeatherPath)
	if err != nil {
		simWeatherState.cond = ""
		return ""
	}
	simWeatherState.cond = strings.TrimSpace(string(b))
	return simWeatherState.cond
}

type gpuProfState struct {
	enabled   bool
	checkedAt time.Time
	lastPath  string

	winStart     time.Time
	lastDetailAt time.Time
	gpuCount     int
	gpuSumUs     int64
	gpuMaxUs     int64
	cpuCount     int
	cpuSumUs     int64
	cpuMaxUs     int64
	drawMaxUs    int64
	presentMaxUs int64
	ovHits       int
	ovMisses     int
	ovPaintMaxUs int64
	paths        map[string]int
}

func (g *gpuUIState) profActive(now time.Time) bool {
	p := &g.prof
	if p.checkedAt.IsZero() || now.Sub(p.checkedAt) >= 2*time.Second {
		p.checkedAt = now
		_, err := os.Stat(gpuProfFlagPath)
		was := p.enabled
		p.enabled = err == nil
		if p.enabled && !was {
			p.resetWindow(now)
			slog.Info("gpu-prof: enabled", "flag", gpuProfFlagPath)
		} else if !p.enabled && was {
			p.flush(now, nil)
			slog.Info("gpu-prof: disabled")
		}
	}
	return p.enabled
}

func (p *gpuProfState) resetWindow(now time.Time) {
	p.winStart = now
	p.gpuCount, p.gpuSumUs, p.gpuMaxUs = 0, 0, 0
	p.cpuCount, p.cpuSumUs, p.cpuMaxUs = 0, 0, 0
	p.drawMaxUs, p.presentMaxUs = 0, 0
	p.ovHits, p.ovMisses, p.ovPaintMaxUs = 0, 0, 0
	clear(p.paths)
}

func (p *gpuProfState) bumpPath(name string) {
	if p.paths == nil {
		p.paths = make(map[string]int, 12)
	}
	p.paths[name]++
}

func (p *gpuProfState) flush(now time.Time, dev any) {
	if p.gpuCount == 0 && p.cpuCount == 0 {
		p.winStart = now
		return
	}
	var gpuAvg, cpuAvg float64
	if p.gpuCount > 0 {
		gpuAvg = float64(p.gpuSumUs) / float64(p.gpuCount) / 1000.0
	}
	if p.cpuCount > 0 {
		cpuAvg = float64(p.cpuSumUs) / float64(p.cpuCount) / 1000.0
	}
	keys := make([]string, 0, len(p.paths))
	for k := range p.paths {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", k, p.paths[k]))
	}
	args := []any{
		"gpu_n", p.gpuCount,
		"gpu_avg_ms", fmt.Sprintf("%.1f", gpuAvg),
		"gpu_max_ms", fmt.Sprintf("%.1f", float64(p.gpuMaxUs)/1000.0),
		"cpu_n", p.cpuCount,
		"cpu_avg_ms", fmt.Sprintf("%.1f", cpuAvg),
		"cpu_max_ms", fmt.Sprintf("%.1f", float64(p.cpuMaxUs)/1000.0),
		"draw_max_ms", fmt.Sprintf("%.1f", float64(p.drawMaxUs)/1000.0),
		"present_max_ms", fmt.Sprintf("%.1f", float64(p.presentMaxUs)/1000.0),
		"paths", strings.Join(parts, ","),
	}
	if p.ovHits > 0 || p.ovMisses > 0 {
		args = append(args,
			"ov_hits", p.ovHits,
			"ov_misses", p.ovMisses,
			"ov_paint_max_ms", fmt.Sprintf("%.1f", float64(p.ovPaintMaxUs)/1000.0),
		)
	}
	// Periodic 2 s summary IPC for helper & unified memory telemetry (zero glFinish()).
	if m, ok := dev.(interface{ GPUMetrics() (gpu.Metrics, error) }); ok {
		if gm, err := m.GPUMetrics(); err == nil && gm.FlipCount > 0 {
			args = append(args,
				"flips", gm.FlipCount,
				"flip_seq", gm.FlipSeq,
				"flip_int_us", gm.FlipIntervalUs,
				"self_redraws", gm.SelfRedraws,
				"upload_kb", gm.UploadBytes/1024,
				"p50_us", gm.PresentUsP50,
				"p95_us", gm.PresentUsP95,
				"p99_us", gm.PresentUsP99,
				"drm_timeouts", gm.DRMTimeouts,
				"fx_errors", gm.FXErrors,
			)
		}
	}
	if mem, ok := dev.(interface{ GPUMemStats() gpu.MemStats }); ok {
		ms := mem.GPUMemStats()
		if ms.BudgetBytes > 0 {
			args = append(args,
				"gl_mb", fmt.Sprintf("%.1f", float64(ms.GLBytes)/(1024*1024)),
				"stage_mb", fmt.Sprintf("%.1f", float64(ms.StagingBytes)/(1024*1024)),
				"cpu_cache_mb", fmt.Sprintf("%.1f", float64(ms.CPURetainedBytes)/(1024*1024)),
				"mem_avail_mb", ms.MemAvailable/(1024*1024),
				"budget_mb", ms.BudgetBytes/(1024*1024),
			)
		}
	}
	if vs := video.Get().Stats(); vs.Decoded > 0 || vs.Presented > 0 {
		args = append(args,
			"vid_dec", vs.Decoded,
			"vid_deq", vs.Dequeued,
			"vid_pres", vs.Presented,
			"vid_drop", vs.Dropped,
			"vid_dark", vs.DarkDropped,
			"vid_av_ms", vs.AVErr.Milliseconds(),
		)
	}
	slog.Info("gpu-prof: summary", args...)
	p.resetWindow(now)
}

func gpuProfSceneTag(s scene) (page string, flags string) {
	switch {
	case s.showSheet && s.sheet.picker != "":
		page = "sheet_picker"
	case s.showSheet:
		page = "settings"
	case s.showDrawer && s.drawerPick != "":
		page = "drawer_picker"
	case s.showDrawer:
		page = "drawer"
	case s.dashLibrary != nil:
		page = "library"
	case s.dashColor != nil:
		page = "color_sheet"
	case s.dashFan != nil:
		page = "fan_sheet"
	case s.dashMedia != nil:
		page = "media_sheet"
	case s.dashClimate != nil:
		page = "climate_sheet"
	case s.dashAlarm != nil:
		page = "alarm_sheet"
	case s.dashVacuum != nil:
		page = "vacuum_sheet"
	case s.showVideo:
		page = "video"
	case s.showCamera:
		page = "camera"
	case s.showCast:
		page = "cast"
	case s.showRadar:
		page = "radar"
	case s.showWeather:
		page = "weather"
	case s.showCalendar:
		page = "calendar"
	case s.showDeck:
		page = "deck"
	case s.showAlert:
		page = "alert"
	case s.ytapp != nil:
		page = "ytapp"
	case s.eq != nil:
		page = "eq_" + s.eq.style
	case s.showDash:
		page = fmt.Sprintf("dash_%v", s.dashMode)
	case s.nowPlaying:
		page = "now_playing"
	case s.addonPage != nil:
		page = "addon"
	case s.custom.name != "":
		page = "custom"
	case s.slideshowScreensaver != nil:
		page = "screensaver"
	default:
		page = "clock"
	}

	var f []string
	if s.press.on {
		f = append(f, "press")
	}
	if s.showVolume {
		f = append(f, "vol")
	}
	if s.volSlider.open {
		f = append(f, "vol_slider")
	}
	if s.cue != "" {
		f = append(f, "cue="+s.cue)
	}
	if rainbowHere(s) {
		f = append(f, "rainbow")
	}
	if s.musicSeek.shown {
		f = append(f, "seek")
	}
	if s.dashAdjust.entity != "" {
		f = append(f, "dash_adj")
	}
	if s.artFx != fxNone {
		f = append(f, fmt.Sprintf("artFx=%d", s.artFx))
	}
	if s.sky != fxNone {
		f = append(f, fmt.Sprintf("sky=%d", s.sky))
	}
	if s.slideshow != nil {
		f = append(f, "bg_photo")
	}
	if s.micOffSaid() {
		f = append(f, "mic_off")
	}
	if s.linkDown != linkUp {
		f = append(f, "link_down")
	}
	if s.redClockFace() {
		f = append(f, "red_clock")
	}
	if gpuBaseBlocked(s) {
		f = append(f, "blocked")
	}
	if p := skinPack(); p != nil && p.Card.Blur > 0 {
		f = append(f, "skin_blur")
	}
	return page, strings.Join(f, ",")
}

func (g *gpuUIState) profRecordGPU(now time.Time, total time.Duration, path string, s scene, dev interface{ LiftBusy() bool }) {
	if !g.profActive(now) {
		return
	}
	liftBusy := dev != nil && dev.LiftBusy()
	p := &g.prof
	if path == "" {
		path = p.lastPath
	}
	if path == "" {
		path = "gpu"
	}
	us := total.Microseconds()
	p.gpuCount++
	p.gpuSumUs += us
	if us > p.gpuMaxUs {
		p.gpuMaxUs = us
	}
	p.bumpPath("gpu:" + path)
	if us >= 12000 && (p.lastDetailAt.IsZero() || now.Sub(p.lastDetailAt) >= 120*time.Millisecond) {
		p.lastDetailAt = now
		page, flags := gpuProfSceneTag(s)
		slog.Info("gpu-prof: slow_gpu",
			"path", path,
			"total_ms", fmt.Sprintf("%.1f", float64(us)/1000.0),
			"page", page,
			"flags", flags,
			"lift_busy", liftBusy,
		)
	}
	if now.Sub(p.winStart) >= 2*time.Second {
		p.flush(now, dev)
	}
}

func (g *gpuUIState) profRecordCPU(now time.Time, total, drawDur, presentDur time.Duration, s scene, dev interface{ LiftBusy() bool }) {
	if !g.profActive(now) {
		return
	}
	liftBusy := dev != nil && dev.LiftBusy()
	p := &g.prof
	us := total.Microseconds()
	dus := drawDur.Microseconds()
	pus := presentDur.Microseconds()
	p.cpuCount++
	p.cpuSumUs += us
	if us > p.cpuMaxUs {
		p.cpuMaxUs = us
	}
	if dus > p.drawMaxUs {
		p.drawMaxUs = dus
	}
	if pus > p.presentMaxUs {
		p.presentMaxUs = pus
	}
	page, flags := gpuProfSceneTag(s)
	p.bumpPath("cpu:" + page)

	interactive := s.showDrawer || s.showSheet || s.showDash || s.showVolume || s.volSlider.open ||
		s.cue != "" || rainbowHere(s) || s.eq != nil || s.press.on || s.musicSeek.shown ||
		s.showWeather || s.showRadar || s.nowPlaying || s.dashSheetUp()
	if (us >= 12000 || interactive) && (p.lastDetailAt.IsZero() || now.Sub(p.lastDetailAt) >= 150*time.Millisecond) {
		p.lastDetailAt = now
		slog.Info("gpu-prof: cpu_frame",
			"page", page,
			"total_ms", fmt.Sprintf("%.1f", float64(us)/1000.0),
			"draw_ms", fmt.Sprintf("%.1f", float64(dus)/1000.0),
			"present_ms", fmt.Sprintf("%.1f", float64(pus)/1000.0),
			"flags", flags,
			"lift_busy", liftBusy,
		)
	}
	if now.Sub(p.winStart) >= 2*time.Second {
		p.flush(now, dev)
	}
}
