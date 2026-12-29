//go:build !dot && !panel

package screen

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTheBacklightTopIsReadFromTheDriver(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		name, content string
		want          int
	}{
		{"the Skylight's interpolated table", "235\n", 235},
		{"a plain number", "1023", 1023},
		{"zero is not a top", "0\n", 99},
		{"a negative number", "-5", 99},
		{"garbage", "max\n", 99},
	} {
		p := filepath.Join(dir, "max_brightness")
		if err := os.WriteFile(p, []byte(c.content), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := readTop(p, 99); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	if got := readTop(filepath.Join(dir, "missing"), 99); got != 99 {
		t.Errorf("a missing node: %d, want the fallback", got)
	}
}

func TestSetBacklightFloatFractional10Bit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "brightness")
	if err := os.WriteFile(p, []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}
	prevBoard := boardBacklight
	prevOff := backlightOff
	boardBacklight = func() (string, int, bool) { return p, 1023, true }
	backlightOff = false
	t.Cleanup(func() {
		boardBacklight = prevBoard
		backlightOff = prevOff
	})

	readRaw := func() int {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		v, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			t.Fatalf("parse raw %q: %v", string(b), err)
		}
		return v
	}

	// Sub-integer levels in 0..255 must map to distinct raw 10-bit PWM steps instead of quantizing.
	want := map[float64]int{
		10.0:  40,
		10.25: 41,
		10.50: 42,
		10.75: 43,
		0.0:   0,
		-5.0:  0,
		300.0: 1023,
	}
	for lvl, w := range want {
		if err := SetBacklightFloat(lvl); err != nil {
			t.Fatalf("SetBacklightFloat(%v): %v", lvl, err)
		}
		if got := readRaw(); got != w {
			t.Errorf("SetBacklightFloat(%v) wrote raw %d, want %d", lvl, got, w)
		}
	}
	if err := SetBacklightFloat(math.NaN()); err != nil {
		t.Fatalf("SetBacklightFloat(NaN): %v", err)
	}
	if got := readRaw(); got != 0 {
		t.Errorf("SetBacklightFloat(NaN) wrote raw %d, want 0", got)
	}
}

func TestSetBacklightFullFromOffPulsesTopAfterZero(t *testing.T) {
	p := filepath.Join(t.TempDir(), "brightness")
	if err := os.WriteFile(p, []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}
	prevBoard := boardBacklight
	prevOff := backlightOff
	prevFull := backlightFullFromOff
	prevWait := fullFirst
	boardBacklight = func() (string, int, bool) { return p, 1023, true }
	backlightOff = false
	backlightFullFromOff = func() bool { return true }
	fullFirst = 0
	t.Cleanup(func() {
		boardBacklight = prevBoard
		backlightOff = prevOff
		backlightFullFromOff = prevFull
		fullFirst = prevWait
	})

	// Turn screen off (writes 0, sets backlightOff = true).
	if err := SetBacklightFloat(0); err != nil {
		t.Fatalf("SetBacklightFloat(0): %v", err)
	}
	if !backlightOff {
		t.Fatal("expected backlightOff = true after writing 0")
	}
	// Watch the file while waking to verify full (1023) is written before target (300).
	seenTop := false
	fullFirst = 15 * time.Millisecond
	done := make(chan struct{})
	go func() {
		defer close(done)
		deadline := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) == "1023" {
				seenTop = true
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if err := SetBacklightFloat(75); err != nil {
		t.Fatalf("SetBacklightFloat(75): %v", err)
	}
	<-done
	if !seenTop {
		t.Fatal("expected wake from 0 to pulse full PWM (1023) before landing on target level")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if got != 301 {
		t.Fatalf("final raw brightness after wake = %d, want 301", got)
	}
	if backlightOff {
		t.Fatal("expected backlightOff = false after non-zero wake")
	}
}
