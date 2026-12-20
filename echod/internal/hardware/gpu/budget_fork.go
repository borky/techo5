//go:build linux

package gpu

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
)

// ErrSurfaceBudget is returned when allocating an FX texture surface would exceed the device's
// /proc/meminfo-derived GPU surface RAM budget. Callers should degrade gracefully (e.g. shrink
// buffer or fall back to CPU) rather than risking an OOM kill on 512 MB–1 GB boards.
var ErrSurfaceBudget = errors.New("gpu: FX surface RAM budget exceeded")

const (
	mib = 1024 * 1024

	fxBudget512MB = 18 * mib
	fxBudget1GB   = 28 * mib
	fxBudget2GB   = 48 * mib
)

var (
	memBudgetOnce sync.Once
	memBudgetVal  uint64
)

// budgetForMemTotalKB derives the maximum resident FX surface memory budget from /proc/meminfo's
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

func readMemTotalKB() uint64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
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

// FXTexBudgetBytes returns the hard resident RAM budget (in bytes) for live unpunched GPU FX
// memfd surfaces on this device.
func FXTexBudgetBytes() uint64 {
	memBudgetOnce.Do(func() {
		memBudgetVal = budgetForMemTotalKB(readMemTotalKB())
	})
	return memBudgetVal
}
