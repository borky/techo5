//go:build !dot && !panel

package ytcast

import (
	"os"
	"path/filepath"
	"testing"

	esphome "github.com/ygelfand/go-esphome-device"
)

func TestSettingsOnlyChangeAfterSaving(t *testing.T) {
	old := stateFile
	t.Cleanup(func() { stateFile = old })
	stateFile = filepath.Join(t.TempDir(), "receiver.json")
	before := saved{ScreenID: "paired", ScreenSecret: "example"}
	f := &Feature{state: before, wake: make(chan struct{}, 1), sw: &esphome.Switch{}, stops: &esphome.Switch{}}
	f.stops.Set(true)
	// A directory in the file's place lets the write succeed but the rename fail.
	if err := os.Mkdir(stateFile, 0700); err != nil {
		t.Fatal(err)
	}
	if f.Configure(true, false) == nil || f.Forget() == nil {
		t.Fatal("a failed save was reported as successful")
	}
	// A controller that optimistically flipped its switches must get the saved values back.
	f.sw.Set(true)
	f.stops.Set(false)
	f.Set(true)
	f.SetStopsWithPhone(false)
	if f.state != before || f.restart || len(f.wake) != 0 || f.sw.Get() || !f.stops.Get() {
		t.Fatal("failed change reached the receiver or its switches")
	}
	if err := os.Remove(stateFile); err != nil {
		t.Fatal(err)
	}
	if err := f.Configure(true, false); err != nil {
		t.Fatal(err)
	}
	if got := load(); !got.On || !got.KeepPlaying || got.ScreenID != before.ScreenID || !f.sw.Get() || f.stops.Get() {
		t.Fatal("both switches must be saved together without forgetting the screen")
	}
	if err := f.Forget(); err != nil {
		t.Fatal(err)
	}
	if load().ScreenID != "" || load().ScreenSecret != "" || !f.restart {
		t.Fatal("forgotten screen survived the save")
	}
	if err := f.setScreenID("late", "late"); err == nil || load().ScreenID != "" || f.state.ScreenID != "" {
		t.Fatal("a late response restored the screen after Forget")
	}
}
