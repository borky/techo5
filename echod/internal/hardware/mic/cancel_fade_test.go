package mic

import (
	"math"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/aec"
)

// The call's near-voice check measures the same frame whether or not the listener hears the
// suppressor's delayed output, including the fades at both switches.
func TestSuppressionLeavesNearVoiceAlone(t *testing.T) {
	plain := &Source{cancel: newCanceller()}
	switched := &Source{cancel: newCanceller()}
	now := cancelEpoch.Add(time.Second)
	plain.cancel.now = func() time.Time { return now }
	switched.cancel.now = plain.cancel.now
	mic := make([]int16, FrameSamples)
	for n := 0; n < 16; n++ {
		if n == 3 || n == 12 {
			switched.SetSuppressing(n == 3)
		}
		for i := range mic {
			mic[i] = int16(float64(2000+200*n) * math.Sin(2*math.Pi*300*float64(i)/Rate))
		}
		raw := rawFrame(n, true)
		plain.cancel.apply(raw, mic)
		switched.cancel.apply(raw, mic)
		want, got := plain.NearOverEchoInfo(), switched.NearOverEchoInfo()
		if !want.Active || want.OutDBFS <= -120 || got != want {
			t.Fatalf("frame %d: switched %+v, plain %+v", n, got, want)
		}
		now = now.Add(time.Second * FrameSamples / Rate)
	}
}

// The switches into the suppressor's late output and back out of it fade rather than step: a run's
// first block starts where the microphone is and fades into the suppressor's silence, and the block a
// run ends on is the microphone again, faded in from what was still in flight.
func TestCancellerFadesAtTheSwitches(t *testing.T) {
	c := newCanceller()
	c.suppressing = true
	mic := make([]int16, FrameSamples)
	for i := range mic {
		mic[i] = int16(4000 * math.Sin(2*math.Pi*300*float64(i)/Rate))
	}

	first := c.apply(rawFrame(0, true), mic)
	if first == nil {
		t.Fatal("a playing block was not canceled")
	}
	// Sample 100, well into the fade: the microphone, a little faded.
	if want := float64(mic[100]) * (1 - 100.0/switchFade); first[0] != mic[0] || math.Abs(float64(first[100])-want) > 3 {
		t.Errorf("a run's first block starts at %d and is %d at sample 100, want the microphone's %d and about %.0f",
			first[0], first[100], mic[0], want)
	}
	for i := switchFade; i < len(first); i++ {
		if first[i] < -2 || first[i] > 2 {
			t.Fatalf("sample %d of the first block is %d: past the fade it is the suppressor's silence", i, first[i])
		}
	}

	// Play on, then stop, and wait out the hold.
	for n := 1; n < 20; n++ {
		c.apply(rawFrame(n, true), mic)
	}
	var last []int16
	for n := 20; n < 20+Rate/FrameSamples+3; n++ {
		if out := c.apply(rawFrame(n, false), mic); out != nil {
			last = out
		}
	}
	if c.active.Load() {
		t.Fatal("the run did not end")
	}
	for i := switchFade; i < len(last); i++ {
		if last[i] != mic[i] {
			t.Fatalf("sample %d of the run's last block is %d, want the microphone's %d", i, last[i], mic[i])
		}
	}
	if !c.starting {
		t.Error("after the run the suppressor was not set to fade into the next one")
	}
}

// Off, which is the default, the suppressor is not in the path: a run's first block is the filter's
// output from its first sample. Turned off in the middle of a run, the next block fades from what it
// still held into the filter's output, and the one after is the filter's alone.
func TestSuppressorOffIsTheFilterAlone(t *testing.T) {
	src := &Source{cancel: newCanceller()}
	c := src.cancel
	if src.Suppressing() {
		t.Fatal("the suppressor is on by default")
	}
	mic := make([]int16, FrameSamples)
	for i := range mic {
		mic[i] = int16(4000 * math.Sin(2*math.Pi*300*float64(i)/Rate))
	}
	first := c.apply(rawFrame(0, true), mic)
	if first == nil || first[switchFade+10] == 0 {
		t.Fatal("with the suppressor off, a run's first block is silence past the fade: it ran")
	}

	src.SetSuppressing(true)
	for n := 1; n < 20; n++ {
		c.apply(rawFrame(n, true), mic)
	}
	src.SetSuppressing(false)
	if !c.stopping {
		t.Fatal("turned off during a run, it was not set to fade out")
	}
	c.apply(rawFrame(20, true), mic)
	if c.stopping {
		t.Error("the fade out did not happen on the next block")
	}
	// The block after is the filter's own output, undelayed: the same as a canceller that never
	// suppressed, fed the same blocks.
	plain := newCanceller()
	for n := 0; n <= 21; n++ {
		want := plain.apply(rawFrame(n, true), mic)
		if n == 21 {
			got := c.apply(rawFrame(n, true), mic)
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("sample %d after turning it off is %d, the filter alone gives %d", i, got[i], want[i])
				}
			}
		}
	}
}

// sine300 is a block of a 300 Hz tone, the microphone in these tests.
func sine300() []int16 {
	mic := make([]int16, FrameSamples)
	for i := range mic {
		mic[i] = int16(4000 * math.Sin(2*math.Pi*300*float64(i)/Rate))
	}
	return mic
}

// Turned off on a run's last block, the run still ends faded out of what the suppressor held, and the
// next run is the filter's output from its first sample, not faded in from silence.
func TestSuppressorTurnedOffAsARunEnds(t *testing.T) {
	src := &Source{cancel: newCanceller()}
	c, plain := src.cancel, newCanceller()
	mic := sine300()
	src.SetSuppressing(true)
	n := 0
	for ; n < 20; n++ {
		c.apply(rawFrame(n, true), mic)
		plain.apply(rawFrame(n, true), mic)
	}
	// Wait out the hold to the block the run ends on, and turn it off just before.
	for ; c.hold > 0; n++ {
		c.apply(rawFrame(n, false), mic)
		plain.apply(rawFrame(n, false), mic)
	}
	src.SetSuppressing(false)
	last := c.apply(rawFrame(n, false), mic)
	plain.apply(rawFrame(n, false), mic)
	n++
	if c.active.Load() || last == nil {
		t.Fatal("the run did not end on the block expected, faded out")
	}
	if c.stopping {
		t.Error("a fade out was left waiting after the run ended")
	}
	got, want := c.apply(rawFrame(n, true), mic), plain.apply(rawFrame(n, true), mic)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sample %d of the next run is %d, the filter alone gives %d", i, got[i], want[i])
		}
	}
}

// Turned off where it was never in the path (no run going), nothing is left to fade out of.
func TestSuppressorTurnedOffOutsideARunLeavesNoFade(t *testing.T) {
	src := &Source{cancel: newCanceller()}
	src.SetSuppressing(true)
	src.SetSuppressing(false)
	if src.cancel.stopping {
		t.Error("turned off with no run going, a fade out was left waiting")
	}
}

// Turned on in the middle of a run, the block before was the filter's output, so the suppressor fades
// in from that rather than from the microphone, which still holds the echo.
func TestSuppressorTurnedOnInARunFadesFromTheFilter(t *testing.T) {
	src := &Source{cancel: newCanceller()}
	c, plain := src.cancel, newCanceller()
	mic := sine300()
	for n := 0; n < 10; n++ {
		c.apply(rawFrame(n, true), mic)
		plain.apply(rawFrame(n, true), mic)
	}
	src.SetSuppressing(true)
	got, want := c.apply(rawFrame(10, true), mic), plain.apply(rawFrame(10, true), mic)
	if got[0] != want[0] || got[0] == mic[0] {
		t.Errorf("turned on in a run, the first sample is %d: the filter gives %d, the microphone %d", got[0], want[0], mic[0])
	}
}

// Canceling turned off in a run and on again with nothing playing hands back the mix as it is: no
// fade out of what the suppressor held when it was turned off.
func TestCancelingTurnedOffInARunLeavesNoStaleFade(t *testing.T) {
	src := &Source{cancel: newCanceller(), canceling: true}
	c := src.cancel
	mic := sine300()
	src.SetSuppressing(true)
	for n := 0; n < 20; n++ {
		c.apply(rawFrame(n, true), mic)
	}
	src.SetCanceling(false)
	src.SetCanceling(true)
	if c.active.Load() {
		t.Fatal("the run was still going after canceling was turned off")
	}
	if out := c.apply(rawFrame(20, false), mic); out != nil {
		t.Error("with nothing playing, turning canceling back on handed back a faded block")
	}
}

// Turned on just before the hold tail ends, the suppressor has held nothing yet: the run ends without
// a block faded from its zeros.
func TestSuppressorTurnedOnAsARunEndsDoesNotFadeFromZeros(t *testing.T) {
	src := &Source{cancel: newCanceller()}
	c := src.cancel
	mic := sine300()
	n := 0
	for ; n < 20; n++ {
		c.apply(rawFrame(n, true), mic)
	}
	for ; c.hold > 0; n++ {
		c.apply(rawFrame(n, false), mic)
	}
	src.SetSuppressing(true)
	out := c.apply(rawFrame(n, false), mic)
	if c.active.Load() {
		t.Fatal("the run did not end on the block expected")
	}
	if out != nil {
		t.Errorf("the run's last block starts at %d and the microphone at %d: faded from nothing", out[0], mic[0])
	}
}

// Turned on and off again in a run before a block passed, the suppressor was never heard: the next
// block is the filter's own, with no fade out of its zeros.
func TestSuppressorTurnedOnAndOffInARunDoesNotFadeFromZeros(t *testing.T) {
	src := &Source{cancel: newCanceller()}
	c, plain := src.cancel, newCanceller()
	mic := sine300()
	for n := 0; n < 10; n++ {
		c.apply(rawFrame(n, true), mic)
		plain.apply(rawFrame(n, true), mic)
	}
	src.SetSuppressing(true)
	src.SetSuppressing(false)
	if c.stopping {
		t.Error("a fade out was left waiting for a suppressor that never ran")
	}
	got, want := c.apply(rawFrame(10, true), mic), plain.apply(rawFrame(10, true), mic)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sample %d is %d, the filter alone gives %d", i, got[i], want[i])
		}
	}
}

// The same on the hold tail's final block: the run ends without a block faded from zeros.
func TestSuppressorTurnedOnAndOffAsARunEndsDoesNotFadeFromZeros(t *testing.T) {
	src := &Source{cancel: newCanceller()}
	c := src.cancel
	mic := sine300()
	n := 0
	for ; n < 20; n++ {
		c.apply(rawFrame(n, true), mic)
	}
	for ; c.hold > 0; n++ {
		c.apply(rawFrame(n, false), mic)
	}
	src.SetSuppressing(true)
	src.SetSuppressing(false)
	out := c.apply(rawFrame(n, false), mic)
	if c.active.Load() {
		t.Fatal("the run did not end on the block expected")
	}
	if out != nil {
		t.Errorf("the run's last block starts at %d and the microphone at %d: faded from nothing", out[0], mic[0])
	}
}

// When the filter makes audio louder than the microphone while the residual suppressor is on,
// louder.fix runs on the time-aligned filter output before the suppressor: a bursty mic signal
// survives at near-unity gain shifted by exactly aec.SuppressorDelay (40 ms) — silent during the
// 40 ms after a burst starts, loud during the 40 ms after it ends — and turning the suppressor off
// mid-run fades smoothly without a step discontinuity.
func TestLouderGuardRunsBeforeSuppressor(t *testing.T) {
	r := newChimeRoom(t, false, 6)
	src := &Source{cancel: r.c}
	src.SetSuppressing(true)
	// Converge on a loud echo path, then freeze adaptation and feed a quiet bursty mic signal
	// directly (without room echo) so the filter's leftover prediction is much louder than the mic.
	r.play(speechLikeFarEnd(6*Rate, -25, 6*Rate, 11), nil)
	r.quiet(time.Second)
	r.c.adapting.Store(false)

	const (
		delay          = aec.SuppressorDelay // 640 samples (40 ms at 16 kHz)
		burstStart     = 10 * FrameSamples   // 200 ms into run (after louder guard has latched; 20 ms/frame)
		burstLen       = 6 * FrameSamples    // 120 ms tone burst (frames 10..15)
		burstEnd       = burstStart + burstLen
		stopBurstStart = 24 * FrameSamples // second burst after clean silent gap (frames 24..31)
		stopFrame      = 28                // turn suppressor off inside steady second burst
		totalN         = 32 * FrameSamples // 640 ms total
		toneHz         = 312.5             // 12.5 cycles per 40 ms -> exact antiphase vs undelayed mic
	)
	far := speechLikeFarEnd(totalN, -15, totalN, 99)
	allIn := make([]int16, totalN)
	for i := burstStart; i < burstEnd; i++ {
		allIn[i] = int16(300 * math.Sin(2*math.Pi*toneHz*float64(i)/Rate))
	}
	for i := stopBurstStart; i < totalN; i++ {
		allIn[i] = int16(300 * math.Sin(2*math.Pi*toneHz*float64(i)/Rate))
	}

	frameBytes := Channels * Bits / 8
	raw := make([]byte, FrameSamples*frameBytes)
	allOut := make([]int16, totalN)
	var prevEnd, fadeStart int16
	totalFrames := totalN / FrameSamples
	for f := 0; f < totalFrames; f++ {
		seg := far[f*FrameSamples : (f+1)*FrameSamples]
		clear(raw)
		for i := range FrameSamples {
			putS24LE3(raw[i*frameBytes+RefFirst*3:], int32(seg[i])<<8)
		}
		in := make([]int16, FrameSamples)
		copy(in, allIn[f*FrameSamples:(f+1)*FrameSamples])
		out := r.c.apply(raw, in)
		if out == nil {
			t.Fatalf("frame %d: expected canceled output while far-end plays", f)
		}
		copy(allOut[f*FrameSamples:(f+1)*FrameSamples], out)
		if f == stopFrame {
			prevEnd = out[len(out)-1]
			src.SetSuppressing(false)
			if !r.c.stopping {
				t.Fatal("turning suppressor off during louder pass-through did not arm stopping fade")
			}
		} else if f == stopFrame+1 {
			fadeStart = out[0]
			if r.c.stopping {
				t.Fatal("stopping fade did not complete on the next frame")
			}
		}
	}
	if r.c.louder.frames == 0 {
		t.Fatal("louder guard did not trigger on mismatched filter")
	}

	// 1. Immediately after burstStart (before aec.SuppressorDelay has elapsed), the delayed input
	// is still silent: running louder.fix after sup.Process would leak the current burst here.
	preBurst := allOut[burstStart : burstStart+delay-160]
	if rms := math.Sqrt(meanSquare(preBurst)); rms > 25 {
		t.Errorf("pre-delay window RMS = %.1f, want <= 25 (current burst leaked ahead of suppressor delay)", rms)
	}

	// 2. Inside the delayed burst window, output matches the mic shifted by aec.SuppressorDelay at
	// near-unity gain and phase.
	midStart, midEnd := burstStart+delay+160, burstEnd
	var diffSq, refSq float64
	for i := midStart; i < midEnd; i++ {
		d := float64(allOut[i]) - float64(allIn[i-delay])
		diffSq += d * d
		v := float64(allIn[i-delay])
		refSq += v * v
	}
	relErr := math.Sqrt(diffSq / refSq)
	if relErr > 0.20 {
		t.Errorf("delayed burst relative error = %.3f, want <= 0.20", relErr)
	}

	// 3. Immediately after burstEnd (while input is back to 0 but delayed burst is still in flight),
	// output must still carry the delayed burst: running louder.fix after sup.Process would zero it.
	postBurst := allOut[burstEnd+160 : burstEnd+delay-80]
	refBurstRMS := math.Sqrt(meanSquare(allIn[burstStart : burstStart+FrameSamples]))
	if rms := math.Sqrt(meanSquare(postBurst)); rms < 0.70*refBurstRMS {
		t.Errorf("post-burst delayed tail RMS = %.1f, want >= %.1f (delayed tail clobbered)", rms, 0.70*refBurstRMS)
	}

	// 4. Turning the suppressor off mid-run joins smoothly at the boundary of the stopping fade.
	if step := math.Abs(float64(fadeStart) - float64(prevEnd)); step > 80 {
		t.Errorf("stop-fade boundary jump = %.0f (prev=%d, next=%d), want <= 80", step, prevEnd, fadeStart)
	}
}
