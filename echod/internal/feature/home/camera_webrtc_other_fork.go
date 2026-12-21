//go:build dot || panel

package home

import (
	"context"
	"image"
	"io"
	"sync/atomic"

	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
)

const webrtcSupported = false

type webrtcAudioSlot struct {
	entity    string
	gen       uint64
	token     media.OverToken
	lost      bool
	recovered bool
}

func webrtcFailedLately(string) bool                { return false }
func canPrepareWebRTCAudio(string, bool, bool) bool { return false }

func (f *Feature) registerWebRTCAudioSlotLocked(string, uint64) *webrtcAudioSlot { return nil }
func (f *Feature) failWebRTCAudioSlotLocked()                                    {}
func (f *Feature) clearWebRTCAudioSlot(*webrtcAudioSlot)                         {}
func (f *Feature) acceptWebRTCSound(string, media.OverToken, *webrtcAudioSlot)   {}

func (f *Feature) webrtcSoundOpener(string) (func(context.Context) (io.ReadCloser, error), *webrtcAudioSlot) {
	return nil, nil
}

func (f *Feature) tryWebRTCStream(context.Context, string, uint64, <-chan image.Point, bool, *webrtcAudioSlot, *atomic.Bool) (bool, bool, bool, image.Point) {
	return false, false, false, image.Point{}
}
