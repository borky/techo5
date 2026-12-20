//go:build !dot && !panel

package ytcast

import (
	"context"
	"sync"
)

// AuthProvider supplies optional YouTube OAuth credentials from feature/ytapp so the Lounge
// receiver binds as a signed-in TV screen (MATCHES_RECEIVER) and stream resolution can try
// authenticated TVHTML5 before anonymous fallback clients. Fork-only (FORK.md).
type AuthProvider interface {
	ActiveAuth(ctx context.Context) (accessToken, gaiaID string, ok bool)
	ForceRefreshAuth(ctx context.Context) (accessToken, gaiaID string, ok bool)
	OnAuthChange(fn func())
}

var (
	authMu         sync.RWMutex
	authProvider   AuthProvider
	videoObserver  func(videoID string, playerID uint64)
	adBlockChecker func() bool
)

// RegisterAuth attaches an AuthProvider (called by feature/ytapp at init).
func RegisterAuth(p AuthProvider) {
	authMu.Lock()
	authProvider = p
	authMu.Unlock()
	if p != nil {
		p.OnAuthChange(func() {
			Get().authChanged()
		})
	}
}

// RegisterAdBlockChecker attaches a predicate reporting whether stream AdBlock filtering is
// active (defaults to true when no checker is registered).
func RegisterAdBlockChecker(fn func() bool) {
	authMu.Lock()
	adBlockChecker = fn
	authMu.Unlock()
}

func streamAdBlockOn() bool {
	authMu.RLock()
	fn := adBlockChecker
	authMu.RUnlock()
	if fn == nil {
		return true
	}
	return fn()
}

// RegisterVideoObserver attaches a callback notified whenever ytcast starts playing a YouTube
// video on the video player (used by feature/ytapp for SponsorBlock segment skipping).
func RegisterVideoObserver(fn func(videoID string, playerID uint64)) {
	authMu.Lock()
	videoObserver = fn
	authMu.Unlock()
}

func notifyVideoObserver(videoID string, playerID uint64) {
	authMu.RLock()
	fn := videoObserver
	authMu.RUnlock()
	if fn != nil {
		fn(videoID, playerID)
	}
}

func currentAuth(ctx context.Context) (token, gaia string, ok bool) {
	authMu.RLock()
	p := authProvider
	authMu.RUnlock()
	if p == nil {
		return "", "", false
	}
	return p.ActiveAuth(ctx)
}

func refreshAuth(ctx context.Context) (token, gaia string, ok bool) {
	authMu.RLock()
	p := authProvider
	authMu.RUnlock()
	if p == nil {
		return "", "", false
	}
	return p.ForceRefreshAuth(ctx)
}

// ResolveStream exposes ytcast's authenticated + 4-client fallback stream resolver to feature/ytapp
// so both Cast and the standalone YouTube app share one stream selection implementation.
func ResolveStream(ctx context.Context, videoID string) (streamURL, audioURL, title string, err error) {
	s, err := resolve(ctx, videoID)
	if err != nil {
		return "", "", "", err
	}
	return s.url, s.audio, s.title, nil
}
