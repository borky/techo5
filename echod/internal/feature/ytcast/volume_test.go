//go:build !dot && !panel

package ytcast

import (
	"testing"
	"testing/synctest"
	"time"
)

type fakePlayer struct {
	limit, step int
	set, saved  []int
}

func (p *fakePlayer) SetUnsaved(step int) { p.set = append(p.set, step); p.step = step }
func (p *fakePlayer) SaveVolume()         { p.saved = append(p.saved, p.step) }
func (p *fakePlayer) Volume() int         { return p.step }
func (p *fakePlayer) CapRaise(to int) int { return min(to, max(p.limit, p.step)) }

func TestCastVolumeSettlesBeforeSaving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakePlayer{limit: 9}
		var s volumeSaver
		s.set(p, 100)
		if p.step != 9 {
			t.Fatal("night volume exceeded")
		}
		s.set(p, 90)
		time.Sleep(time.Second)
		s.set(p, 12) // 3.6 steps rounds up to four.
		s.set(p, 13)
		time.Sleep(time.Second)
		synctest.Wait()
		// The timer may write the slice after the next advance of the fake clock. Order this
		// read before its callback with the same lock, not just the passage of time.
		s.mu.Lock()
		early := len(p.saved)
		s.mu.Unlock()
		if len(p.set) != 2 || p.step != 4 || early != 0 {
			t.Fatalf("before settling: %+v", p)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(p.saved) != 1 || p.saved[0] != 4 {
			t.Fatalf("settled: %+v", p)
		}
	})
}

func TestCastVolumeFlushUsesCurrentLevel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakePlayer{limit: 30}
		f := &Feature{}
		f.pb.phones = 1
		f.state.KeepPlaying = true
		f.volume.set(p, 50)
		p.step = 3 // A hardware button changed it before disconnect.
		f.phones(0)
		f.endPlayback()
		time.Sleep(saveAfter)
		synctest.Wait()
		if len(p.saved) != 1 || p.saved[0] != 3 {
			t.Fatalf("disconnect: %+v", p)
		}
	})
}

func TestCastReportsMuteWithoutLosingVolume(t *testing.T) {
	got := volumeState(15, true).fields
	if got["muted"] != "true" || got["volume"] != "50" || volumeState(15, false).fields["muted"] != "false" {
		t.Fatal("the phone did not get the actual mute and volume")
	}
}
