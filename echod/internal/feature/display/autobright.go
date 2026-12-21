//go:build !dot

package display

import (
	"context"
	"math"
	"time"
)

// settleEvery is how often the backlight checks low-rate transitions (sunrise, critical light,
// dimHold expiry) while settled. rampEvery (~30 Hz) is the smooth stepping cadence while an
// auto-brightness or idle-dim glide is actively moving toward its target; once settled, the loop
// returns immediately to settleEvery with zero backlight writes.
const (
	settleEvery   = 500 * time.Millisecond
	rampEvery     = 33 * time.Millisecond
	autoMaxStepDt = 150 * time.Millisecond
	// Perceptual time constants in sqrt(level) space: slightly faster brightening (~1.2 s to 95%)
	// than dimming (~1.5 s to 95%) so transitions glide 1 hardware step at a time in dim rooms
	// while converging cleanly within ~2-2.5 s at 30 Hz.
	autoTauUp     = 0.40
	autoTauDown   = 0.50
	autoSettleEps = 0.2
)

// stepAutoLevel advances cur toward target over dt using exponential easing in perceptual
// sqrt(level) space so low-light changes glide gently without visible staircase jumps.
// Passing dt <= 0 makes zero change (preventing rapid sensor callbacks from over-stepping).
func stepAutoLevel(cur, target float64, dt time.Duration) (next float64, settled bool) {
	if math.Abs(target-cur) < autoSettleEps {
		return target, true
	}
	if dt <= 0 {
		return cur, false
	}
	if dt > autoMaxStepDt {
		dt = autoMaxStepDt
	}
	tau := autoTauDown
	if target > cur {
		tau = autoTauUp
	}
	pCur := math.Sqrt(max(cur, 0))
	pTgt := math.Sqrt(max(target, 0))
	alpha := 1 - math.Exp(-dt.Seconds()/tau)
	pNext := pCur + (pTgt-pCur)*alpha
	next = pNext * pNext
	if target > cur && next > target {
		next = target
	} else if target < cur && next < target {
		next = target
	}
	if math.Abs(target-next) < autoSettleEps {
		return target, true
	}
	return next, false
}

// rampingLight reports whether a smooth 30 Hz backlight glide is currently in progress.
func (d *Display) rampingLight() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return (d.autoOn || d.idleDimmed) && d.on && !d.settled
}

// settle keeps auto-brightness moving smoothly at 30 Hz while ramping and checks low-rate
// light transitions every settleEvery while settled, until ctx is canceled.
func (d *Display) settle(ctx context.Context) {
	wake := make(chan struct{}, 1)
	d.mu.Lock()
	d.lightWake = wake
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		if d.lightWake == wake {
			d.lightWake = nil
		}
		d.mu.Unlock()
	}()

	wait := settleEvery
	if d.rampingLight() {
		wait = rampEvery
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			d.settleStep()
		case <-wake:
		}
		next := settleEvery
		if d.rampingLight() {
			next = rampEvery
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(next)
	}
}

// settleStep takes one smoothed step toward the room's level, if the backlight is not there yet.
//
// It also drives the light before an alarm, whose level is a matter of the time rather than of the
// room: nothing else relights while it rises, so without this the panel stayed where the sunrise
// started until the alarm. And once more as it ends, back to the room's level.
func (d *Display) settleStep() {
	rising := d.wakeLight(time.Now()) > 0
	d.mu.Lock()
	rising = rising && d.on
	ended := d.sunriseLit && !rising
	d.sunriseLit = rising
	// Dim after idle fades down the same way, auto-brightness or not (idle_dim_show.go).
	// A darker room being held (luxHold) keeps it going too, so the hold ends without a new reading.
	due := (d.autoOn || d.idleDimmed) && d.on && (!d.settled || d.dimLux.waiting())
	// A critical notification's light climbs and comes back the same way (notify_buttons.go).
	critical := d.on && d.crit.moving()
	d.mu.Unlock()
	switch {
	case rising || ended || critical:
		d.relight(true)
	case due:
		d.relightRamp()
	}
}
