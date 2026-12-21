package alarm

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
)

// Away across a week, a daily alarm was missed once as far as anybody cares: the latest time.
func TestLatestInIsTheLastTimeInTheWindow(t *testing.T) {
	daily := source{hour: 6, min: 30, days: config.DaysEvery}
	got, ok := latestIn(daily, at(14, 12, 0), at(21, 9, 0))
	if !ok || !got.Equal(at(21, 6, 30)) {
		t.Errorf("latest = %v %v, want %v", got, ok, at(21, 6, 30))
	}
	if _, ok := latestIn(daily, at(21, 7, 0), at(21, 9, 0)); ok {
		t.Error("found a time in a window the alarm was not due in")
	}
	snooze := source{key: "snooze:a", once: at(16, 7, 9)}
	if got, ok := latestIn(snooze, at(16, 7, 0), at(16, 8, 0)); !ok || !got.Equal(at(16, 7, 9)) {
		t.Errorf("snooze latest = %v %v", got, ok)
	}
}

// Just now rings, since a restart landing on an alarm must not lose it; longer ago is missed, since a
// device that crashes while ringing must not ring on every start.
func TestAwayRingsTheRecentAndWritesDownTheRest(t *testing.T) {
	now := at(16, 6, 31)
	recent := source{key: "recent", hour: 6, min: 30, days: config.DaysEvery}
	old := source{key: "old", hour: 5, min: 0, days: config.DaysEvery}
	later := source{key: "later", hour: 7, min: 0, days: config.DaysEvery}

	resume, missed := splitAway([]source{recent, old, later}, at(16, 4, 0), now)
	if len(resume) != 1 || resume[0].key != "recent" {
		t.Errorf("resumed %v, want only the one due a minute ago", resume)
	}
	if len(missed) != 1 || missed[0].s.key != "old" || !missed[0].at.Equal(at(16, 5, 0)) {
		t.Errorf("missed %v, want the 5:00 one", missed)
	}
}

// A clock jumping forward carries past an alarm: that is missed, and says so. A snooze is left to
// pruneSnoozes, which says so itself, so it is not said twice.
func TestAClockJumpLeavesATrace(t *testing.T) {
	alarm := source{key: "a", hour: 6, min: 30, days: config.DaysEvery}
	snooze := source{key: "snooze:a", once: at(16, 6, 40)}
	near := source{key: "near", hour: 7, min: 55, days: config.DaysEvery}

	got := overdue([]source{alarm, snooze, near}, at(16, 6, 0), time.Time{}, at(16, 8, 0))
	if len(got) != 1 || got[0].s.key != "a" {
		t.Errorf("overdue = %v, want the 6:30 alarm alone", got)
	}

	// A clock that came up behind the last record, then jumped: the 6:30 alarm rang before the
	// record at 7:00, so it is not missed.
	if got := overdue([]source{alarm}, at(16, 6, 0), at(16, 7, 0), at(16, 8, 0)); len(got) != 0 {
		t.Errorf("overdue from before the record = %v, want nothing", got)
	}
}

// Idle devices skip alive heartbeats; arming any local alarm, reminder, snooze, or followed Home
// Assistant helper establishes a durable recovery boundary synchronously (once startup recovery
// has completed), and clean shutdown refreshes alive only when armed.
func TestAliveSuppressedWhenIdleAndEstablishedOnArming(t *testing.T) {
	dir := t.TempDir()
	restore := config.UseWithRestore(filepath.Join(dir, "state.json"))
	defer restore()

	aliveFile := filepath.Join(dir, "alive")
	a := build()

	// Pre-boot alive file must NOT be clobbered by Put before Run completes startup away().
	preBoot := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	if err := config.KeepAlive(preBoot); err != nil {
		t.Fatal(err)
	}
	if err := a.Put(config.Alarm{ID: "early", Hour: 23, Minute: 59, Days: config.DaysEvery, On: true}); err != nil {
		t.Fatal(err)
	}
	if got, ok := config.Alive(); !ok || !got.Equal(preBoot) {
		t.Fatalf("Put before looked clobbered pre-boot alive: got %v (%v), want %v", got, ok, preBoot)
	}
	if err := a.Delete("early"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(aliveFile); err != nil {
		t.Fatal(err)
	}

	// Start Run while completely idle: no alive file should be created even on clean shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for !a.looked.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !a.looked.Load() {
		cancel()
		<-done
		t.Fatal("Run did not complete startup away() look")
	}
	if _, ok := config.Alive(); ok {
		cancel()
		<-done
		t.Fatal("idle Run created alive file")
	}

	// needsAlive coverage across all sources:
	// 1. Disabled local alarm -> false.
	if err := a.Put(config.Alarm{ID: "off", Hour: 7, Minute: 0, Days: config.DaysEvery, On: false}); err != nil {
		t.Fatal(err)
	}
	if a.needsAlive() {
		t.Fatal("disabled alarm reported needsAlive=true")
	}
	if _, ok := config.Alive(); ok {
		t.Fatal("disabled alarm created alive file")
	}

	// 2. Enabling a local alarm establishes alive synchronously before Put returns.
	if err := a.Put(config.Alarm{ID: "wake", Hour: 23, Minute: 58, Days: config.DaysEvery, On: true}); err != nil {
		t.Fatal(err)
	}
	if !a.needsAlive() {
		t.Fatal("enabled alarm reported needsAlive=false")
	}
	if _, ok := config.Alive(); !ok {
		t.Fatal("arming first alarm did not write alive synchronously")
	}

	// 3. Turning AllOff disables regular alarms, but an enabled reminder still requires alive.
	a.SetAllOn(false)
	if a.needsAlive() {
		t.Fatal("AllOff with no reminders/snoozes reported needsAlive=true")
	}
	if err := a.Put(config.Alarm{ID: "rem", Hour: 23, Minute: 57, Days: config.DaysEvery, Label: "Pills", Remind: true, On: true}); err != nil {
		t.Fatal(err)
	}
	if !a.needsAlive() {
		t.Fatal("enabled reminder under AllOff reported needsAlive=false")
	}
	if err := a.Delete("rem"); err != nil {
		t.Fatal(err)
	}
	if err := a.Delete("wake"); err != nil {
		t.Fatal(err)
	}
	a.SetAllOn(true)

	// 4. Configured HA helper requires alive even before HA reports any state.
	if err := config.Set().Alarms().Follow([]string{"input_datetime.morning"}); err != nil {
		t.Fatal(err)
	}
	if !a.needsAlive() {
		t.Fatal("configured HA helper reported needsAlive=false")
	}
	if err := config.Set().Alarms().Follow(nil); err != nil {
		t.Fatal(err)
	}
	if a.needsAlive() {
		t.Fatal("clearing HA helper still reported needsAlive=true")
	}

	// 5. Pending snooze requires alive even with no enabled local alarms.
	a.mu.Lock()
	a.snoozed = []source{{key: "snooze:once", once: time.Now().Add(10 * time.Minute)}}
	a.mu.Unlock()
	if !a.needsAlive() {
		t.Fatal("pending snooze reported needsAlive=false")
	}

	// Clean shutdown while armed checkpoints processedAt (not time.Now()) when aliveAt is behind.
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	a.aliveMu.Lock()
	a.aliveAt = past
	a.aliveMu.Unlock()
	if err := config.KeepAlive(past); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	got, ok := config.Alive()
	if !ok || !got.After(past) {
		t.Fatalf("clean shutdown while armed did not refresh alive: got %v (%v), want > %v", got, ok, past)
	}

	// Clean shutdown while idle must NOT create or rewrite alive.
	a2 := build()
	a.mu.Lock()
	a.snoozed = nil
	a.mu.Unlock()
	if err := os.Remove(aliveFile); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- a2.Run(ctx2) }()
	deadline = time.Now().Add(2 * time.Second)
	for !a2.looked.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel2()
	<-done2
	if _, ok := config.Alive(); ok {
		t.Fatal("idle clean shutdown created alive file")
	}
}

// Deterministic P1 #1 test: with the scheduler paused right before a 07:00:00 occurrence
// (processedAt = 06:59:59), neither a concurrent unrelated alarm edit nor clean shutdown may
// advance alive past 06:59:59, so recovery after exit still finds the 07:00:00 alarm.
func TestPausedSchedulerEditAndShutdownNeverSuppressPendingAlarm(t *testing.T) {
	dir := t.TempDir()
	restore := config.UseWithRestore(filepath.Join(dir, "state.json"))
	defer restore()

	a := build()
	// Existing alarm armed yesterday for 07:00 daily; scheduler has only processed through 06:59:59.
	processed := at(16, 6, 59).Add(59 * time.Second)
	if err := config.Set().Alarms().Put(config.Alarm{
		ID: "morning", Hour: 7, Minute: 0, Days: config.DaysEvery, On: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Backdate morning's ArmedSince to yesterday so it represents an already-existing alarm.
	if err := config.Set().Alarms().ChangeStrict(func(al *config.Alarms) error {
		al.ArmedSince["morning"] = at(15, 22, 0).UTC()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.looked.Store(true)
	a.noteProcessed(processed)

	// Unrelated edit while Run() is NOT running: synchronous touchAliveIfArmed must write 06:59:59,
	// NOT time.Now()!
	if err := a.Put(config.Alarm{ID: "other", Hour: 20, Minute: 0, Days: config.DaysEvery, On: true}); err != nil {
		t.Fatal(err)
	}
	got, ok := config.Alive()
	if !ok || !got.Equal(processed) {
		t.Fatalf("after unrelated edit with paused scheduler: alive = %v (%v), want %v", got, ok, processed)
	}

	// Clean shutdown checkpoint while Run() is still paused at 06:59:59 must also stay at 06:59:59.
	a.aliveMu.Lock()
	a.aliveAt = processed.Add(-10 * time.Minute)
	a.aliveMu.Unlock()
	if !a.checkpointProcessed() {
		t.Fatal("checkpointProcessed returned false")
	}
	got, ok = config.Alive()
	if !ok || !got.Equal(processed) {
		t.Fatalf("after shutdown checkpoint: alive = %v (%v), want %v", got, ok, processed)
	}

	// Recovery at 07:00:30 (non-UTC testZone, with UTC ArmedSince) MUST still resume the 07:00:00 alarm!
	recoverAt := at(16, 7, 0).Add(30 * time.Second)
	resume, missed := splitAway(a.sources(recoverAt), got, recoverAt)
	if len(missed) != 0 || len(resume) != 1 || resume[0].key != "morning" {
		t.Fatalf("recovery = resume:%v missed:%v, want morning resumed", resume, missed)
	}
}

// Deterministic P1 #2 tests: durable ArmedSince in state.json eliminates the power-cut window on
// first arming (both with a stale 3-day-old alive file AND with no alive file at all), and critical
// alarm writes bypass unrelated HoldWrites().
func TestFirstArmingPowerCutBoundariesAndHoldWritesBypass(t *testing.T) {
	dir := t.TempDir()
	restore := config.UseWithRestore(filepath.Join(dir, "state.json"))
	defer restore()

	// Case 1: Idle device has a 3-day-old alive file. User sets an undated one-off for 07:00
	// tomorrow at 18:00, and power cuts BEFORE alive is updated.
	oldAlive := at(13, 12, 0)
	if err := config.KeepAlive(oldAlive); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Alarms().Put(config.Alarm{
		ID: "tomorrow", Hour: 7, Minute: 0, Days: config.DaysOnce, On: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Alarms().ChangeStrict(func(al *config.Alarms) error {
		al.ArmedSince["tomorrow"] = at(16, 18, 0).UTC()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a := build()
	// Reboot 5 minutes later at 18:05: today's 07:00 MUST NOT be marked missed!
	looked, acted := a.away(at(16, 18, 5))
	if !looked || acted {
		t.Fatalf("away after first-arming power cut: looked=%v acted=%v, want true/false", looked, acted)
	}
	if !config.Get().Alarms.List[0].On {
		t.Fatal("tomorrow's one-off alarm was wrongly turned off as missed")
	}

	// Case 2: No alive file at all; power cuts after state.json commit and device boots at 08:00
	// the next morning -> durable ArmedSince still detects the missed 07:00 alarm!
	if err := os.Remove(filepath.Join(dir, "alive")); err != nil {
		t.Fatal(err)
	}
	a2 := build()
	looked, acted = a2.away(at(17, 8, 0))
	if !looked || !acted {
		t.Fatalf("away with missing alive and durable ArmedSince: looked=%v acted=%v, want true/true", looked, acted)
	}
	if config.Get().Alarms.List[0].On {
		t.Fatal("missed one-off alarm was not disabled after overnight outage with missing alive")
	}

	// Case 3: HoldWrites() held on config store must NOT defer an alarm Put() to memory.
	release := config.HoldWrites()
	defer release()
	if err := a2.Put(config.Alarm{ID: "urgent", Hour: 6, Minute: 30, Days: config.DaysEvery, On: true}); err != nil {
		t.Fatal(err)
	}
	disk, err := config.Load(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	gotCfg := disk.Get().Alarms
	found := false
	for _, al := range gotCfg.List {
		if al.ID == "urgent" && al.On && !gotCfg.ArmedSince["urgent"].IsZero() {
			found = true
		}
	}
	if !found {
		t.Fatal("alarm Put() was deferred by HoldWrites() or missing durable ArmedSince on disk")
	}
}

// Deterministic P2 #1 & helper/snooze coverage: failed KeepAlive emits bounded warnings, keeps
// retrying once unblocked, and followHelpers/Restore snooze paths preserve alive invariants.
func TestKeepAliveRetryBoundsAndHelperSnoozeDurability(t *testing.T) {
	dir := t.TempDir()
	restore := config.UseWithRestore(filepath.Join(dir, "state.json"))
	defer restore()

	var buf bytes.Buffer
	oldSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(oldSlog)

	a := build()
	now := time.Now().Truncate(time.Second)
	a.looked.Store(true)
	a.noteProcessed(now)

	// Block KeepAlive by placing a directory at alive.tmp.
	tmpBlocker := filepath.Join(dir, "alive.tmp")
	if err := os.Mkdir(tmpBlocker, 0o700); err != nil {
		t.Fatal(err)
	}
	if a.keepAlive(now, true, true) {
		t.Fatal("keepAlive succeeded while alive.tmp was a directory")
	}
	// Second immediate attempt is rate-limited and must not emit a duplicate warning.
	if a.keepAlive(now, true, true) {
		t.Fatal("keepAlive succeeded during failure backoff")
	}
	if n := strings.Count(buf.String(), "recording that the device is running failed"); n != 1 {
		t.Fatalf("got %d warnings for 2 failed attempts, want 1:\n%s", n, buf.String())
	}

	// Unblock and expire retry backoff -> retry succeeds and persists alive.
	if err := os.Remove(tmpBlocker); err != nil {
		t.Fatal(err)
	}
	a.aliveMu.Lock()
	a.aliveFailedAt = time.Now().Add(-2 * aliveRetryEvery)
	a.aliveMu.Unlock()
	if !a.keepAlive(now, true, true) {
		t.Fatal("keepAlive retry failed after unblocking")
	}
	if got, ok := config.Alive(); !ok || !got.Equal(now) {
		t.Fatalf("after retry: alive = %v (%v), want %v", got, ok, now)
	}

	// Actual followHelpers() call + persisted snooze Restore() path both engage needsAlive and write alive.
	if err := os.Remove(filepath.Join(dir, "alive")); err != nil {
		t.Fatal(err)
	}
	a.aliveMu.Lock()
	a.aliveAt = time.Time{}
	a.wasArmed = false
	a.aliveMu.Unlock()
	if err := config.Set().Alarms().Follow([]string{"input_datetime.wakeup"}); err != nil {
		t.Fatal(err)
	}
	a.followHelpers([]string{"input_datetime.wakeup"})
	if _, ok := config.Alive(); !ok {
		t.Fatal("followHelpers did not synchronously write alive")
	}

	// Persisted snooze restored via Restore() keeps needsAlive true even with no local alarms or helpers.
	if err := config.Set().Alarms().Follow(nil); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Alarms().Snoozed([]config.Snooze{
		{Key: "snooze:old", Label: "Wake", At: time.Now().Add(8 * time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}
	a3 := build()
	a3.Restore(config.Get())
	if !a3.needsAlive() {
		t.Fatal("restored persisted snooze reported needsAlive=false")
	}
}

// Round 2 P1 regressions:
//  1. Changing followed helpers must never shift an unrelated local alarm's or existing helper's boundary.
//  2. Live due() must respect durable armedAt so newly armed undated one-offs never fire for a past
//     occurrence inside (last, now].
//  3. Arming an alarm while AllOff=true commits the alarm, its ArmedSince, and AllOff=false in ONE
//     atomic state.json write (and propagates write errors cleanly).
func TestHelperBoundaryIsolationLiveDueGuardAndAtomicAllOn(t *testing.T) {
	dir := t.TempDir()
	restore := config.UseWithRestore(filepath.Join(dir, "state.json"))
	defer restore()

	// P1 #1: Local alarm due at 07:00:00, scheduler processed through 06:59:59, helper list changes
	// at 07:00:05 before power loss -> local alarm must still recover at 07:00:30!
	processed := at(16, 6, 59).Add(59 * time.Second)
	if err := config.KeepAlive(processed); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Alarms().Put(config.Alarm{
		ID: "local7", Hour: 7, Minute: 0, Days: config.DaysEvery, On: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Alarms().Follow([]string{"input_datetime.existing"}); err != nil {
		t.Fatal(err)
	}
	oldBoundary := at(15, 22, 0).UTC()
	if err := config.Set().Alarms().ChangeStrict(func(al *config.Alarms) error {
		al.ArmedSince["local7"] = oldBoundary
		al.HelperArmedSince["input_datetime.existing"] = oldBoundary
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Adding a second helper must preserve both local7 and input_datetime.existing boundaries and
	// leave Alarms.ArmedAt untouched.
	if err := config.Set().Alarms().Follow([]string{"input_datetime.existing", "input_datetime.added"}); err != nil {
		t.Fatal(err)
	}
	c := config.Get().Alarms
	if !c.ArmedAt.IsZero() {
		t.Fatalf("Follow() mutated global ArmedAt to %v", c.ArmedAt)
	}
	if !c.HelperArmedSince["input_datetime.existing"].Equal(oldBoundary) {
		t.Fatalf("existing helper boundary changed to %v, want %v", c.HelperArmedSince["input_datetime.existing"], oldBoundary)
	}
	if c.HelperArmedSince["input_datetime.added"].IsZero() {
		t.Fatal("newly added helper got zero HelperArmedSince")
	}
	a := build()
	recoverAt := at(16, 7, 0).Add(30 * time.Second)
	resume, missed := splitAway(a.sources(recoverAt), processed, recoverAt)
	if len(missed) != 0 || len(resume) != 1 || resume[0].key != "local7" {
		t.Fatalf("after Follow() change, local7 recovery = resume:%v missed:%v, want local7 resumed", resume, missed)
	}

	// P1 #2: Live due() ignores an undated 07:00 one-off armed at 07:00:05 when last=06:59:59 and now=07:00:06,
	// and also ignores one armed 1ms after now (concurrent Put race), while still firing an alarm
	// whose armedAt is hours ahead due to a backward NTP clock step.
	oneOff := source{
		key: "tomorrow", hour: 7, min: 0, days: config.DaysOnce, local: true,
		armedAt: at(16, 7, 0).Add(5 * time.Second).UTC(),
	}
	if got := due([]source{oneOff}, processed, at(16, 7, 0).Add(6*time.Second)); len(got) != 0 {
		t.Fatalf("live due() fired newly armed one-off for past 07:00 occurrence: %v", got)
	}
	racedOneOff := source{
		key: "raced", hour: 7, min: 0, days: config.DaysOnce, local: true,
		armedAt: at(16, 7, 0).Add(6*time.Second + time.Millisecond).UTC(),
	}
	if got := due([]source{racedOneOff}, processed, at(16, 7, 0).Add(6*time.Second)); len(got) != 0 {
		t.Fatalf("live due() fired concurrently armed one-off: %v", got)
	}
	backStepped := source{
		key: "daily", hour: 7, min: 0, days: config.DaysEvery, local: true,
		armedAt: at(16, 12, 0).UTC(), // hours ahead from an earlier fast clock
	}
	if got := due([]source{backStepped}, processed, at(16, 7, 0).Add(6*time.Second)); len(got) != 1 {
		t.Fatalf("backward clock correction silenced daily alarm: got %v, want 1", got)
	}

	// P1 #3: Arming an alarm while AllOff=true commits both the alarm and AllOff=false in one atomic write.
	a.SetAllOn(false)
	if !config.Get().Alarms.AllOff {
		t.Fatal("expected AllOff=true")
	}
	if err := a.Put(config.Alarm{ID: "atomic1", Hour: 8, Minute: 0, Days: config.DaysEvery, On: true}); err != nil {
		t.Fatal(err)
	}
	disk, err := config.Load(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	gotAlarms := disk.Get().Alarms
	if gotAlarms.AllOff || gotAlarms.ArmedAt.IsZero() || gotAlarms.ArmedSince["atomic1"].IsZero() {
		t.Fatalf("atomic Put under AllOff left inconsistent state: AllOff=%v ArmedAt=%v ArmedSince=%v",
			gotAlarms.AllOff, gotAlarms.ArmedAt, gotAlarms.ArmedSince["atomic1"])
	}
}

// Round 3 P1 regressions:
//  1. Re-enabling AllOff must NOT reset last for every source: a reminder due in (last, now] and a
//     newly armed 07:00 alarm enabled at 06:59:59 still ring at 07:00:01, while an older 06:55 alarm
//     that fell due while AllOff was true stays suppressed by ArmedAt=06:59:59.
//  2. An older alive file (06:00) must NOT let away() complete on a pre-NTP clock (06:59) when a
//     durable ArmedSince (12:00) is ahead of now.
func TestAllOnPreservesReminderAndNewAlarmAndAwayGuardsFutureArmedSince(t *testing.T) {
	dir := t.TempDir()
	restore := config.UseWithRestore(filepath.Join(dir, "state.json"))
	defer restore()

	// P1 #1: AllOff is active; a reminder is due at 06:59:59 (or 07:00:00), an older alarm was due
	// at 06:55:00 while AllOff was true, and a new 07:00:00 alarm is armed (atomically clearing
	// AllOff) at 06:59:59 while scheduler last processed 06:59:58.
	a := build()
	a.SetAllOn(false)
	if err := a.Put(config.Alarm{
		ID: "rem", Hour: 7, Minute: 0, Days: config.DaysEvery, Label: "Pills", Remind: true, On: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Alarms().Put(config.Alarm{
		ID: "old655", Hour: 6, Minute: 55, Days: config.DaysEvery, On: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Put(config.Alarm{
		ID: "new700", Hour: 7, Minute: 0, Days: config.DaysEvery, On: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Pin durable timestamps so old655 (06:55) sits strictly inside (last, reenabled], directly
	// proving ArmedAt=06:59:59 suppresses old655 while rem and new700 still ring at 07:00:00.
	last := at(16, 6, 54)
	reenabled := at(16, 6, 59).Add(59 * time.Second)
	now := at(16, 7, 0).Add(time.Second)
	if err := config.Set().Alarms().ChangeStrict(func(c *config.Alarms) error {
		c.ArmedAt = reenabled.UTC()
		c.ArmedSince["rem"] = at(15, 20, 0).UTC()
		c.ArmedSince["old655"] = at(15, 20, 0).UTC()
		c.ArmedSince["new700"] = reenabled.UTC()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	gotDue := due(a.sources(now), last, now)
	keys := map[string]bool{}
	for _, s := range gotDue {
		keys[s.key] = true
	}
	if !keys["rem"] {
		t.Errorf("global re-enable suppressed reminder due in (last, now]: got %v", keys)
	}
	if !keys["new700"] {
		t.Errorf("global re-enable suppressed newly armed 07:00 alarm: got %v", keys)
	}
	if keys["old655"] {
		t.Errorf("old 06:55 alarm from during AllOff was not suppressed by ArmedAt: got %v", keys)
	}

	// P1 #2: Older alive at 06:00 + durable ArmedSince at 12:00 (for tomorrow 07:00 one-off).
	// On a pre-NTP boot clock of 06:59, away() MUST return looked=false (waiting for NTP) so live
	// due() cannot prematurely ring and disable tomorrow's 07:00 one-off!
	dir2 := t.TempDir()
	restore2 := config.UseWithRestore(filepath.Join(dir2, "state.json"))
	defer restore2()

	if err := config.KeepAlive(at(16, 6, 0)); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Alarms().Put(config.Alarm{
		ID: "tomorrow7", Hour: 7, Minute: 0, Days: config.DaysOnce, On: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Alarms().ChangeStrict(func(c *config.Alarms) error {
		c.ArmedSince["tomorrow7"] = at(16, 12, 0).UTC()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a2 := build()
	if looked, acted := a2.away(at(16, 6, 59)); looked || acted {
		t.Fatalf("away() on pre-NTP 06:59 clock accepted stale 06:00 alive despite 12:00 ArmedSince: looked=%v acted=%v", looked, acted)
	}
	if !config.Get().Alarms.List[0].On {
		t.Fatal("tomorrow7 one-off was disabled during pre-NTP away()")
	}
	// Once NTP sets the clock to 12:05, away() completes cleanly without marking 07:00 missed.
	if looked, acted := a2.away(at(16, 12, 5)); !looked || acted {
		t.Fatalf("away() after NTP at 12:05 = looked:%v acted:%v, want true/false", looked, acted)
	}
	if !config.Get().Alarms.List[0].On {
		t.Fatal("tomorrow7 one-off was wrongly turned off after NTP synced")
	}
}
