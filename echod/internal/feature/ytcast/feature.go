//go:build !dot && !panel

// Package ytcast makes a Show a screen the YouTube app casts to: it is listed in the app's Cast
// button beside the smart TVs, and a video sent to it plays full screen. Fork-only (FORK.md).
//
// The phone finds the Show the way it finds a smart TV, by DIAL: a search on the network (SSDP), the
// Show's description, and the YouTube app's launch, which carries a pairing code. The Show registers
// that code with YouTube's Lounge service, and from then on the phone and the Show talk through it:
// the phone sends the video to play and play, pause, seek and volume; the Show says what it is playing
// and where it is. Nothing on the network but the phone and the Show is involved, and no certificate:
// Google Cast, which needs a receiver Google signed, is not used.
//
// Off until it is turned on (a switch in Home Assistant): it answers anybody on the network who asks,
// as a smart TV does.
package ytcast

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	esphome "github.com/ygelfand/go-esphome-device"

	"github.com/HuskerMinion/techo5/echod/internal/component"
	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/feature/web"
	"github.com/HuskerMinion/techo5/echod/internal/layout"
)

// Here is whether this build has the receiver: a Show or a Spot. Not a Dot, which has no screen, nor a
// Panel, whose player (the Android app's) takes one address and would play YouTube's picture alone.
const Here = true

func init() {
	component.Register(component.Network, Get(), component.Order(83))
	web.Handle(pathPrefix, "", On, Get().serve)
}

// pathPrefix is where the DIAL side is on the web port: the device's description and the YouTube app.
const pathPrefix = "/ytcast/"

// Feature is the receiver.
type Feature struct {
	sw     *esphome.Switch
	stops  *esphome.Switch // the video stops when the last phone leaves
	forget *esphome.Button // phones paired before are forgotten
	wake   chan struct{}
	// restart has Run open the receiver again (forget: a new screen id needs a new session).
	restart bool
	// runCtx is the receiver's while it is on: what the phones asked for is fetched under it.
	runCtx context.Context

	settings sync.Mutex // publish saved switch changes in write order
	mu       sync.Mutex
	state    saved
	// launched is told each pairing code a phone's launch brings, for the session to register.
	launched chan string
	// retry wakes a disconnected receiver without consuming the pairing code.
	retry chan struct{}
	// running is whether a phone launched the app since the receiver came on: the DIAL status says so.
	running    bool
	generation uint64 // invalidate in-flight launches on Forget or switch-off
	authGen    uint64 // bumped on account sign-in/switch/sign-out to invalidate in-flight opens
	// sess is the Lounge session open now, for what the player does to be told to the phones.
	sess *session

	pb     playback
	volume volumeSaver
}

// saved is the receiver's own file in the state folder (stateFile): whether it is on, and the ids
// YouTube knows this screen by, made once and kept so that a phone that cast here before finds the
// same screen again. Its own file rather than the settings, as a fork-only feature: upstream's
// settings stay as upstream keeps them.
type saved struct {
	On bool `json:"on"`
	// KeepPlaying is the video playing on when the last phone leaves; off (the default), it stops.
	KeepPlaying  bool   `json:"keep_playing,omitempty"`
	ScreenID     string `json:"screen_id,omitempty"`
	ScreenSecret string `json:"screen_id_secret,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
}

var (
	once   sync.Once
	shared *Feature
)

// Get is the receiver.
func Get() *Feature {
	once.Do(func() {
		shared = &Feature{wake: make(chan struct{}, 1), launched: make(chan string, 4), retry: make(chan struct{}, 1)}
		shared.pb.resolve = resolve
		shared.pb.player = video.Get()
		shared.sw = &esphome.Switch{
			Base:      esphome.Base{ObjectID: "youtube_cast", Name: "YouTube cast", Icon: "mdi:youtube", Category: esphome.CategoryConfig},
			OnCommand: shared.Set,
		}
		shared.stops = &esphome.Switch{
			Base: esphome.Base{ObjectID: "youtube_cast_stops_with_phone", Name: "YouTube cast stops with the phone",
				Icon: "mdi:cellphone-remove", Category: esphome.CategoryConfig},
			OnCommand: shared.SetStopsWithPhone,
		}
		shared.forget = &esphome.Button{
			Base: esphome.Base{ObjectID: "youtube_cast_forget_phones", Name: "YouTube cast forget phones",
				Icon: "mdi:cellphone-erase", Category: esphome.CategoryConfig},
			OnPress: func() { shared.Forget() },
		}
		// What the player does is looked at away from its telling: it may tell while it holds its own
		// lock, and looking reads its state.
		changes := make(chan struct{}, 1)
		video.Listen(func() {
			select {
			case changes <- struct{}{}:
			default:
			}
		})
		go func() {
			for range changes {
				shared.videoChanged()
			}
		}()
	})
	return shared
}

func (f *Feature) Name() string { return "youtube_cast" }

func (f *Feature) Entities() []esphome.Entity { return []esphome.Entity{f.sw, f.stops, f.forget} }

// Restore reads the receiver's own file; the settings hold nothing of it.
func (f *Feature) Restore(config.Config) {
	f.mu.Lock()
	f.state = load()
	on, keep := f.state.On, f.state.KeepPlaying
	f.mu.Unlock()
	f.sw.Set(on)
	f.stops.Set(!keep)
}

// StopsWithPhone is whether the phones' video stops when the last of them leaves (its switch).
func StopsWithPhone() bool { return Get().stopsWithPhone() }

// stopsWithPhone is whether the phones' video stops when the last of them leaves.
func (f *Feature) stopsWithPhone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.state.KeepPlaying
}

// change saves both switches together when the setup page submits them. No switch or receiver
// sees a change until the file has been replaced, including when a phone is forgotten.
func (f *Feature) change(edit func(*saved), forget bool) error {
	f.settings.Lock()
	defer f.settings.Unlock()
	f.mu.Lock()
	before := f.state
	edit(&f.state)
	after := f.state
	if before == after && !forget {
		f.mu.Unlock()
		return nil
	}
	if err := f.saveLocked(); err != nil {
		f.state = before
		f.mu.Unlock()
		// A controller may already show the requested position. Tell it what was kept.
		if before.On != after.On {
			f.sw.Set(before.On)
		}
		if before.KeepPlaying != after.KeepPlaying {
			f.stops.Set(!before.KeepPlaying)
		}
		slog.Error("ytcast: saving settings failed", "err", err)
		return err
	}
	if forget {
		f.restart = true
	}
	if forget || !after.On {
		f.generation++
		// Codes queued before Forget must not pair a phone with the new screen.
		clearLaunches(f.launched)
		clearLaunches(f.retry)
		f.running = false
	}
	f.mu.Unlock()
	if before.KeepPlaying != after.KeepPlaying {
		f.stops.Set(!after.KeepPlaying)
	}
	if before.On != after.On {
		f.sw.Set(after.On)
		web.Wake()
	}
	if forget || before.On != after.On {
		select {
		case f.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// The caller holds mu, excluding DIAL launches. A session can still consume a code.
func clearLaunches[T any](ch chan T) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// Configure applies the two switches on the setup page in one write.
func (f *Feature) Configure(on, stops bool) error {
	return f.change(func(s *saved) { s.On, s.KeepPlaying = on, !stops }, false)
}

// SetStopsWithPhone is its switch, from Home Assistant.
func (f *Feature) SetStopsWithPhone(on bool) {
	f.change(func(s *saved) { s.KeepPlaying = !on }, false)
}

// Forget unpairs every phone: the screen gets a new id from YouTube, and a phone paired with the old
// one (YouTube keeps a pairing for good) no longer reaches the Show; a phone in the house finds it again
// by its Cast button, as the first time.
func (f *Feature) Forget() error {
	return f.change(func(s *saved) { s.ScreenID, s.ScreenSecret = "", "" }, true)
}

// On is whether the receiver is on now.
func On() bool {
	f := Get()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state.On
}

// Set is the switch, from Home Assistant.
func (f *Feature) Set(on bool) {
	f.change(func(s *saved) { s.On = on }, false)
}

// ids are the screen's and the device's ids, the device's made now if there is none yet. The
// screen's comes from YouTube (lounge.go), and is empty until it has.
func (f *Feature) ids() (screen, secret, device string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state.DeviceID == "" {
		f.state.DeviceID = newUUID()
		if err := f.saveLocked(); err != nil {
			slog.Warn("ytcast: saving the device id failed", "err", err)
		}
	}
	return f.state.ScreenID, f.state.ScreenSecret, f.state.DeviceID
}

func (f *Feature) setScreenID(id, secret string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// A response already on its way when Forget was pressed belongs to the old run.
	if f.restart || !f.state.On {
		return context.Canceled
	}
	old := f.state
	f.state.ScreenID, f.state.ScreenSecret = id, secret
	if err := f.saveLocked(); err != nil {
		f.state = old
		return err
	}
	return nil
}

// Run keeps the receiver up while the switch is on: the DIAL answers on the network and the session
// with YouTube's Lounge service.
func (f *Feature) Run(ctx context.Context) error {
	for {
		if On() {
			rctx, cancel := context.WithCancel(ctx)
			f.mu.Lock()
			f.runCtx, f.restart = rctx, false
			f.mu.Unlock()
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); f.announce(rctx) }()
			go func() { defer wg.Done(); f.lounge(rctx) }()
			for On() && ctx.Err() == nil && !f.restarting() {
				select {
				case <-ctx.Done():
				case <-f.wake:
				}
			}
			cancel()
			wg.Wait()
			f.mu.Lock()
			f.running, f.runCtx = false, nil
			again := f.restart
			f.mu.Unlock()
			f.endPlayback()
			if again && On() && ctx.Err() == nil {
				continue // forget: open again with a new screen id
			}
			slog.Info("ytcast: receiver off")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-f.wake:
		}
	}
}

// Once the session has exited and runCtx is nil, no new lookup can start. Wait outside the
// playback lock so canceled lookups can come back and discard their results.
func (f *Feature) endPlayback() {
	f.pb.mu.Lock()
	f.stopOwn()
	f.pb.queue, f.pb.list, f.pb.phones = nil, "", -1
	f.pb.mu.Unlock()
	f.pb.lookups.Wait()
	f.volume.flush()
}

func (f *Feature) restarting() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restart
}

// friendlyName is what the YouTube app lists the device as.
func friendlyName() string {
	if n := config.Get().Device.Name; n != "" {
		return n
	}
	return layout.DefaultName
}

// stateFile is the receiver's own file; a variable for the tests.
var stateFile = filepath.Join(layout.StateDir, "ytcast.json")

func load() saved {
	var s saved
	if b, err := os.ReadFile(stateFile); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func (f *Feature) saveLocked() error {
	b, err := json.Marshal(f.state)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(stateFile), ".ytcast-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(b)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), stateFile)
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// after waits d or until ctx ends, and says whether ctx is still going.
func after(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
