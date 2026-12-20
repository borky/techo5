//go:build !dot && !spot && !panel

package ytapp

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/HuskerMinion/techo5/echod/internal/layout"
)

// Profile is one signed-in YouTube account stored locally on the device. RefreshToken and GaiaID
// stay private inside ytapp.json (mode 0600) and are never logged or sent to the UI.
type Profile struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Handle       string `json:"handle,omitempty"`
	AvatarURL    string `json:"avatar_url,omitempty"`
	GaiaID       string `json:"gaia_id,omitempty"`
	RefreshToken string `json:"refresh_token"`
}

// ProfileSummary is the safe subset of a Profile shown in the on-device UI and setup page.
type ProfileSummary struct {
	ID        string
	Name      string
	Handle    string
	AvatarURL string
	Active    bool
	NeedsAuth bool // refresh token was revoked; user should sign in again
}

// savedState lives in its own state file (ytapp.json, mode 0600) so OAuth refresh tokens stay
// completely out of upstream's config.json.
type savedState struct {
	Enabled         bool      `json:"enabled"`
	ActiveID        string    `json:"active_id,omitempty"` // "" = Guest (signed out)
	Profiles        []Profile `json:"profiles,omitempty"`
	ClientID        string    `json:"client_id,omitempty"`
	ClientSecret    string    `json:"client_secret,omitempty"`
	SponsorBlockOff bool      `json:"sponsorblock_off,omitempty"`
	DeArrowOff      bool      `json:"dearrow_off,omitempty"`
	AdBlockOff      bool      `json:"adblock_off,omitempty"`
}

// stateFile is the path to ytapp.json; a variable for tests.
var stateFile = filepath.Join(layout.StateDir, "ytapp.json")

// SetStateFileForTest redirects ytapp persistence to path for cross-package tests and returns a
// cleanup function that restores the original path and reloads state.
func SetStateFileForTest(path string) func() {
	f := Get()
	f.saveMu.Lock()
	f.mu.Lock()
	oldPath, oldState := stateFile, f.state
	stateFile = path
	f.state = loadState()
	f.mu.Unlock()
	f.saveMu.Unlock()
	return func() {
		f.saveMu.Lock()
		f.mu.Lock()
		stateFile = oldPath
		f.state = oldState
		f.mu.Unlock()
		f.saveMu.Unlock()
	}
}

func loadState() savedState {
	var s savedState
	if b, err := os.ReadFile(stateFile); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func saveState(s savedState) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	dir := filepath.Dir(stateFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".ytapp-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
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

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
