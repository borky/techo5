package logd

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

func TestPriorityMapsLevels(t *testing.T) {
	cases := []struct {
		level slog.Level
		want  byte
	}{
		{slog.LevelDebug, 3},
		{slog.LevelInfo, 4},
		{slog.LevelWarn, 5},
		{slog.LevelError, 6},
	}
	for _, c := range cases {
		if got := Priority(c.level); got != c.want {
			t.Errorf("Priority(%v) = %d, want %d", c.level, got, c.want)
		}
		if got := Level(c.want); got != c.level {
			t.Errorf("Level(%d) = %v, want %v", c.want, got, c.level)
		}
	}
}

// A warning or an error written to the fallback says so on Warned, for the flush that keeps it
// across a power cut; an ordinary line does not, and a second word while one waits never blocks.
func TestWarnedOnWarningsOnly(t *testing.T) {
	drain := func() bool {
		select {
		case <-Warned():
			return true
		default:
			return false
		}
	}
	drain()

	var buf bytes.Buffer
	log := slog.New(&Handler{fallback: &buf, mu: new(sync.Mutex)})

	log.Info("routine")
	if drain() {
		t.Fatal("an info line asked for a flush")
	}
	log.Warn("first")
	log.Error("second")
	if !drain() {
		t.Fatal("a warning did not ask for a flush")
	}
	if drain() {
		t.Fatal("two words left for one flush")
	}
}

func TestHandleFormatsAttrs(t *testing.T) {
	var buf bytes.Buffer
	h := &Handler{fallback: &buf, mu: new(sync.Mutex)}
	log := slog.New(h)

	log.Info("playback path up", "output", "speaker", "step", 15)

	got := buf.String()
	for _, want := range []string{"I ", "playback path up", "output=speaker", "step=15"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q is missing %q", got, want)
		}
	}
}

// An error carrying spaces has to stay one field, or the log is unparseable.
func TestHandleQuotesValuesWithSpaces(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(&Handler{fallback: &buf, mu: new(sync.Mutex)})

	log.Error("mixer write failed", "control", "HP Driver Gain Volume")

	if got := buf.String(); !strings.Contains(got, `control="HP Driver Gain Volume"`) {
		t.Errorf("output %q did not quote the value", got)
	}
}

func TestDebugIsDropped(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(&Handler{fallback: &buf, mu: new(sync.Mutex)})

	log.Debug("noise")

	if buf.Len() != 0 {
		t.Errorf("debug produced %q, want nothing", buf.String())
	}
}

// Routine high-frequency info chatter stays in the live RAM log and Home Assistant stream without
// writing to the persistent fallback file, while warnings/errors and update-dismissal touches still
// persist and trigger Warned.
func TestSelectiveFallbackPersistence(t *testing.T) {
	drainWarned := func() bool {
		select {
		case <-Warned():
			return true
		default:
			return false
		}
	}
	drainWarned()

	_, follow := Live(0)
	defer follow.Close()

	var buf bytes.Buffer
	log := slog.New(&Handler{fallback: &buf, mu: new(sync.Mutex)})

	log.Info("touch", "gesture", "tap 100,200")
	log.Info("echo cancellation running", "engine", "builtin")
	log.Info("echo cancellation idle", "best_db", 12.0)
	log.Info("mic leveler: echo canceling ended", "gain_db", "3.0")
	log.Info("presence: passing over looks", "looks", 120)

	if buf.Len() != 0 {
		t.Fatalf("routine live-only info lines reached persistent fallback: %q", buf.String())
	}
	if drainWarned() {
		t.Fatal("routine live-only info lines triggered Warned")
	}

	var seen []string
	for range 5 {
		select {
		case e := <-follow.C:
			seen = append(seen, e.Text)
		default:
			t.Fatalf("live RAM follower only got %d lines, want 5", len(seen))
		}
	}
	for _, want := range []string{
		"touch", "echo cancellation running", "echo cancellation idle",
		"mic leveler: echo canceling ended", "presence: passing over looks",
	} {
		found := false
		for _, s := range seen {
			if strings.Contains(s, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("live RAM log missed %q; got %v", want, seen)
		}
	}

	// Update-dialog dismissal (direct or inherited via WithAttrs), rolled-up presence summary, and
	// warnings always persist, and HA Lines() receives routine live-only messages too.
	log.Info("touch", "gesture", "tap 50,50", "update dismissed", true)
	log.With("update dismissed", true).Info("touch", "gesture", "tap 60,60")
	log.Info("presence: passing over summary", "minutes", 15)
	log.Warn("touch", "gesture", "unexpected")

	// Confirm the HA Lines() channel also received routine live-only lines.
	var haLines []string
	for {
		select {
		case l := <-Lines():
			haLines = append(haLines, l.Text)
		default:
			goto drainedHA
		}
	}
drainedHA:
	for _, want := range []string{"echo cancellation running", "presence: passing over looks"} {
		found := false
		for _, s := range haLines {
			if strings.Contains(s, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("HA Lines() stream missed routine line %q", want)
		}
	}

	got := buf.String()
	for _, want := range []string{
		"tap 50,50",
		"tap 60,60",
		"update dismissed=true",
		"presence: passing over summary",
		"W ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("persistent fallback missing %q:\n%s", want, got)
		}
	}
	if !drainWarned() {
		t.Fatal("warning with routine message did not trigger Warned")
	}
}
