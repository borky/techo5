package alarm

import (
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/ring"
)

const (
	// ResumeWithin is how late a ring may still sound when the device comes back. An update's
	// restart at 6:29 must not lose a 6:30 alarm, and a device that crashes while ringing must not
	// scream every time it comes back up either: past this, what fell due is said, not rung.
	ResumeWithin = 2 * time.Minute

	// aliveEvery is how often the device writes down that it is running. The gap it leaves is how
	// long a ring can be taken for missed when it was not, so every ring writes one too.
	aliveEvery = 10 * time.Minute

	// aliveRetryEvery bounds retries after a transient KeepAlive write failure so a failing disk
	// does not hammer the filesystem or spam logs on every scheduler tick.
	aliveRetryEvery = time.Minute
)

// fellDue is a source and the last time it fell due in some window.
type fellDue struct {
	s  source
	at time.Time
}

// latestIn is the last time s fell due in (from, to], and false if it did not. The latest rather
// than every one: a device away for a week missed one 6:30 alarm as far as anybody cares, not seven.
func latestIn(s source, from, to time.Time) (time.Time, bool) {
	var last time.Time
	found := false
	at := from
	// Bounded, since a daily alarm across a long absence steps a day at a time.
	for range 400 {
		t, ok := s.next(at.Add(time.Nanosecond))
		if !ok || t.After(to) {
			break
		}
		last, found, at = t, true, t
	}
	return last, found
}

// splitAway divides what fell due while the device was away into what is recent enough to ring now
// and what was missed. Each source's own durable armedAt constrains its lower bound so a newly
// armed alarm is never scanned against historical moments from before it existed, and can still be
// recovered even if no alive file had been written before a power cut.
func splitAway(sources []source, since, now time.Time) (resume []source, missed []fellDue) {
	for _, s := range sources {
		from := since
		if !s.armedAt.IsZero() && (from.IsZero() || s.armedAt.After(from)) {
			from = s.armedAt
		}
		if from.IsZero() || !from.Before(now) {
			continue
		}
		at, ok := latestIn(s, from.In(now.Location()), now)
		if !ok {
			continue
		}
		if now.Sub(at) <= ResumeWithin {
			resume = append(resume, s)
			continue
		}
		missed = append(missed, fellDue{s, at})
	}
	return resume, missed
}

// overdue is what a forward jump of the clock carried past without ringing: due in (last, now], but
// later than the stale window lets ring. Snoozes are left to pruneSnoozes, which says so itself.
//
// Never from before since, the last moment the device knew it was running, nor before a source's
// own armedAt: a clock that came up behind and then jumped would otherwise call the rings it did
// sound missed.
func overdue(sources []source, last, since, now time.Time) []fellDue {
	base := last
	if since.After(base) {
		base = since
	}
	var out []fellDue
	for _, s := range sources {
		if isSnooze(s) {
			continue
		}
		from := base
		if s.armedAt.After(from) {
			from = s.armedAt
		}
		if !from.Before(now) {
			continue
		}
		if at, ok := latestIn(s, from.In(now.Location()), now); ok && now.Sub(at) > stale {
			out = append(out, fellDue{s, at})
		}
	}
	return out
}

func isSnooze(s source) bool { return strings.HasPrefix(s.key, "snooze:") }

func kind(s source) string {
	if isSnooze(s) {
		return "snooze"
	}
	return "alarm"
}

// away looks at the time the device was not running: what fell due in the last ResumeWithin rings
// now, and anything older is written down as missed. It reports whether it has looked, and whether
// anything was resumed or recorded as missed.
//
// A clock that reads before the last moment the device knew it was running is not trusted yet - a
// device can come up on a clock that is plausible and behind - so it waits for a later one rather
// than look at nothing and never look again.
func (a *Alarms) away(now time.Time) (looked bool, acted bool) {
	since, ok := config.Alive()
	if ok && !since.Before(now) {
		return false, false
	}
	a.editMu.Lock()
	defer a.editMu.Unlock()

	sources := a.sources(now)
	// Whether or not an older alive file exists, if any armed source carries a durable ArmedAt
	// ahead of now, the clock is still behind when the user armed it (e.g. a plausible pre-NTP
	// startup clock after a power cut between state.json and alive). Wait for NTP, bounded by
	// Run()'s 1-hour fallback for genuinely wrong persisted timestamps.
	for _, s := range sources {
		if s.armedAt.After(now) {
			return false, false
		}
	}
	if ok {
		a.since = since
	}
	resume, missed := splitAway(sources, since, now)
	for _, m := range missed {
		// A snooze is left to pruneSnoozes, which says so itself, or it would be said twice.
		if !isSnooze(m.s) {
			a.missed(m)
			acted = true
		}
	}
	for _, s := range resume {
		slog.Info("ringing what fell due while the device was away", "key", s.key)
		a.fire(s, now)
		acted = true
	}
	return true, acted
}

// missed writes down a ring that never sounded, and turns off a one-off alarm the way ringing it
// would have, or it would ring a day late at the same time tomorrow.
func (a *Alarms) missed(m fellDue) {
	ring.Missed(kind(m.s), m.s.label, m.at)
	if !m.s.local || m.s.days != config.DaysOnce {
		return
	}
	c := config.Get().Alarms
	if i := slices.IndexFunc(c.List, func(x config.Alarm) bool { return x.ID == m.s.key }); i >= 0 {
		al := c.List[i]
		al.On = false
		if err := config.Set().Alarms().Put(al); err != nil {
			slog.Warn("turning off a missed one-off alarm failed", "err", err)
		}
	}
}

// needsAlive reports whether any enabled local alarm, reminder, snooze, or configured Home
// Assistant helper requires missed-alarm recovery coverage across restarts or power cuts.
//
// Deliberately broader than sources(now): configured helpers are included even before Home
// Assistant reports a usable state, reminders bypass AllOff, and snoozes can outlive a one-off
// alarm that turned itself off as it rang.
func (a *Alarms) needsAlive() bool {
	c := config.Get().Alarms
	for _, al := range c.List {
		if al.On && (al.Remind || !c.AllOff) {
			return true
		}
	}
	if !c.AllOff && len(parseHelpers(c.Follow)) > 0 {
		return true
	}
	if len(c.Snoozed) > 0 {
		return true
	}
	a.mu.Lock()
	hasSnooze := len(a.snoozed) > 0
	a.mu.Unlock()
	return hasSnooze
}

// noteProcessed records the latest moment through which Run() has actually checked overdue and
// due occurrences. Mutation and shutdown checkpoints never advance alive past processedAt.
func (a *Alarms) noteProcessed(t time.Time) {
	if !clockSet(t) {
		return
	}
	a.aliveMu.Lock()
	if t.After(a.processedAt) {
		a.processedAt = t
	}
	a.aliveMu.Unlock()
}

// keepAlive writes down that the device is running: every aliveEvery while armed, and at once when
// force is set or when transitioning into an armed state. Never advances beyond the scheduler's
// processedAt and never moves alive backward. Returns true when alive is durably up to date.
func (a *Alarms) keepAlive(target time.Time, force, armed bool) bool {
	if !clockSet(target) {
		return false
	}
	a.aliveMu.Lock()
	defer a.aliveMu.Unlock()
	if !a.processedAt.IsZero() && target.After(a.processedAt) {
		target = a.processedAt
	}
	if !a.aliveAt.IsZero() && target.Before(a.aliveAt) {
		target = a.aliveAt
	}
	if !a.aliveAt.IsZero() && target.Unix() <= a.aliveAt.Unix() && (!armed || a.wasArmed) && (!force || a.wasArmed == armed) {
		return true
	}
	if !force && armed && a.wasArmed && !a.aliveAt.IsZero() && target.Sub(a.aliveAt) < aliveEvery {
		return true
	}
	if !a.aliveFailedAt.IsZero() && time.Since(a.aliveFailedAt) < aliveRetryEvery {
		return false
	}
	if err := config.KeepAlive(target); err != nil {
		a.aliveFailedAt = time.Now()
		if !a.aliveWarned {
			a.aliveWarned = true
			slog.Warn("recording that the device is running failed", "err", err)
		}
		return false
	}
	a.aliveAt = target
	a.wasArmed = armed
	a.aliveFailedAt = time.Time{}
	a.aliveWarned = false
	return true
}

// clearArmed marks the scheduler idle so the next transition into an armed state writes a fresh
// recovery boundary immediately.
func (a *Alarms) clearArmed() {
	a.aliveMu.Lock()
	a.wasArmed = false
	a.aliveMu.Unlock()
}

// checkpointProcessed durably writes the scheduler's last processed moment when armed, used by
// clean shutdown and synchronous alarm mutations so alive never skips over an unprocessed due alarm.
func (a *Alarms) checkpointProcessed() bool {
	if !a.looked.Load() || !a.needsAlive() {
		return false
	}
	a.aliveMu.Lock()
	p := a.processedAt
	a.aliveMu.Unlock()
	if !clockSet(p) {
		return false
	}
	return a.keepAlive(p, true, true)
}

// touchAliveIfArmed synchronously checkpoints alive at the scheduler's last processed moment right
// after an alarm mutation (whenever startup recovery has completed and anything is armed). The
// mutated alarm itself is already protected atomically by its ArmedAt timestamp in state.json, while
// capping alive at processedAt guarantees an existing due alarm is never suppressed.
func (a *Alarms) touchAliveIfArmed() bool {
	return a.checkpointProcessed()
}
