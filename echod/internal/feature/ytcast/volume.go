//go:build !dot && !panel

package ytcast

import (
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
)

// saveAfter is how long after the last level it is saved.
const saveAfter = 2 * time.Second

type volumePlayer interface {
	SetUnsaved(step int)
	SaveVolume()
	CapRaise(to int) int
	Volume() int
}

type volumeSaver struct {
	mu      sync.Mutex
	pending *time.Timer  // the save still to come; nil when there is none
	player  volumePlayer // player to act on when flushing
}

// set converts a percent (0..100) to the device's volume steps, applies CapRaise, and schedules a save.
func (s *volumeSaver) set(p volumePlayer, percent int) {
	if percent < 0 || percent > 100 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	step := (percent*media.VolumeSteps + 50) / 100
	step = p.CapRaise(step)
	if step == p.Volume() {
		return // nothing changed
	}
	p.SetUnsaved(step)

	s.player = p
	if s.pending != nil {
		s.pending.Stop()
	}
	// Stop cannot recall a callback already waiting for the lock. Only the last timer saves.
	var timer *time.Timer
	timer = time.AfterFunc(saveAfter, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pending == timer {
			s.saveLocked()
		}
	})
	s.pending = timer
}

// flush stops any pending timer and saves exactly once.
func (s *volumeSaver) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != nil {
		s.pending.Stop()
		s.saveLocked()
	}
}

func (s *volumeSaver) saveLocked() {
	s.player.SaveVolume()
	s.pending, s.player = nil, nil
}
