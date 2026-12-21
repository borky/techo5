//go:build !dot && !panel

package ytcast

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
)

// Playback: what the phones asked for, played through the video player (feature/video), and what the
// player does, told back to the phones so their progress bar and buttons follow it.
//
// The phones speak YouTube's player states: -1 nothing, 0 ended, 1 playing, 2 paused, 3 buffering.

const (
	stIdle    = -1
	stEnded   = 0
	stPlaying = 1
	stPaused  = 2
	stLoading = 3
)

// playback is the queue the phones sent and what of it plays. mu serializes commands, player
// notifications and the handoff of a resolved stream to the player. The network lookup runs
// outside it. The player listener only queues a notification, never takes this lock inline.
type playback struct {
	mu     sync.Mutex
	player interface {
		Play(video.Request) (uint64, error)
		StopID(uint64)
		PauseID(uint64)
		ResumeID(uint64)
		State() video.State
	}
	resolve func(context.Context, string) (stream, error)
	cancel  context.CancelFunc
	lookups sync.WaitGroup
	queue   []string // the videos' ids, in the phones' order
	index   int      // which of them is up
	list    string   // the phones' id for the queue
	ctt     string   // click-tracking token echoed in nowPlaying when sent by the phone
	params  string   // playlist params echoed in nowPlaying when sent by the phone
	id      string   // the video up, by YouTube's id; "" for none
	vid     uint64   // the player's id for it, once the player has it
	cpn     string   // a nonce the phones tell one playing from another by
	gen     int      // each video asked for counts one: a resolve finished for an older one is dropped
	ended   bool     // the video up played to its end
	// dur is the video up's length as the player last said it: at its end the player no longer does.
	dur time.Duration
	// lastSent is what the phones were last told, so a change is told once.
	lastPhase video.Phase
	// phones is how many phones the last loungeStatus listed, -1 before one did.
	phones int
	// lastLoungeStatus deduplicates unchanged periodic loungeStatus messages so idle polls and
	// session rebinds do not repeat identical lines to the persistent log.
	lastLoungeStatus loungeStatusSig
}

type loungeStatusSig struct {
	seen   bool
	phones int
	match  string
	ui     string
	keys   string
}

// tellEvery is how often the phones are told where a playing video is, between its changes: they move
// their bar on by themselves, and this keeps it from drifting.
const tellEvery = 10 * time.Second

// current is the session the phones are on now, for what the player does to be told to them.
func (f *Feature) current() *session {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sess
}

// tell sends to the phones on the current session, if there is one, without holding anything up: the
// session's sender posts it in its turn (session.queue).
func (f *Feature) tell(out ...outgoing) {
	if s := f.current(); s != nil {
		s.queue(out...)
	}
}

// phones is a loungeStatus's count of phones: when the last one has left and the switch for it is on,
// the phones' video stops, as a TV's cast does when the phone disconnects.
func (f *Feature) phones(n int) {
	if n < 0 {
		return
	}
	was := f.pb.phones
	f.pb.phones = n
	if n == 0 && was > 0 {
		f.volume.flush()
	}
	if n == 0 && was > 0 && f.stopsWithPhone() {
		if _, ok := f.ours(); ok {
			slog.Info("ytcast: the last phone left, the video stops")
		}
		f.stopOwn()
	}
}

// stopOwn stops the phones' video, if it is the one up, and tells them nothing plays.
func (f *Feature) stopOwn() {
	if f.pb.id != "" {
		if f.pb.vid != 0 {
			f.pb.player.StopID(f.pb.vid)
		}
		f.stopped()
	}
}

// setPlaylist is a phone sending a video (and the queue it is in): it plays from where the phone was.
func (f *Feature) setPlaylist(fl map[string]string) {
	id := fl["videoId"]
	queue := splitIDs(fl["videoIds"])
	idxStr := fl["currentIndex"]
	if idxStr == "" {
		idxStr = fl["index"]
	}
	index, _ := strconv.Atoi(idxStr)
	if len(queue) == 0 && id != "" && videoIDRe.MatchString(id) {
		queue, index = []string{id}, 0
	}
	if index < 0 || index >= len(queue) || (id != "" && queue[index] != id) {
		index = max(0, indexOf(queue, id))
	}
	start := seconds(fl["currentTime"])
	f.pb.queue, f.pb.index, f.pb.list = queue, index, fl["listId"]
	params := fl["playerParams"]
	if params == "" {
		params = fl["params"]
	}
	f.pb.ctt, f.pb.params = fl["ctt"], params
	if len(queue) == 0 {
		f.stopOwn()
		return
	}
	f.playIndex(index, start)
}

// updatePlaylist is the queue changed on a phone: what plays plays on unless the phone named a new
// video to switch to.
func (f *Feature) updatePlaylist(fl map[string]string) {
	queue := splitIDs(fl["videoIds"])
	f.pb.queue, f.pb.list = queue, fl["listId"]
	if v, ok := fl["playerParams"]; ok {
		f.pb.params = v
	} else if v, ok := fl["params"]; ok {
		f.pb.params = v
	}
	if v, ok := fl["ctt"]; ok {
		f.pb.ctt = v
	}
	if id := strings.TrimSpace(fl["videoId"]); videoIDRe.MatchString(id) && id != f.pb.id {
		if i := indexOf(queue, id); i >= 0 {
			f.playIndex(i, seconds(fl["currentTime"]))
			return
		}
	}
	if i := indexOf(queue, f.pb.id); i >= 0 {
		f.pb.index = i
	} else if f.pb.ended {
		// The ended video was taken off the queue: there is nothing left to play again.
		f.stopped()
	}
	f.tell(f.navMessage())
}

// addVideo appends a video to the queue (or inserts it right after the current video when next is
// true), starting playback if nothing is currently playing.
func (f *Feature) addVideo(id string, next bool) {
	id = strings.TrimSpace(id)
	if !videoIDRe.MatchString(id) {
		return
	}
	if len(f.pb.queue) == 0 || f.pb.id == "" || f.pb.ended {
		f.pb.queue = append(f.pb.queue, id)
		f.playIndex(len(f.pb.queue)-1, 0)
		return
	}
	if next && f.pb.index >= 0 && f.pb.index < len(f.pb.queue) {
		at := f.pb.index + 1
		f.pb.queue = append(f.pb.queue, "")
		copy(f.pb.queue[at+1:], f.pb.queue[at:])
		f.pb.queue[at] = id
	} else {
		f.pb.queue = append(f.pb.queue, id)
	}
	f.tell(f.navMessage())
}

// removeVideo drops id from the queue, keeping index pointed at the video still playing.
func (f *Feature) removeVideo(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	out := f.pb.queue[:0]
	for _, x := range f.pb.queue {
		if x != id {
			out = append(out, x)
		}
	}
	f.pb.queue = out
	if i := indexOf(f.pb.queue, f.pb.id); i >= 0 {
		f.pb.index = i
	} else if f.pb.ended {
		f.stopped()
	} else {
		// Active video removed from queue while still playing: step index back one slot so
		// "next" advances to the item that shifted into its place.
		f.pb.index = max(-1, min(f.pb.index-1, len(f.pb.queue)-1))
	}
	f.tell(f.navMessage())
}

// playIndex plays the queue's video at index, from start. The video is found under the receiver's own
// context, not the session's: a session opened again meanwhile does not cancel it.
func (f *Feature) playIndex(index int, start time.Duration) {
	if index < 0 || index >= len(f.pb.queue) {
		return
	}
	f.mu.Lock()
	ctx := f.runCtx
	f.mu.Unlock()
	if ctx == nil || ctx.Err() != nil {
		return
	}
	if f.pb.cancel != nil {
		f.pb.cancel()
	}
	if f.pb.vid != 0 {
		// Once the next request owns the controls, the old video must not be left playing
		// without an owner if the lookup fails or the phone disconnects.
		f.pb.player.StopID(f.pb.vid)
	}
	f.pb.index = index
	f.pb.id = f.pb.queue[index]
	f.pb.vid = 0
	f.pb.ended = false
	f.pb.dur = 0
	f.pb.lastPhase = ""
	f.pb.cpn = nonce()
	f.pb.gen++
	gen, id := f.pb.gen, f.pb.id
	f.tell(f.nowPlaying(stLoading, start, 0), f.navMessage())

	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	f.pb.cancel = cancel
	f.pb.lookups.Add(1)
	go func() {
		defer f.pb.lookups.Done()
		defer cancel()
		t := time.Now()
		s, err := f.pb.resolve(rctx, id)
		f.pb.mu.Lock()
		defer f.pb.mu.Unlock()
		if gen != f.pb.gen || ctx.Err() != nil {
			return
		}
		f.pb.cancel = nil
		if err != nil {
			slog.Warn("ytcast: lookup failed", "request", gen, "reason", failure(err))
			f.stopped()
			return
		}
		slog.Info("ytcast: playing", "request", gen, "lines", s.pick.height, "fps", s.pick.fps, "own sound", s.audio != "",
			"found in", time.Since(t).Round(time.Millisecond))
		vid, err := f.pb.player.Play(video.Request{URL: s.url, Title: s.title, Origin: video.FromHomeAssistant, Start: start, Audio: s.audio})
		if err != nil {
			slog.Warn("ytcast: the player would not play it", "request", gen, "reason", failure(err))
			f.stopped()
			return
		}
		f.pb.vid = vid
		f.pb.dur = s.dur
		notifyVideoObserver(id, vid)
		// What the player said before the video was known as the phones' (a start that failed at
		// once) is looked at now.
		f.videoChangedLocked()
	}()
}

// stopped is the video up gone: nothing plays for the phones now.
func (f *Feature) stopped() {
	if f.pb.cancel != nil {
		f.pb.cancel()
		f.pb.cancel = nil
	}
	f.pb.id, f.pb.vid = "", 0
	f.pb.ctt, f.pb.params = "", ""
	f.pb.dur = 0
	f.pb.ended = false
	f.pb.lastPhase = ""
	f.pb.gen++
	f.tell(outgoing{"nowPlaying", map[string]string{}})
}

// ours is the player's state, and whether the video up there is the phones'.
func (f *Feature) ours() (video.State, bool) {
	st := f.pb.player.State()
	return st, f.pb.vid != 0 && st.ID == f.pb.vid
}

// videoChanged is the player telling something changed: the phones are told what of it is theirs, and
// a video of theirs that played to its end makes way for the next in the queue.
func (f *Feature) videoChanged() {
	f.pb.mu.Lock()
	defer f.pb.mu.Unlock()
	f.videoChangedLocked()
}

func (f *Feature) videoChangedLocked() {
	vid := f.pb.vid
	if vid == 0 {
		return
	}
	st := f.pb.player.State()
	// Another video's length says nothing of this one's.
	if st.ID == vid && st.Dur > 0 {
		f.pb.dur = st.Dur
	}
	switch {
	case st.Ended == vid && !f.pb.ended:
		dur := f.pb.dur
		if st.ID != vid && st.Active() {
			// Another video already has the screen: nothing is held or played over it.
			f.tell(f.stateMsg(stEnded, dur, dur))
			f.stopped()
			return
		}
		f.pb.ended = true
		next := f.pb.index + 1
		hasNext := next < len(f.pb.queue)
		out := []outgoing{f.stateMsg(stEnded, dur, dur)}
		if !hasNext {
			// The phone stays connected to a video that has ended, not to one at 0 of 0.
			out = append(out, f.nowPlaying(stEnded, dur, dur))
		}
		f.tell(out...)
		if hasNext {
			f.pb.ctt, f.pb.params = "", ""
			f.playIndex(next, 0)
		}
		return
	case st.Failed == vid:
		slog.Warn("ytcast: the video stopped", "request", f.pb.gen)
		f.stopped()
		return
	case st.ID != vid:
		// Something else took the screen (a call, another video): the phones' video is gone.
		if st.Active() || !f.pb.ended {
			f.stopped()
			return
		}
		return
	}
	changed := st.Phase != f.pb.lastPhase
	f.pb.lastPhase = st.Phase
	if changed {
		pstate := phaseState(st.Phase)
		if st.Phase == video.Playing {
			f.tell(f.nowPlaying(pstate, st.Pos, st.Dur), f.stateMsg(pstate, st.Pos, st.Dur))
		} else {
			f.tell(f.stateMsg(pstate, st.Pos, st.Dur))
		}
	}
}

// keepTelling tells the phones where a playing video is now and then, until ctx ends.
func (f *Feature) keepTelling(ctx context.Context) {
	for after(ctx, tellEvery) {
		f.pb.mu.Lock()
		if st, ok := f.ours(); ok && st.Phase == video.Playing {
			f.tell(f.nowPlaying(stPlaying, st.Pos, st.Dur), f.stateMsg(stPlaying, st.Pos, st.Dur))
		}
		f.pb.mu.Unlock()
	}
}

func phaseState(p video.Phase) int {
	switch p {
	case video.Playing:
		return stPlaying
	case video.Paused:
		return stPaused
	case video.Loading, video.Asking:
		return stLoading
	}
	return stIdle
}

// stateMsg is onStateChange: where the video is.
func (f *Feature) stateMsg(state int, pos, dur time.Duration) outgoing {
	cpn := f.pb.cpn
	fl := map[string]string{
		"state":             strconv.Itoa(state),
		"currentTime":       secs(pos),
		"duration":          secs(dur),
		"loadedTime":        secs(dur),
		"seekableStartTime": "0",
		"seekableEndTime":   secs(dur),
		"cpn":               cpn,
	}
	if state == stPlaying || state == stPaused {
		fl["playabilityStatus"] = "OK"
	}
	return outgoing{"onStateChange", fl}
}

// nowPlaying is what is up and where it is, or nothing.
func (f *Feature) nowPlaying(state int, pos, dur time.Duration) outgoing {
	if f.pb.id == "" {
		return outgoing{"nowPlaying", map[string]string{}}
	}
	fl := map[string]string{
		"videoId":           f.pb.id,
		"currentTime":       secs(pos),
		"duration":          secs(dur),
		"loadedTime":        secs(dur),
		"seekableStartTime": "0",
		"seekableEndTime":   secs(dur),
		"state":             strconv.Itoa(state),
		"cpn":               f.pb.cpn,
		"currentIndex":      strconv.Itoa(f.pb.index),
	}
	if f.pb.list != "" {
		fl["listId"] = f.pb.list
	}
	if f.pb.ctt != "" {
		fl["ctt"] = f.pb.ctt
	}
	if f.pb.params != "" {
		fl["playerParams"] = f.pb.params
		fl["params"] = f.pb.params
	}
	if state == stPlaying || state == stPaused {
		fl["playabilityStatus"] = "OK"
	}
	fl["allowLike"] = "true"
	fl["allowDislike"] = "true"
	if len(f.pb.queue) > 0 {
		fl["mdxExpandedReceiverVideoIdList"] = strings.Join(f.pb.queue, ",")
	} else {
		fl["mdxExpandedReceiverVideoIdList"] = f.pb.id
	}
	return outgoing{"nowPlaying", fl}
}

// nowPlayingNow is nowPlaying for the player as it is.
func (f *Feature) nowPlayingNow() outgoing {
	st, ok := f.ours()
	if !ok {
		if f.pb.id != "" {
			if f.pb.ended {
				return f.nowPlaying(stEnded, f.pb.dur, f.pb.dur)
			}
			return f.nowPlaying(stLoading, 0, 0)
		}
		return f.nowPlaying(stIdle, 0, 0)
	}
	return f.nowPlaying(phaseState(st.Phase), st.Pos, st.Dur)
}

// autoplayMessage reports that TV-side autoplay is unsupported (matches yt-cast-receiver).
func (f *Feature) autoplayMessage() outgoing {
	return outgoing{"onAutoplayModeChanged", map[string]string{"autoplayMode": "UNSUPPORTED"}}
}

// playlistModeMessage reports shuffle/loop disabled (matches TVHTML5).
func (f *Feature) playlistModeMessage() outgoing {
	return outgoing{"onPlaylistModeChanged", map[string]string{"shuffleEnabled": "false", "loopEnabled": "false"}}
}

// playbackSpeedMessage reports normal 1x speed (matches TVHTML5).
func (f *Feature) playbackSpeedMessage() outgoing {
	return outgoing{"onPlaybackSpeedChanged", map[string]string{"playbackSpeed": "1"}}
}

// navMessage is whether the queue has a video before and after the one up.
func (f *Feature) navMessage() outgoing {
	return outgoing{"onHasPreviousNextChanged", map[string]string{
		"hasPrevious": strconv.FormatBool(f.pb.id != "" && f.pb.index > 0),
		"hasNext":     strconv.FormatBool(f.pb.id != "" && f.pb.index+1 < len(f.pb.queue)),
	}}
}

// volumeMessage is the device's volume, as the phones count it (0 to 100).
func volumeMessage() outgoing {
	p := media.Get()
	return volumeState(p.Volume(), p.Muted())
}

func volumeState(step int, muted bool) outgoing {
	v := step * 100 / config.VolumeSteps
	return outgoing{"onVolumeChanged", map[string]string{"volume": strconv.Itoa(v), "muted": strconv.FormatBool(muted)}}
}

// command is play, pause, seek, stop, next, previous or the volume from a phone.
func (f *Feature) command(m message) {
	fl := m.fields()
	switch m.name {
	case "setPlaylist":
		f.setPlaylist(fl)
	case "updatePlaylist":
		f.updatePlaylist(fl)
	case "addVideo":
		f.addVideo(fl["videoId"], false)
	case "insertVideo":
		f.addVideo(fl["videoId"], true)
	case "removeVideo":
		f.removeVideo(fl["videoId"])
	case "clearPlaylist":
		f.pb.queue, f.pb.index = nil, 0
		if f.pb.ended {
			f.stopped()
		}
		f.tell(f.navMessage())
	case "play":
		if st, ok := f.ours(); ok {
			f.pb.player.ResumeID(st.ID)
		} else if f.pb.ended && f.upInQueue() {
			f.playIndex(f.pb.index, 0)
		}
	case "pause":
		if st, ok := f.ours(); ok {
			f.pb.player.PauseID(st.ID)
		}
	case "seekTo":
		// Lounge seekTo sends target position in newTime; fall back to currentTime if absent.
		seekStr := fl["newTime"]
		if seekStr == "" {
			seekStr = fl["currentTime"]
		}
		to := seconds(seekStr)
		st, ok := f.ours()
		if !ok {
			if f.pb.ended && f.upInQueue() {
				f.playIndex(f.pb.index, to)
			}
			return
		}
		if err := video.Get().Seek(st.ID, to); err != nil {
			slog.Info("ytcast: a seek was not made", "reason", failure(err))
			return
		}
		f.pb.lastPhase = video.Loading
		f.tell(f.stateMsg(stLoading, to, st.Dur))
	case "stopVideo":
		f.stopOwn()
	case "next", "previous":
		i := f.pb.index + 1
		if m.name == "previous" {
			i = f.pb.index - 1
		}
		f.pb.ctt, f.pb.params = "", ""
		f.playIndex(i, 0)
	case "setVolume":
		v, err := strconv.Atoi(fl["volume"])
		if err != nil || v < 0 || v > 100 {
			return
		}
		f.volume.set(media.Get(), v)
		f.tell(volumeMessage())
	case "getVolume":
		f.tell(volumeMessage())
	case "getNowPlaying":
		f.tell(f.nowPlayingNow())
	case "getPartyGamesMode":
		f.tell(outgoing{"onPartyGamesModeChanged", map[string]string{"isActive": "false"}})
	case "setAutoplayMode":
		f.tell(f.autoplayMessage())
	case "setPlaylistMode":
		f.tell(f.playlistModeMessage())
	case "getPlaybackSpeed":
		f.tell(f.playbackSpeedMessage())
	case "setPlaybackSpeed":
		if sp := strings.TrimSpace(fl["playbackSpeed"]); sp != "" {
			f.tell(outgoing{"onPlaybackSpeedChanged", map[string]string{"playbackSpeed": sp}})
		} else {
			f.tell(f.playbackSpeedMessage())
		}
	case "getSubtitlesTrack", "setSubtitlesTrack":
		f.tell(outgoing{"onSubtitlesTrackChanged", map[string]string{}})
	default:
		slog.Debug("ytcast: lounge command ignored", "message", m.name)
	}
}

// upInQueue is whether the video up is still the one at its place in the queue.
func (f *Feature) upInQueue() bool {
	return f.pb.id != "" && f.pb.index >= 0 && f.pb.index < len(f.pb.queue) && f.pb.queue[f.pb.index] == f.pb.id
}

func splitIDs(s string) []string {
	var out []string
	for _, id := range strings.Split(s, ",") {
		if id = strings.TrimSpace(id); videoIDRe.MatchString(id) {
			out = append(out, id)
		}
	}
	return out
}

func indexOf(ids []string, id string) int {
	for i, x := range ids {
		if x == id {
			return i
		}
	}
	return -1
}

// seconds reads the phones' times: seconds, with a fraction.
func seconds(s string) time.Duration {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || v < 0 || v > 1e7 {
		return 0
	}
	return time.Duration(v * float64(time.Second))
}

func secs(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', 3, 64) }

func nonce() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])[:16]
}
