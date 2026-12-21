//go:build !dot

package presence

import (
	"bytes"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
)

// Each look the detector passes over is counted by why: the whole picture swinging, too bright, and
// compared looks by how much moved.
func TestLooksPassedOverAreCountedByKind(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	var d detector
	var p passStats
	at := time.Unix(1000, 0)
	take := func(g []uint8) {
		d.step(g)
		p.add(at, d.last, d.last.kind == lookCounted && d.last.patch >= d.need())
		at = at.Add(500 * time.Millisecond)
	}
	take(room(r, -1, 0)) // nothing to compare with
	for range 10 {
		take(room(r, -1, 0))
	}
	take(room(r, -1, 80)) // a light switched on
	glary := make([]uint8, gridW*gridH)
	for i := range glary {
		glary[i] = 240
	}
	take(glary) // the swing to it
	take(glary) // and too bright
	take(room(r, -1, 0))

	if p.looks != 15 || p.counted != 10 || p.swing != 3 || p.bright != 1 {
		t.Errorf("looks %d, counted %d, swing %d, bright %d; want 15, 10, 3, 1",
			p.looks, p.counted, p.swing, p.bright)
	}
	if p.moved != 0 || p.peak >= d.need()/2 {
		t.Errorf("a still room: moved %d, peak %d; want 0 and under half of %d", p.moved, p.peak, d.need())
	}
	if p.worth(d.need()) {
		t.Error("four looks passed over and nothing moving is not worth a line")
	}

	// Somebody walking in: the patch that moved is the peak.
	for i := range 3 {
		take(room(r, 2+i*4, 0))
	}
	if p.peak < d.need() || p.moved == 0 || !p.worth(d.need()) {
		t.Errorf("somebody walking: peak %d, moved %d (need %d); want the peak at need and a line",
			p.peak, p.moved, d.need())
	}
}

// Hushed frames come at the camera's rate, up to eight a second with gestures on, and are counted at
// the room's.
func TestHushedFramesAreCountedAtTheRoomsRate(t *testing.T) {
	var p passStats
	at := time.Unix(1000, 0)
	for range 16 { // two seconds at eight a second
		p.hush(at)
		at = at.Add(125 * time.Millisecond)
	}
	if p.hushed < 4 || p.hushed > 5 {
		t.Errorf("hushed %d over two seconds; want 4 or 5", p.hushed)
	}
}

// A minute is summed up once it is over and not before, one line a minute at most, and a minute with
// nothing to explain says nothing.
func TestPassedOverIsSaidAtMostOnceAMinute(t *testing.T) {
	var p passStats
	start := time.Unix(1000, 0)
	lines := 0
	// Ten minutes of a look every half second, the picture swinging in one of five.
	for i := range 1200 {
		at := start.Add(time.Duration(i) * 500 * time.Millisecond)
		l := look{kind: lookCounted, patch: 3}
		if i%5 == 0 {
			l = look{kind: lookSwing}
		}
		p.add(at, l, false)
		if i%2 == 1 { // the second's tick
			if s, worth := p.due(at, defaultPatch); worth {
				lines++
				if s.swing < 20 || s.looks < 110 {
					t.Errorf("line %d: swing %d of %d looks; want a minute's", lines, s.swing, s.looks)
				}
			}
		}
	}
	if lines < 9 || lines > 10 {
		t.Errorf("%d lines over ten minutes; want one a minute", lines)
	}

	// A still room: no line, minute after minute.
	p.reset()
	for i := range 1200 {
		at := start.Add(time.Duration(i) * 500 * time.Millisecond)
		p.add(at, look{kind: lookCounted, patch: 2}, false)
		if _, worth := p.due(at, defaultPatch); worth {
			t.Fatalf("look %d: a still room said something", i)
		}
	}
}

// Through the feature: a minute of the picture swinging while nobody is near is one line with the
// count, and nothing is said once somebody is.
func TestPassedOverLine(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	if err := config.Set().Presence().On(true); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	r := rand.New(rand.NewPCG(7, 8))
	f := Get()
	f.mu.Lock()
	f.det, f.skip, f.present, f.lastRoom, f.hushUntil = newDetector(50), 0, false, time.Time{}, time.Time{}
	f.passed.reset()
	f.mu.Unlock()
	start := time.Now()
	for i := range 150 { // 75 seconds
		at := start.Add(time.Duration(i) * 500 * time.Millisecond)
		light := 0
		if i%4 == 0 {
			light = 80
		}
		f.take(room(r, -1, light), at)
		if i%2 == 1 {
			f.expire(at)
		}
	}
	out := buf.String()
	if n := strings.Count(out, "presence: passing over looks"); n != 1 {
		t.Fatalf("%d lines in 75 seconds; want 1:\n%s", n, out)
	}
	for _, want := range []string{"need=20", "bar=25", "bright=0", "hushed=0"} {
		if !strings.Contains(out, want) {
			t.Errorf("the line has no %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "swing=0 ") {
		t.Errorf("the line counts no swing:\n%s", out)
	}
}

// Worth-logging minutes roll up into one persistent summary every passRollupEvery, and reset when
// somebody comes near.
func TestPassedOverSummaryRollsUpOverFifteenMinutes(t *testing.T) {
	var r passRollup
	start := time.Unix(1000, 0)
	for m := range 14 {
		at := start.Add(time.Duration(m) * time.Minute)
		r.add(at.Add(time.Minute), passStats{
			from: at, looks: 120, counted: 100, swing: 20, peak: 5 + m, glare: 2,
		})
		if _, due := r.due(at.Add(time.Minute)); due {
			t.Fatalf("minute %d emitted rollup before %v", m, passRollupEvery)
		}
	}
	at14 := start.Add(14 * time.Minute)
	r.add(at14.Add(time.Minute), passStats{
		from: at14, looks: 120, counted: 100, swing: 20, peak: 30, glare: 4,
	})
	got, due := r.due(start.Add(passRollupEvery))
	if !due {
		t.Fatal("expected rollup summary at 15 minutes")
	}
	if got.minutes != 15 || got.looks != 1800 || got.swing != 300 || got.peak != 30 || got.glare != 4 {
		t.Errorf("rollup = %+v, want minutes=15 looks=1800 swing=300 peak=30 glare=4", got)
	}
	if _, again := r.due(start.Add(2 * passRollupEvery)); again {
		t.Error("empty rollup emitted again after reset")
	}

	// Sparse activity: a single worth-logging minute followed by 14 quiet minutes emits one rollup.
	r.add(start.Add(time.Minute), passStats{from: start, looks: 120, counted: 100, swing: 15, peak: 8})
	got, due = r.due(start.Add(passRollupEvery))
	if !due || got.minutes != 1 || got.swing != 15 {
		t.Errorf("sparse rollup = %+v (due=%v), want minutes=1 swing=15", got, due)
	}

	// Integration: somebody coming near clears passedRollup so nothing emits afterwards.
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	if err := config.Set().Presence().On(true); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	f := Get()
	f.mu.Lock()
	f.det, f.skip, f.present, f.lastRoom, f.hushUntil = newDetector(50), 0, false, time.Time{}, time.Time{}
	f.passed.reset()
	f.passedRollup.reset()
	f.passedRollup.add(start.Add(time.Minute), passStats{from: start, looks: 120, swing: 25})
	f.mu.Unlock()

	rng := rand.New(rand.NewPCG(9, 10))
	f.take(room(rng, -1, 0), start.Add(2*time.Minute))
	for i := range 5 {
		f.take(room(rng, 2+i*4, 0), start.Add(2*time.Minute+time.Duration(i+1)*500*time.Millisecond))
	}
	f.expire(start.Add(passRollupEvery + 5*time.Minute))
	if strings.Contains(buf.String(), "presence: passing over summary") {
		t.Fatalf("rollup was not cleared when somebody came near:\n%s", buf.String())
	}
}
