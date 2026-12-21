//go:build !dot && !spot

package display

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/metrics"
)

// Fork-only live frame profiler for diagnosing GPU hits, CPU fallbacks, and slow frames on real
// hardware. Completely inactive (zero allocations, zero logs) unless /tmp/techo5-gpu-prof exists;
// checked at most once every 2 seconds so toggling over SSH requires no restart.
//
// Profiling output is written to a bounded RAM-backed log file under /run/techo5 (active + one
// rotated .1 file, capped at 2*gpuProfMaxBytes) rather than slog/techo5.log so enabling profiling
// never wears eMMC flash.

var (
	gpuProfFlagPath       = "/tmp/techo5-gpu-prof"
	gpuProfLogPath        = "/run/techo5/gpu-prof.log"
	gpuProfMaxBytes int64 = 256 << 10
)

const simWeatherPath = "/tmp/techo5-sim-weather"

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

	logFile   *os.File
	logPath   string
	logBytes  int64
	logWarned bool
}

func (p *gpuProfState) closeLog() {
	if p.logFile != nil {
		_ = p.logFile.Close()
		p.logFile = nil
		p.logPath = ""
		p.logBytes = 0
	}
}

func (p *gpuProfState) sanitizeRotatedLog(rot string) {
	if _, err := os.Lstat(rot); err != nil {
		return
	}
	f, err := openGPUProfFileNoFollow(rot)
	if err != nil {
		return
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return
	}
	bad := false
	if err := f.Chmod(0o600); err != nil {
		bad = true
	}
	if gpuProfMaxBytes > 0 && fi.Size() > gpuProfMaxBytes {
		if err := f.Truncate(0); err != nil {
			bad = true
		}
	}
	_ = f.Close()
	if bad {
		_ = os.Remove(rot)
	}
}

func (p *gpuProfState) openLogLocked(truncate bool) error {
	path := gpuProfLogPath
	if path == "" {
		return os.ErrInvalid
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	p.sanitizeRotatedLog(path + ".1")
	f, err := openGPUProfFileNoFollow(path)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return err
		}
		return fmt.Errorf("refusing non-regular profiler log %s", path)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	size := fi.Size()
	// Truncate only after descriptor validation, and cap pre-existing oversized files in place so
	// they can never become an oversized .1 archive on rotation.
	if truncate || (gpuProfMaxBytes > 0 && size > gpuProfMaxBytes) {
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			_ = f.Close()
			return err
		}
		size = 0
	}
	p.logFile = f
	p.logPath = path
	p.logBytes = size
	return nil
}

func capProfLine(line string, limit int64) string {
	if limit <= 0 || int64(len(line)) <= limit {
		return line
	}
	if limit == 1 {
		return "\n"
	}
	return strings.ToValidUTF8(line[:limit-1], "") + "\n"
}

func (p *gpuProfState) writeLine(msg string, args ...any) {
	var b strings.Builder
	fmt.Fprintf(&b, "[%8.2f] %s", metrics.Uptime(), msg)
	for i := 0; i+1 < len(args); i += 2 {
		key := fmt.Sprint(args[i])
		val := fmt.Sprint(args[i+1])
		b.WriteByte(' ')
		b.WriteString(key)
		b.WriteByte('=')
		if strings.ContainsAny(val, " \t=\"") || strings.ContainsFunc(val, unicode.IsControl) {
			b.WriteString(strconv.Quote(val))
		} else {
			b.WriteString(val)
		}
	}
	b.WriteByte('\n')
	line := capProfLine(b.String(), gpuProfMaxBytes)

	if p.logFile != nil && p.logPath != gpuProfLogPath {
		p.closeLog()
	}
	if p.logFile == nil {
		if err := p.openLogLocked(false); err != nil {
			if !p.logWarned {
				p.logWarned = true
				slog.Warn("gpu-prof: opening RAM log failed", "path", gpuProfLogPath, "err", err)
			}
			return
		}
		p.logWarned = false
	}
	if gpuProfMaxBytes > 0 && p.logBytes > 0 && p.logBytes+int64(len(line)) > gpuProfMaxBytes {
		path := p.logPath
		p.closeLog()
		rot := path + ".1"
		rotated := false
		if fi, err := os.Lstat(rot); err != nil || (fi.Mode()&os.ModeSymlink == 0 && !fi.IsDir()) {
			if err := os.Rename(path, rot); err == nil {
				rotated = true
			}
		}
		// Whether rename succeeded or we fell back to in-place truncation, reopen through the
		// validated no-follow descriptor path with truncate=true so active stays strictly <= cap.
		_ = rotated
		if err := p.openLogLocked(true); err != nil {
			return
		}
	}
	n, err := p.logFile.WriteString(line)
	if err != nil {
		p.closeLog()
		return
	}
	p.logBytes += int64(n)
}

func (g *gpuUIState) profActive(now time.Time) bool {
	p := &g.prof
	if p.checkedAt.IsZero() || now.Sub(p.checkedAt) >= 2*time.Second {
		p.checkedAt = now
		_, err := os.Stat(gpuProfFlagPath)
		was := p.enabled
		p.enabled = err == nil
		if p.enabled && !was {
			p.logWarned = false
			p.resetWindow(now)
			if gpuProfLogPath != "" {
				p.sanitizeRotatedLog(gpuProfLogPath + ".1")
			}
			slog.Info("gpu-prof: enabled", "flag", gpuProfFlagPath, "log", gpuProfLogPath)
		} else if !p.enabled && was {
			p.flush(now, nil)
			p.closeLog()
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
	p.writeLine("gpu-prof: summary", args...)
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
		p.writeLine("gpu-prof: slow_gpu",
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
		p.writeLine("gpu-prof: cpu_frame",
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
