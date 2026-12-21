//go:build !dot

package display

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
)

// A change in the room's light arrives as one reading, or a few while it settles, and then the sensor
// goes quiet: the input layer drops a value equal to the last, so a steady room sends nothing. Each
// reading moves the backlight only part of the way, so it has to keep moving between readings, or it
// is left short of the room's level until something else relights the screen - which is what the
// auto-brightness switch and the brightness arrows were doing.
func TestAutoBrightnessFinishesWithoutMoreReadings(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "config.json"))

	d := &Display{on: true, autoOn: true, ceiling: 100}
	d.relight(true)
	d.mu.Lock()
	target := d.level
	d.level = 1 // where the backlight stood before the room changed
	d.mu.Unlock()

	d.relight(false) // the one reading the change sent
	d.mu.Lock()
	partway := d.level
	d.mu.Unlock()
	if math.Abs(target-partway) < 1 {
		t.Fatalf("one reading took the backlight to %.1f, all the way to %.1f: nothing left to test", partway, target)
	}

	for range 100 {
		d.settleStep()
	}
	d.mu.Lock()
	got := d.level
	d.mu.Unlock()
	if math.Abs(target-got) > 0.5 {
		t.Fatalf("with no more readings the backlight stopped at %.1f of %.1f (it was %.1f after the reading)", got, target, partway)
	}
}

// Close enough is the target itself: the settled backlight is the room's level, not the step under it
// that smoothing alone stops on.
func TestSettleLandsOnTheTarget(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "config.json"))

	d := &Display{on: true, autoOn: true, ceiling: 100}
	d.relight(true)
	d.mu.Lock()
	target := d.level
	d.level = 1
	d.mu.Unlock()
	d.relight(false) // the one reading the change sent
	for range 100 {
		d.settleStep()
	}
	d.mu.Lock()
	got, settled := d.level, d.settled
	d.mu.Unlock()
	if got != target || !settled {
		t.Fatalf("settled=%t at %.3f, want exactly %.3f", settled, got, target)
	}
}

// A non-setting jump (such as undimming after idle) keeps the dimLux hold so a hand shading the
// light sensor does not drop the panel straight to the dark-room level, whereas a setting change
// (relightNow) or the panel turning off and back on resets the hold and follows the room at once.
func TestRelightJumpKeepsLuxHoldUntilSettingOrPowerChange(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "config.json"))
	if err := config.Set().Screen().Night(nightNever); err != nil {
		t.Fatal(err)
	}
	lux := 300.0
	oldLux := roomLux
	roomLux = func() (float64, bool) { return lux, true }
	t.Cleanup(func() { roomLux = oldLux })

	d := &Display{on: true, autoOn: true, ceiling: 100}
	d.relightNow()
	d.mu.Lock()
	bright := d.level
	d.mu.Unlock()

	// Hand shades the sensor: relight(true) jumps to target without clearing the 3 s hold.
	lux = 1.0
	d.relight(true)
	d.mu.Lock()
	held, waiting := d.level, d.dimLux.waiting()
	d.mu.Unlock()
	if held != bright || !waiting {
		t.Fatalf("after shaded relight(true): level=%.1f waiting=%v, want %.1f held and waiting", held, waiting, bright)
	}

	// A setting change (relightNow) resets the hold and follows the current room reading immediately.
	d.relightNow()
	d.mu.Lock()
	dark, waiting := d.level, d.dimLux.waiting()
	d.mu.Unlock()
	if dark >= bright || waiting {
		t.Fatalf("after relightNow: level=%.1f waiting=%v, want under %.1f and not waiting", dark, waiting, bright)
	}

	// Turning the panel off clears the hold so coming back on starts fresh from the room as it is.
	lux = 300.0
	d.relightNow()
	d.mu.Lock()
	d.on = false
	d.mu.Unlock()
	d.relight(false)
	lux = 1.0
	d.mu.Lock()
	d.on = true
	d.mu.Unlock()
	d.relight(true)
	d.mu.Lock()
	woke := d.level
	d.mu.Unlock()
	if woke >= bright {
		t.Fatalf("after turning back on in a dark room: level=%.1f, want under %.1f", woke, bright)
	}
}

// Perceptual sqrt-space stepping glides smoothly without large staircase jumps (especially in low
// light), clamps long pauses, and converges cleanly to exact target within 100 ticks from both ends.
func TestStepAutoLevelPerceptualSmoothness(t *testing.T) {
	// Brightening 10 -> 200: first 33 ms step must be gentle (< 15 levels vs old +48 staircase).
	firstUp, settled := stepAutoLevel(10, 200, rampEvery)
	if settled || firstUp <= 10 || firstUp-10 > 15 {
		t.Fatalf("first brightening step from 10->200 = %.2f (settled=%v), want gentle step in (10, 25]", firstUp, settled)
	}
	// Long pause clamp: 5 s elapsed must be capped to autoMaxStepDt (150 ms).
	paused, _ := stepAutoLevel(10, 200, 5*time.Second)
	capped, _ := stepAutoLevel(10, 200, autoMaxStepDt)
	if paused != capped {
		t.Fatalf("dt clamp mismatch: 5s gave %.3f, want %.3f", paused, capped)
	}
	// Dimming 200 -> 10: every step below level 35 must change by <= 2.5 levels (1-2 PWM steps).
	cur := 200.0
	for i := 0; i < 100; i++ {
		next, done := stepAutoLevel(cur, 10, rampEvery)
		if next > cur || next < 10 {
			t.Fatalf("dimming step %d non-monotonic/overshoot: %.3f -> %.3f", i, cur, next)
		}
		if cur < 35 && cur-next > 2.5 {
			t.Fatalf("dimming step %d too coarse in low light: %.2f -> %.2f (delta %.2f)", i, cur, next, cur-next)
		}
		cur = next
		if done {
			break
		}
	}
	if cur != 10 {
		t.Fatalf("dimming 200->10 did not land on exact 10 within 100 steps (stopped at %.3f)", cur)
	}
	// Extreme endpoints: 1 -> 255 and 255 -> 1 both land cleanly within 100 steps.
	for _, tc := range [][2]float64{{1, 255}, {255, 1}} {
		v := tc[0]
		landed := false
		for i := 0; i < 100; i++ {
			v, landed = stepAutoLevel(v, tc[1], rampEvery)
			if landed {
				break
			}
		}
		if !landed || v != tc[1] {
			t.Fatalf("ramp %.0f->%.0f did not settle within 100 steps (at %.3f, settled=%v)", tc[0], tc[1], v, landed)
		}
	}
}

// A light change wakes d.settle immediately into its 30 Hz ramp instead of waiting 500 ms.
func TestSettleWakesImmediatelyTo30HzRamp(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "config.json"))
	if err := config.Set().Screen().Night(nightNever); err != nil {
		t.Fatal(err)
	}
	lux := 400.0
	oldLux := roomLux
	roomLux = func() (float64, bool) { return lux, true }
	t.Cleanup(func() { roomLux = oldLux })

	d := &Display{on: true, autoOn: true, ceiling: 100, level: 10, settled: true}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.settle(ctx)
	}()
	// Wait briefly until d.settle registers d.lightWake.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		ready := d.lightWake != nil
		d.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	d.relight(false)
	d.mu.Lock()
	afterOne := d.level
	d.mu.Unlock()

	// Within 260 ms (well under the old 500 ms tick), the 30 Hz ramp must have taken multiple steps.
	time.Sleep(260 * time.Millisecond)
	d.mu.Lock()
	afterRamp := d.level
	d.mu.Unlock()
	cancel()
	<-done

	if afterRamp <= afterOne+20 {
		t.Fatalf("30 Hz ramp did not advance promptly: afterOne=%.1f after260ms=%.1f", afterOne, afterRamp)
	}
}

// Rapid ambient sensor callbacks during an active ramp must advance only by actual elapsed time
// (not inject a full 33 ms step per callback).
func TestRapidSensorCallbacksDoNotAccelerateRamp(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "config.json"))
	if err := config.Set().Screen().Night(nightNever); err != nil {
		t.Fatal(err)
	}
	lux := 400.0
	oldLux := roomLux
	roomLux = func() (float64, bool) { return lux, true }
	t.Cleanup(func() { roomLux = oldLux })

	d := &Display{on: true, autoOn: true, ceiling: 100, level: 10, settled: true}
	d.relight(false) // initial wake step from settled
	d.mu.Lock()
	afterFirst := d.level
	d.mu.Unlock()
	for range 12 {
		d.relight(false) // rapid sensor callbacks within ~1 ms
	}
	d.mu.Lock()
	afterBurst := d.level
	d.mu.Unlock()
	if afterBurst-afterFirst > 3.0 {
		t.Fatalf("12 rapid sensor callbacks jumped brightness from %.2f to %.2f (delta %.2f > 3.0)",
			afterFirst, afterBurst, afterBurst-afterFirst)
	}
}
