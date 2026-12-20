//go:build !dot && !panel

package ytcast

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
)

type testScreen struct {
	state           video.State
	played          []string
	playErr         error
	start           time.Duration // where the last Play began
	paused, resumed []uint64
}

func (s *testScreen) State() video.State { return s.state }

func (s *testScreen) Play(req video.Request) (uint64, error) {
	if s.playErr != nil {
		return 0, s.playErr
	}
	s.played = append(s.played, req.Title)
	s.start = req.Start
	s.state = video.State{ID: uint64(len(s.played)), Phase: video.Playing}
	return s.state.ID, nil
}

func (s *testScreen) PauseID(id uint64)  { s.paused = append(s.paused, id) }
func (s *testScreen) ResumeID(id uint64) { s.resumed = append(s.resumed, id) }

func (s *testScreen) StopID(id uint64) {
	if s.state.ID == id {
		s.state = video.State{}
	}
}

func TestNewRequestOwnsPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		screen := &testScreen{}
		f := &Feature{runCtx: t.Context()}
		f.pb.player = screen
		f.pb.queue = []string{"first", "second", "third"}
		late := make(chan struct{})
		var first, second context.Context
		f.pb.resolve = func(ctx context.Context, id string) (stream, error) {
			switch id {
			case "first":
				first = ctx
				<-late // A late success must not start over the newer video.
			case "second":
				second = ctx
				<-late // Nor can a late error clear it.
				return stream{}, errors.New("unavailable")
			}
			return stream{title: id}, nil
		}
		s := session{f: f}
		f.pb.mu.Lock()
		f.playIndex(0, 0)
		f.pb.mu.Unlock()
		synctest.Wait()
		s.handle(message{name: "next"})
		synctest.Wait()
		s.handle(message{name: "next"})
		synctest.Wait()
		if first.Err() != context.Canceled || second.Err() != context.Canceled {
			t.Fatal("superseded lookups kept running")
		}
		close(late)
		f.pb.lookups.Wait()
		if len(screen.played) != 1 || screen.played[0] != "third" || f.pb.vid != 1 || f.pb.id != "third" {
			t.Fatalf("played %v, current %q (%d)", screen.played, f.pb.id, f.pb.vid)
		}
		// A replacement that cannot start must not leave the old video playing uncontrolled.
		s.handle(message{name: "previous"})
		f.pb.lookups.Wait()
		if screen.state.Active() || f.pb.id != "" {
			t.Fatal("old video still active after the replacement failed")
		}
	})
}

func TestPendingLookupStopsWithReceiver(t *testing.T) {
	for _, action := range []string{"stopVideo", "disconnect", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &Feature{runCtx: t.Context()}
				f.pb.player = &testScreen{}
				f.pb.phones = 1
				f.pb.queue = []string{"pending"}
				var lookup context.Context
				f.pb.resolve = func(ctx context.Context, id string) (stream, error) {
					lookup = ctx
					<-ctx.Done()
					return stream{}, ctx.Err()
				}
				f.pb.mu.Lock()
				f.playIndex(0, 0)
				f.pb.mu.Unlock()
				synctest.Wait()
				switch action {
				case "disconnect":
					f.pb.mu.Lock()
					f.phones(0)
					f.pb.mu.Unlock()
				case "shutdown":
					f.runCtx = nil
					f.endPlayback()
				default:
					(&session{f: f}).handle(message{name: action})
				}
				f.pb.lookups.Wait()
				if lookup.Err() != context.Canceled || f.pb.id != "" || f.pb.cancel != nil {
					t.Fatal("lookup not canceled and cleared")
				}
			})
		})
	}
}

func TestCastAdvancesOnlyAtNaturalEnd(t *testing.T) {
	screen := &testScreen{}
	f := &Feature{runCtx: t.Context()}
	f.pb.player = screen
	f.pb.resolve = func(_ context.Context, id string) (stream, error) {
		return stream{title: id}, nil
	}
	f.pb.queue = []string{"first", "second", "third"}
	f.pb.mu.Lock()
	f.playIndex(0, 0)
	f.pb.mu.Unlock()
	f.pb.lookups.Wait()
	screen.state = video.State{Ended: 1}
	f.videoChanged()
	f.pb.lookups.Wait()
	if f.pb.id != "second" || f.pb.vid != 2 {
		t.Fatal("natural end did not advance to the second video")
	}
	screen.state = video.State{Ended: 1} // The second was stopped on the device.
	f.videoChanged()
	f.pb.lookups.Wait()
	if f.pb.id != "" || len(screen.played) != 2 {
		t.Fatal("an outside stop should clear the video without advancing")
	}
}

// telling is a receiver over screen, with a session that keeps what the phones are told.
func telling(t *testing.T, screen *testScreen) (*Feature, *session) {
	f := &Feature{runCtx: t.Context()}
	s := &session{f: f, out: make(chan []outgoing, 32)}
	f.sess = s
	f.pb.player = screen
	f.pb.resolve = func(_ context.Context, id string) (stream, error) {
		return stream{title: id}, nil
	}
	return f, s
}

// told takes what was queued for the phones.
func told(s *session) []outgoing {
	var all []outgoing
	for {
		select {
		case out := <-s.out:
			all = append(all, out...)
		default:
			return all
		}
	}
}

func start(f *Feature, queue ...string) {
	f.pb.mu.Lock()
	f.pb.queue = queue
	f.playIndex(0, 0)
	f.pb.mu.Unlock()
	f.pb.lookups.Wait()
}

func TestTheLastVideoStaysEndedAndPlaysAgain(t *testing.T) {
	screen := &testScreen{}
	f, s := telling(t, screen)
	start(f, "only")
	screen.state.Dur = 90 * time.Second
	f.videoChanged()
	told(s)

	screen.state = video.State{Ended: 1} // the player no longer says how long it was
	f.videoChanged()
	out := told(s)
	if len(out) != 2 || out[0].name != "onStateChange" || out[1].name != "nowPlaying" {
		t.Fatalf("told %v", out)
	}
	f.pb.mu.Lock()
	now := f.nowPlayingNow()
	f.pb.mu.Unlock()
	for _, m := range append(out, now) {
		if m.fields["state"] != strconv.Itoa(stEnded) || m.fields["duration"] != "90.000" || m.fields["currentTime"] != "90.000" {
			t.Errorf("%s: %v", m.name, m.fields)
		}
	}
	if now.fields["videoId"] != "only" {
		t.Errorf("now playing: %v", now.fields)
	}

	s.handle(message{name: "play"})
	f.pb.lookups.Wait()
	if len(screen.played) != 2 || screen.played[1] != "only" || f.pb.vid != 2 || f.pb.ended || f.pb.dur != 0 {
		t.Fatalf("replay: played %v, vid %d, ended %v, dur %s", screen.played, f.pb.vid, f.pb.ended, f.pb.dur)
	}
}

func TestABusyPlayerClearsTheVideo(t *testing.T) {
	screen := &testScreen{playErr: video.ErrBusy}
	f, s := telling(t, screen)
	start(f, "refused")
	if f.pb.id != "" || f.pb.vid != 0 {
		t.Fatalf("still up: %q (%d)", f.pb.id, f.pb.vid)
	}
	out := told(s)
	if len(out) == 0 || out[len(out)-1].name != "nowPlaying" || len(out[len(out)-1].fields) != 0 {
		t.Fatalf("told %v", out)
	}
}

func TestPauseAndPlayHoldOwnVideoOnly(t *testing.T) {
	screen := &testScreen{}
	f, s := telling(t, screen)
	start(f, "only")
	s.handle(message{name: "pause"})
	s.handle(message{name: "play"})
	if !slices.Equal(screen.paused, []uint64{1}) || !slices.Equal(screen.resumed, []uint64{1}) {
		t.Fatalf("paused %v, resumed %v", screen.paused, screen.resumed)
	}
	screen.state = video.State{ID: 7, Phase: video.Playing} // somebody else's
	s.handle(message{name: "pause"})
	s.handle(message{name: "play"})
	if len(screen.paused) != 1 || len(screen.resumed) != 1 {
		t.Fatalf("another video was touched: paused %v, resumed %v", screen.paused, screen.resumed)
	}
}

func TestFailureDoesNotDescribeTheVideo(t *testing.T) {
	const private = "private-video-and-query"
	for _, err := range []error{errors.New(private), fmt.Errorf("%s: %w", private, errNotPlayable)} {
		if strings.Contains(failure(err), private) {
			t.Fatal("raw lookup details reached the log")
		}
	}
}

func TestAnotherVideosLengthIsNotTaken(t *testing.T) {
	for _, ended := range []bool{true, false} {
		t.Run(fmt.Sprintf("ended %v", ended), func(t *testing.T) {
			screen := &testScreen{}
			f, s := telling(t, screen)
			start(f, "first", "second")
			screen.state.Dur = 90 * time.Second
			f.videoChanged()
			told(s)

			screen.state = video.State{ID: 7, Phase: video.Playing, Dur: time.Hour}
			if ended {
				screen.state.Ended = 1
			}
			f.videoChanged()
			f.pb.lookups.Wait()
			if f.pb.id != "" || f.pb.vid != 0 || f.pb.dur != 0 || len(screen.played) != 1 || screen.state.ID != 7 {
				t.Fatalf("current %q (%d), dur %s, played %v, screen %d", f.pb.id, f.pb.vid, f.pb.dur, screen.played, screen.state.ID)
			}
			out := told(s)
			if len(out) == 0 || out[len(out)-1].name != "nowPlaying" || len(out[len(out)-1].fields) != 0 {
				t.Fatalf("told %v", out)
			}
			if ended && (len(out) != 2 || out[0].fields["state"] != strconv.Itoa(stEnded) || out[0].fields["duration"] != "90.000") {
				t.Fatalf("told %v", out)
			}
		})
	}
}

func TestTheLookupsLengthIsReportedAtTheEnd(t *testing.T) {
	screen := &testScreen{}
	f, s := telling(t, screen)
	f.pb.resolve = func(_ context.Context, id string) (stream, error) {
		return stream{title: id, dur: 4 * time.Second}, nil
	}
	start(f, "short")
	told(s)
	screen.state = video.State{Ended: 1} // over before the player ever said how long it was
	f.videoChanged()
	out := told(s)
	if len(out) != 2 || out[0].fields["duration"] != "4.000" || out[1].fields["duration"] != "4.000" {
		t.Fatalf("told %v", out)
	}
}

// ended is a receiver whose only video has played to its end.
func ended(t *testing.T) (*testScreen, *Feature, *session) {
	screen := &testScreen{}
	f, s := telling(t, screen)
	start(f, "only")
	screen.state = video.State{Ended: 1}
	f.videoChanged()
	if !f.pb.ended {
		t.Fatal("the video did not end")
	}
	told(s)
	return screen, f, s
}

func TestAnEndedVideoTakenOffTheQueueIsGone(t *testing.T) {
	screen, f, s := ended(t)
	s.handle(message{name: "updatePlaylist", args: []json.RawMessage{json.RawMessage(`{"videoIds":"another-vid"}`)}})
	if f.pb.id != "" || f.pb.ended {
		t.Fatalf("still up: %q, ended %v", f.pb.id, f.pb.ended)
	}
	s.handle(message{name: "play"})
	f.pb.lookups.Wait()
	if len(screen.played) != 1 {
		t.Fatalf("played %v", screen.played)
	}
}

func TestASeekPlaysAnEndedVideoFromThere(t *testing.T) {
	screen, f, s := ended(t)
	s.handle(message{name: "seekTo", args: []json.RawMessage{json.RawMessage(`{"newTime":"12.5"}`)}})
	f.pb.lookups.Wait()
	if len(screen.played) != 2 || screen.played[1] != "only" || f.pb.ended {
		t.Fatalf("played %v, ended %v", screen.played, f.pb.ended)
	}
	if screen.start != 12500*time.Millisecond {
		t.Fatalf("played from %s", screen.start)
	}
}

func TestStoppedForgetsTheEnd(t *testing.T) {
	_, f, _ := ended(t)
	f.pb.mu.Lock()
	defer f.pb.mu.Unlock()
	f.pb.lastPhase = video.Playing
	f.stopped()
	if f.pb.ended || f.pb.lastPhase != "" {
		t.Fatalf("ended %v, phase %q", f.pb.ended, f.pb.lastPhase)
	}
}

// The queue commands: a video added with nothing up starts playing, an added one joins the queue,
// an inserted one goes right after the video up, a removed one leaves index on the video still up,
// and a cleared queue leaves the screen alone. setPlaylist takes index when currentIndex is absent
// and keeps ctt and params for the phones; updatePlaylist switches to a video named in the queue.
func TestQueueCommandsAndPlaylistSwitch(t *testing.T) {
	screen := &testScreen{}
	f, s := telling(t, screen)
	cmd := func(name, body string) {
		var args []json.RawMessage
		if body != "" {
			args = append(args, json.RawMessage(body))
		}
		s.handle(message{name: name, args: args})
	}

	// Nothing up: an added video starts playing.
	cmd("addVideo", `{"videoId":"aaaaaaaaaaa"}`)
	f.pb.lookups.Wait()
	if f.pb.id != "aaaaaaaaaaa" || f.pb.index != 0 || !slices.Equal(screen.played, []string{"aaaaaaaaaaa"}) {
		t.Fatalf("idle addVideo: id %q index %d played %v", f.pb.id, f.pb.index, screen.played)
	}
	told(s)

	// Something up: an added video joins the queue without taking the screen, an inserted one
	// goes right after the one up.
	cmd("addVideo", `{"videoId":"bbbbbbbbbbb"}`)
	cmd("insertVideo", `{"videoId":"ccccccccccc"}`)
	f.pb.lookups.Wait()
	if want := []string{"aaaaaaaaaaa", "ccccccccccc", "bbbbbbbbbbb"}; !slices.Equal(f.pb.queue, want) {
		t.Fatalf("queue = %v, want %v", f.pb.queue, want)
	}
	if f.pb.id != "aaaaaaaaaaa" || len(screen.played) != 1 {
		t.Fatalf("queue change took the screen: id %q played %v", f.pb.id, screen.played)
	}
	told(s)

	// On to the inserted one, then the first is taken off the queue: index follows the one still up.
	cmd("next", "")
	f.pb.lookups.Wait()
	if f.pb.id != "ccccccccccc" || f.pb.index != 1 {
		t.Fatalf("next: id %q index %d", f.pb.id, f.pb.index)
	}
	told(s)
	cmd("removeVideo", `{"videoId":"aaaaaaaaaaa"}`)
	if want := []string{"ccccccccccc", "bbbbbbbbbbb"}; !slices.Equal(f.pb.queue, want) || f.pb.index != 0 || f.pb.queue[f.pb.index] != f.pb.id {
		t.Fatalf("removeVideo: queue %v index %d id %q", f.pb.queue, f.pb.index, f.pb.id)
	}
	told(s)

	// The queue is cleared; the phone then sends its queue with index (not currentIndex): the
	// video at index plays, and ctt and params are kept for what the phones are told.
	cmd("clearPlaylist", "")
	if len(f.pb.queue) != 0 || f.pb.index != 0 {
		t.Fatalf("clearPlaylist: queue %v index %d", f.pb.queue, f.pb.index)
	}
	told(s)
	cmd("setPlaylist", `{"videoId":"eeeeeeeeeee","videoIds":"ddddddddddd,eeeeeeeeeee","index":"1","ctt":"ctt-token","params":"params-token","listId":"LIST"}`)
	f.pb.lookups.Wait()
	if f.pb.id != "eeeeeeeeeee" || f.pb.index != 1 || f.pb.ctt != "ctt-token" || f.pb.params != "params-token" {
		t.Fatalf("setPlaylist: id %q index %d ctt %q params %q", f.pb.id, f.pb.index, f.pb.ctt, f.pb.params)
	}
	told(s)
	// Buffering, then playing: nowPlaying carries the phone's own tracking and the whole queue.
	screen.state.Phase = video.Loading
	f.videoChanged()
	told(s)
	screen.state.Phase = video.Playing
	screen.state.Pos, screen.state.Dur = 5*time.Second, 2*time.Minute
	f.videoChanged()
	var now outgoing
	for _, m := range told(s) {
		if m.name == "nowPlaying" {
			now = m
		}
	}
	if got := now.fields; got["videoId"] != "eeeeeeeeeee" || got["ctt"] != "ctt-token" || got["params"] != "params-token" ||
		got["playabilityStatus"] != "OK" || got["listId"] != "LIST" || got["mdxExpandedReceiverVideoIdList"] != "ddddddddddd,eeeeeeeeeee" {
		t.Fatalf("nowPlaying: %v", got)
	}

	// A queue update naming another video of the queue switches the screen to that one.
	cmd("updatePlaylist", `{"videoIds":"ddddddddddd,eeeeeeeeeee,fffffffffff","videoId":"fffffffffff"}`)
	f.pb.lookups.Wait()
	if f.pb.id != "fffffffffff" || f.pb.index != 2 || len(screen.played) != 4 || screen.played[3] != "fffffffffff" {
		t.Fatalf("updatePlaylist switch: id %q index %d played %v", f.pb.id, f.pb.index, screen.played)
	}
}

// The replies the phones get for the mode, speed and subtitles commands.
func TestPartyGamesAndSpeedAndSubtitlesReplies(t *testing.T) {
	screen := &testScreen{}
	_, s := telling(t, screen)
	cmd := func(name, body string) {
		var args []json.RawMessage
		if body != "" {
			args = append(args, json.RawMessage(body))
		}
		s.handle(message{name: name, args: args})
	}
	cmd("getPartyGamesMode", "")
	cmd("setAutoplayMode", "")
	cmd("setPlaylistMode", "")
	cmd("setPlaybackSpeed", `{"playbackSpeed":"1.5"}`)
	cmd("setPlaybackSpeed", `{"playbackSpeed":""}`)
	cmd("setSubtitlesTrack", "")

	want := []outgoing{
		{"onPartyGamesModeChanged", map[string]string{"isActive": "false"}},
		{"onAutoplayModeChanged", map[string]string{"autoplayMode": "UNSUPPORTED"}},
		{"onPlaylistModeChanged", map[string]string{"shuffleEnabled": "false", "loopEnabled": "false"}},
		{"onPlaybackSpeedChanged", map[string]string{"playbackSpeed": "1.5"}},
		{"onPlaybackSpeedChanged", map[string]string{"playbackSpeed": "1"}},
		{"onSubtitlesTrackChanged", map[string]string{}},
	}
	out := told(s)
	if !slices.EqualFunc(out, want, func(a, b outgoing) bool {
		return a.name == b.name && maps.Equal(a.fields, b.fields)
	}) {
		t.Fatalf("replies = %v, want %v", out, want)
	}
}

// A video going from loading to playing tells the phones both what is up and where it is.
func TestVideoPlayingSendsNowPlayingAndState(t *testing.T) {
	screen := &testScreen{}
	f, s := telling(t, screen)
	start(f, "vid1")
	told(s)

	screen.state.Phase = video.Loading
	f.videoChanged()
	told(s)
	screen.state.Phase = video.Playing
	screen.state.Pos, screen.state.Dur = 30*time.Second, 90*time.Second
	f.videoChanged()

	out := told(s)
	if len(out) != 2 || out[0].name != "nowPlaying" || out[1].name != "onStateChange" {
		t.Fatalf("told %v", out)
	}
	for _, m := range out {
		if m.fields["state"] != strconv.Itoa(stPlaying) || m.fields["playabilityStatus"] != "OK" ||
			m.fields["currentTime"] != "30.000" || m.fields["duration"] != "90.000" {
			t.Errorf("%s: %v", m.name, m.fields)
		}
	}
	if out[0].fields["videoId"] != "vid1" {
		t.Errorf("nowPlaying: %v", out[0].fields)
	}
}

// Opus protocol fixes: playerParams is read and echoed in nowPlaying (falling back to params),
// and seekTo prefers currentTime over newTime.
func TestSeekCurrentTimeAndPlayerParams(t *testing.T) {
	screen := &testScreen{}
	f, s := telling(t, screen)

	f.pb.mu.Lock()
	f.setPlaylist(map[string]string{
		"videoId":      "aaaaaaaaaaa",
		"videoIds":     "aaaaaaaaaaa",
		"listId":       "RD1",
		"playerParams": "pp-token-1",
	})
	np := f.nowPlaying(stPlaying, 5*time.Second, 60*time.Second)
	f.pb.mu.Unlock()
	if np.fields["playerParams"] != "pp-token-1" || np.fields["params"] != "pp-token-1" {
		t.Fatalf("nowPlaying playerParams/params = %q/%q, want pp-token-1", np.fields["playerParams"], np.fields["params"])
	}
	_ = told(s)

	// Ended video in queue + seekTo: newTime is preferred over currentTime, and currentTime works as fallback.
	f.pb.mu.Lock()
	f.pb.id, f.pb.vid, f.pb.ended = "aaaaaaaaaaa", 0, true
	f.pb.queue, f.pb.index = []string{"aaaaaaaaaaa"}, 0
	var startedAt time.Duration
	f.pb.player = &recordingStartPlayer{onPlay: func(req video.Request) { startedAt = req.Start }}
	f.pb.resolve = func(context.Context, string) (stream, error) {
		return stream{url: "https://example.test/v.mp4", dur: 120 * time.Second}, nil
	}
	f.command(message{name: "seekTo", args: []json.RawMessage{json.RawMessage(`{"currentTime":"42","newTime":"10"}`)}})
	f.pb.mu.Unlock()
	f.pb.lookups.Wait()
	if startedAt != 10*time.Second {
		t.Fatalf("seekTo started at %v, want 10s (newTime over currentTime)", startedAt)
	}
	f.pb.mu.Lock()
	f.pb.id, f.pb.vid, f.pb.ended = "aaaaaaaaaaa", 0, true
	f.command(message{name: "seekTo", args: []json.RawMessage{json.RawMessage(`{"currentTime":"42"}`)}})
	f.pb.mu.Unlock()
	f.pb.lookups.Wait()
	if startedAt != 42*time.Second {
		t.Fatalf("seekTo fallback started at %v, want 42s (currentTime fallback)", startedAt)
	}
}

type recordingStartPlayer struct {
	onPlay func(video.Request)
}

func (p *recordingStartPlayer) Play(req video.Request) (uint64, error) {
	if p.onPlay != nil {
		p.onPlay(req)
	}
	return 1, nil
}
func (*recordingStartPlayer) StopID(uint64)      {}
func (*recordingStartPlayer) PauseID(uint64)     {}
func (*recordingStartPlayer) ResumeID(uint64)    {}
func (*recordingStartPlayer) State() video.State { return video.State{} }
