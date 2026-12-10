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

// playback is the queue the phones sent and what of it plays.
type playback struct {
	mu    sync.Mutex
	queue []string // the videos' ids, in the phones' order
	index int      // which of them is up
	list  string   // the phones' id for the queue
	id    string   // the video up, by YouTube's id; "" for none
	vid   uint64   // the player's id for it, once the player has it
	cpn   string   // a nonce the phones tell one playing from another by
	gen   int      // each video asked for counts one: a resolve finished for an older one is dropped
	ended bool     // the video up played to its end
	// lastSent is what the phones were last told, so a change is told once.
	lastPhase video.Phase
	// phones is how many phones the last loungeStatus listed, -1 before one did.
	phones int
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
	f.pb.mu.Lock()
	was := f.pb.phones
	f.pb.phones = n
	f.pb.mu.Unlock()
	if n == 0 && was > 0 && f.stopsWithPhone() {
		if _, ok := f.ours(); ok {
			slog.Info("ytcast: the last phone left, the video stops")
		}
		f.stopOwn()
	}
}

// stopOwn stops the phones' video, if it is the one up, and tells them nothing plays.
func (f *Feature) stopOwn() {
	if st, ok := f.ours(); ok {
		video.StopID(st.ID)
	}
	f.pb.mu.Lock()
	had := f.pb.id != ""
	f.pb.mu.Unlock()
	if had {
		f.stopped()
	}
}

// setPlaylist is a phone sending a video (and the queue it is in): it plays from where the phone was.
func (f *Feature) setPlaylist(fl map[string]string) {
	id := fl["videoId"]
	queue := splitIDs(fl["videoIds"])
	index, _ := strconv.Atoi(fl["currentIndex"])
	if len(queue) == 0 && id != "" {
		queue, index = []string{id}, 0
	}
	if index < 0 || index >= len(queue) || (id != "" && queue[index] != id) {
		index = max(0, indexOf(queue, id))
	}
	start := seconds(fl["currentTime"])
	f.pb.mu.Lock()
	f.pb.queue, f.pb.index, f.pb.list = queue, index, fl["listId"]
	f.pb.mu.Unlock()
	if len(queue) == 0 {
		return
	}
	f.playIndex(index, start)
}

// updatePlaylist is the queue changed on a phone: what plays plays on.
func (f *Feature) updatePlaylist(fl map[string]string) {
	queue := splitIDs(fl["videoIds"])
	f.pb.mu.Lock()
	f.pb.queue, f.pb.list = queue, fl["listId"]
	if i := indexOf(queue, f.pb.id); i >= 0 {
		f.pb.index = i
	}
	f.pb.mu.Unlock()
	f.tell(f.navMessage())
}

// playIndex plays the queue's video at index, from start. The video is found under the receiver's own
// context, not the session's: a session opened again meanwhile does not cancel it.
func (f *Feature) playIndex(index int, start time.Duration) {
	f.pb.mu.Lock()
	if index < 0 || index >= len(f.pb.queue) {
		f.pb.mu.Unlock()
		return
	}
	f.pb.index = index
	f.pb.id = f.pb.queue[index]
	f.pb.vid = 0
	f.pb.ended = false
	f.pb.lastPhase = ""
	f.pb.cpn = nonce()
	f.pb.gen++
	gen, id := f.pb.gen, f.pb.id
	f.pb.mu.Unlock()
	f.tell(f.nowPlaying(stLoading, start, 0), f.navMessage())

	f.mu.Lock()
	ctx := f.runCtx
	f.mu.Unlock()
	if ctx == nil {
		return
	}
	go func() {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		t := time.Now()
		s, err := resolve(rctx, id)
		f.pb.mu.Lock()
		stale := gen != f.pb.gen
		f.pb.mu.Unlock()
		if stale {
			return
		}
		if err != nil {
			slog.Warn("ytcast: the video could not be had", "video", id, "err", err)
			f.stopped()
			return
		}
		// The title at Debug: the log is not to keep what the house watches.
		slog.Debug("ytcast: found", "video", id, "title", s.title)
		slog.Info("ytcast: playing", "video", id, "lines", s.pick.height, "fps", s.pick.fps, "own sound", s.audio != "",
			"from", start.Round(time.Second), "found in", time.Since(t).Round(time.Millisecond))
		vid, err := video.Play(video.Request{URL: s.url, Title: s.title, Origin: video.FromHomeAssistant, Start: start, Audio: s.audio})
		if err != nil {
			slog.Warn("ytcast: the player would not play it", "video", id, "err", err)
			f.stopped()
			return
		}
		f.pb.mu.Lock()
		current := gen == f.pb.gen
		if current {
			f.pb.vid = vid
		}
		f.pb.mu.Unlock()
		if !current {
			// A stop or another video came while this one was starting: it is nobody's now.
			video.StopID(vid)
			return
		}
		// What the player said before the video was known as the phones' (a start that failed at
		// once) is looked at now.
		f.videoChanged()
	}()
}

// stopped is the video up gone: nothing plays for the phones now.
func (f *Feature) stopped() {
	f.pb.mu.Lock()
	f.pb.id, f.pb.vid = "", 0
	f.pb.gen++
	f.pb.mu.Unlock()
	f.tell(outgoing{"nowPlaying", map[string]string{}})
}

// ours is the player's state, and whether the video up there is the phones'.
func (f *Feature) ours() (video.State, bool) {
	st := video.Get().State()
	f.pb.mu.Lock()
	defer f.pb.mu.Unlock()
	return st, f.pb.vid != 0 && st.ID == f.pb.vid
}

// videoChanged is the player telling something changed: the phones are told what of it is theirs, and
// a video of theirs that played to its end makes way for the next in the queue.
func (f *Feature) videoChanged() {
	st := video.Get().State()
	f.pb.mu.Lock()
	vid := f.pb.vid
	if vid == 0 {
		f.pb.mu.Unlock()
		return
	}
	switch {
	case st.Ended == vid && !f.pb.ended:
		f.pb.ended = true
		next := f.pb.index + 1
		hasNext := next < len(f.pb.queue)
		f.pb.mu.Unlock()
		f.tell(f.stateMsg(stEnded, st.Dur, st.Dur))
		if hasNext {
			f.playIndex(next, 0)
		}
		return
	case st.Failed == vid:
		f.pb.mu.Unlock()
		slog.Warn("ytcast: the video stopped", "err", st.Err)
		f.stopped()
		return
	case st.ID != vid:
		// Something else took the screen (a call, another video): the phones' video is gone.
		if st.Active() {
			f.pb.mu.Unlock()
			f.stopped()
			return
		}
		f.pb.mu.Unlock()
		return
	}
	changed := st.Phase != f.pb.lastPhase
	f.pb.lastPhase = st.Phase
	f.pb.mu.Unlock()
	if changed {
		f.tell(f.stateMsg(phaseState(st.Phase), st.Pos, st.Dur))
	}
}

// keepTelling tells the phones where a playing video is now and then, until ctx ends.
func (f *Feature) keepTelling(ctx context.Context) {
	for after(ctx, tellEvery) {
		if st, ok := f.ours(); ok && st.Phase == video.Playing {
			f.tell(f.stateMsg(stPlaying, st.Pos, st.Dur))
		}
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
	f.pb.mu.Lock()
	cpn := f.pb.cpn
	f.pb.mu.Unlock()
	return outgoing{"onStateChange", map[string]string{
		"state":             strconv.Itoa(state),
		"currentTime":       secs(pos),
		"duration":          secs(dur),
		"loadedTime":        secs(dur),
		"seekableStartTime": "0",
		"seekableEndTime":   secs(dur),
		"cpn":               cpn,
	}}
}

// nowPlaying is what is up and where it is, or nothing.
func (f *Feature) nowPlaying(state int, pos, dur time.Duration) outgoing {
	f.pb.mu.Lock()
	defer f.pb.mu.Unlock()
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
	return outgoing{"nowPlaying", fl}
}

// nowPlayingNow is nowPlaying for the player as it is.
func (f *Feature) nowPlayingNow() outgoing {
	st, ok := f.ours()
	if !ok {
		f.pb.mu.Lock()
		loading := f.pb.id != ""
		f.pb.mu.Unlock()
		if loading {
			return f.nowPlaying(stLoading, 0, 0)
		}
		return f.nowPlaying(stIdle, 0, 0)
	}
	return f.nowPlaying(phaseState(st.Phase), st.Pos, st.Dur)
}

// navMessage is whether the queue has a video before and after the one up.
func (f *Feature) navMessage() outgoing {
	f.pb.mu.Lock()
	defer f.pb.mu.Unlock()
	return outgoing{"onHasPreviousNextChanged", map[string]string{
		"hasPrevious": strconv.FormatBool(f.pb.id != "" && f.pb.index > 0),
		"hasNext":     strconv.FormatBool(f.pb.id != "" && f.pb.index+1 < len(f.pb.queue)),
	}}
}

// volumeMessage is the device's volume, as the phones count it (0 to 100).
func volumeMessage() outgoing {
	v := media.Get().Volume() * 100 / config.VolumeSteps
	return outgoing{"onVolumeChanged", map[string]string{"volume": strconv.Itoa(v), "muted": "false"}}
}

// command is play, pause, seek, stop, next, previous or the volume from a phone.
func (f *Feature) command(m message) {
	fl := m.fields()
	switch m.name {
	case "setPlaylist":
		f.setPlaylist(fl)
	case "updatePlaylist":
		f.updatePlaylist(fl)
	case "play":
		if _, ok := f.ours(); ok {
			video.Resume()
		}
	case "pause":
		if _, ok := f.ours(); ok {
			video.Pause()
		}
	case "seekTo":
		st, ok := f.ours()
		if !ok {
			return
		}
		to := seconds(fl["newTime"])
		if err := video.Get().Seek(st.ID, to); err != nil {
			slog.Info("ytcast: a seek was not made", "to", to.Round(time.Second), "err", err)
			return
		}
		f.tell(f.stateMsg(stLoading, to, st.Dur))
	case "stopVideo":
		f.stopOwn()
	case "next", "previous":
		f.pb.mu.Lock()
		i := f.pb.index + 1
		if m.name == "previous" {
			i = f.pb.index - 1
		}
		f.pb.mu.Unlock()
		f.playIndex(i, 0)
	case "setVolume":
		v, err := strconv.Atoi(fl["volume"])
		if err != nil || v < 0 || v > 100 {
			return
		}
		media.Get().Set((v*config.VolumeSteps + 50) / 100)
		f.tell(volumeMessage())
	case "getVolume":
		f.tell(volumeMessage())
	case "getNowPlaying":
		f.tell(f.nowPlayingNow())
	}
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
