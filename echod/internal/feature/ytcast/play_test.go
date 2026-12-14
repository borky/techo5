//go:build !dot && !panel

package ytcast

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
)

type testScreen struct {
	state  video.State
	played []string
}

func (s *testScreen) State() video.State { return s.state }

func (s *testScreen) Play(req video.Request) (uint64, error) {
	s.played = append(s.played, req.Title)
	s.state = video.State{ID: uint64(len(s.played)), Phase: video.Playing}
	return s.state.ID, nil
}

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

func TestFailureDoesNotDescribeTheVideo(t *testing.T) {
	const private = "private-video-and-query"
	for _, err := range []error{errors.New(private), fmt.Errorf("%s: %w", private, errNotPlayable)} {
		if strings.Contains(failure(err), private) {
			t.Fatal("raw lookup details reached the log")
		}
	}
}
