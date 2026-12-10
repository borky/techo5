//go:build !dot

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

func init() {
	if !video.Here {
		return
	}
	component.Register(component.Network, Get(), component.Order(83))
	web.Handle(pathPrefix, "", On, Get().serve)
}

// pathPrefix is where the DIAL side is on the web port: the device's description and the YouTube app.
const pathPrefix = "/ytcast/"

// Feature is the receiver.
type Feature struct {
	sw   *esphome.Switch
	wake chan struct{}

	mu    sync.Mutex
	state saved
	// launched is told each pairing code a phone's launch brings, for the session to register.
	launched chan string
	// running is whether a phone launched the app since the receiver came on: the DIAL status says so.
	running bool
	// sess is the Lounge session open now, for what the player does to be told to the phones.
	sess *session

	pb playback
}

// saved is the receiver's own file in the state folder (stateFile): whether it is on, and the ids
// YouTube knows this screen by, made once and kept so that a phone that cast here before finds the
// same screen again. Its own file rather than the settings, as a fork-only feature: upstream's
// settings stay as upstream keeps them.
type saved struct {
	On       bool   `json:"on"`
	ScreenID string `json:"screen_id,omitempty"`
	DeviceID string `json:"device_id,omitempty"`
}

var (
	once   sync.Once
	shared *Feature
)

// Get is the receiver.
func Get() *Feature {
	once.Do(func() {
		shared = &Feature{wake: make(chan struct{}, 1), launched: make(chan string, 4)}
		shared.sw = &esphome.Switch{
			Base:      esphome.Base{ObjectID: "youtube_cast", Name: "YouTube cast", Icon: "mdi:youtube", Category: esphome.CategoryConfig},
			OnCommand: shared.Set,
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

func (f *Feature) Entities() []esphome.Entity { return []esphome.Entity{f.sw} }

// Restore reads the receiver's own file; the settings hold nothing of it.
func (f *Feature) Restore(config.Config) {
	f.mu.Lock()
	f.state = load()
	on := f.state.On
	f.mu.Unlock()
	f.sw.Set(on)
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
	f.mu.Lock()
	f.state.On = on
	err := f.saveLocked()
	f.mu.Unlock()
	if err != nil {
		slog.Error("saving a setting failed", "setting", "youtube_cast", "err", err)
	}
	f.sw.Set(on)
	slog.Info("setting changed", "setting", "youtube_cast", "using", on)
	web.Wake()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// ids are the screen's and the device's ids, the device's made now if there is none yet. The
// screen's comes from YouTube (lounge.go), and is empty until it has.
func (f *Feature) ids() (screen, device string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state.DeviceID == "" {
		f.state.DeviceID = newUUID()
		if err := f.saveLocked(); err != nil {
			slog.Warn("ytcast: saving the device id failed", "err", err)
		}
	}
	return f.state.ScreenID, f.state.DeviceID
}

func (f *Feature) setScreenID(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state.ScreenID = id
	if err := f.saveLocked(); err != nil {
		slog.Warn("ytcast: saving the screen id failed", "err", err)
	}
}

// Run keeps the receiver up while the switch is on: the DIAL answers on the network and the session
// with YouTube's Lounge service.
func (f *Feature) Run(ctx context.Context) error {
	for {
		if On() {
			rctx, cancel := context.WithCancel(ctx)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); f.announce(rctx) }()
			go func() { defer wg.Done(); f.lounge(rctx) }()
			for On() && ctx.Err() == nil {
				select {
				case <-ctx.Done():
				case <-f.wake:
				}
			}
			cancel()
			wg.Wait()
			f.mu.Lock()
			f.running = false
			f.mu.Unlock()
			slog.Info("ytcast: receiver off")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-f.wake:
		}
	}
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
	tmp := stateFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, stateFile)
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
