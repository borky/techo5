//go:build linux

package gpu

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrSurfaceBudget is returned when allocating a GPU FX texture or staging surface would exceed
// the device's /proc/meminfo-derived GPU memory budget even after evicting optional surfaces.
// Callers degrade gracefully (shrink buffer or fall back to CPU) rather than risking OOM.
var ErrSurfaceBudget = errors.New("gpu: FX surface RAM budget exceeded")

const (
	mib = 1024 * 1024

	fxBudget512MB = 18 * mib
	fxBudget1GB   = 28 * mib
	fxBudget2GB   = 48 * mib

	// Hysteresis thresholds on /proc/meminfo MemAvailable when sampling under pressure.
	memAvailLow512MB    = 48 * mib
	memAvailLow1GB      = 80 * mib
	memAvailLow2GB      = 128 * mib
	memAvailSampleEvery = 2 * time.Second
)

// MemStats breaks down live GPU-related memory across GL payloads, unpunched staging memfds,
// and caller-reported retained CPU caches.
type MemStats struct {
	GLBytes          uint64 // estimated live GL texture payloads (canvas + fx_tex + video)
	StagingBytes     uint64 // live unpunched FX staging memfds
	CPURetainedBytes uint64 // caller-reported retained CPU source caches (e.g. thumbnails/photos)
	BudgetBytes      uint64 // configured hard budget ceiling
	MemAvailable     uint64 // last sampled /proc/meminfo MemAvailable (0 if unsampled)
	UnderPressure    bool   // true when MemAvailable fell below low-water hysteresis
}

var (
	memBudgetOnce sync.Once
	memBudgetVal  uint64
	memTotalKBVal uint64
)

// budgetForMemTotalKB derives the maximum resident GPU surface memory budget from /proc/meminfo's
// MemTotal (in kB), with zero board-name hardcoding.
func budgetForMemTotalKB(kb uint64) uint64 {
	switch {
	case kb == 0 || kb <= 600*1024:
		return fxBudget512MB
	case kb <= 1200*1024:
		return fxBudget1GB
	default:
		return fxBudget2GB
	}
}

func memAvailFloorKB(totalKB uint64) uint64 {
	switch {
	case totalKB == 0 || totalKB <= 600*1024:
		return memAvailLow512MB
	case totalKB <= 1200*1024:
		return memAvailLow1GB
	default:
		return memAvailLow2GB
	}
}

func readMemInfoKB(key string) uint64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, key) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				return kb
			}
		}
		break
	}
	return 0
}

func readMemTotalKB() uint64     { return readMemInfoKB("MemTotal:") }
func readMemAvailableKB() uint64 { return readMemInfoKB("MemAvailable:") }

// FXTexBudgetBytes returns the hard resident RAM budget (in bytes) for live GPU FX surfaces on
// this device.
func FXTexBudgetBytes() uint64 {
	memBudgetOnce.Do(func() {
		memTotalKBVal = readMemTotalKB()
		memBudgetVal = budgetForMemTotalKB(memTotalKBVal)
	})
	return memBudgetVal
}

// sampleMemPressureLocked lazily checks /proc/meminfo MemAvailable under allocation pressure
// with 25% hysteresis so tight 512 MB–1 GB boards evict optional caches before OOM.
func (d *Display) sampleMemPressureLocked() bool {
	if d.fx.budgetOverride > 0 {
		return false // deterministic override in unit tests
	}
	now := time.Now()
	if !d.fx.memAvailAt.IsZero() && now.Sub(d.fx.memAvailAt) < memAvailSampleEvery {
		return d.fx.underPressure
	}
	avail := readMemAvailableKB() * 1024
	d.fx.memAvailAt = now
	if avail == 0 {
		return false
	}
	d.fx.memAvailBytes = avail
	_ = FXTexBudgetBytes()
	low := memAvailFloorKB(memTotalKBVal)
	if d.fx.underPressure {
		// Leave pressure only once MemAvailable recovers 25% above the low-water mark.
		if avail >= low+low/4 {
			d.fx.underPressure = false
		}
	} else if avail < low {
		d.fx.underPressure = true
	}
	return d.fx.underPressure
}
