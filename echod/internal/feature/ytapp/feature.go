//go:build !dot && !spot && !panel

// Package ytapp provides a standalone, multi-user native YouTube app for rectangular TECHO5
// screens (Show 5/8, ThinkSmart, Skylight). Fork-only (FORK.md).
//
// Accounts sign in via YouTube's TV OAuth 2.0 Device Authorization Grant (QR code + short code at
// google.com/device), stored privately in ytapp.json (mode 0600). When an account is active, ytapp
// supplies its Bearer token and obfuscatedGaiaId to feature/ytcast so YouTube Cast binds as a
// signed-in TV receiver (MATCHES_RECEIVER) and resolves streams with authenticated TVHTML5.
package ytapp

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	esphome "github.com/ygelfand/go-esphome-device"

	"github.com/HuskerMinion/techo5/echod/internal/component"
	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/feature/ytcast"
)

// Here is whether this build includes the standalone YouTube app.
const Here = true

func init() {
	component.Register(component.Network, Get(), component.Order(82))
	ytcast.RegisterAuth(Get())
	ytcast.RegisterAdBlockChecker(func() bool {
		f := Get()
		return !f.Enabled() || f.AdBlockEnabled()
	})
	ytcast.RegisterVideoObserver(func(videoID string, playerID uint64) {
		Get().WatchVideoForSponsorBlock(videoID, playerID)
	})
}

// Feature owns YouTube app accounts, OAuth tokens, active QR login, feed lookups and queue play.
type Feature struct {
	mu        sync.Mutex
	saveMu    sync.Mutex
	refreshMu sync.Mutex
	state     savedState
	tvCreds   oauthClientCreds
	tokens    map[string]cachedToken
	revoked   map[string]bool
	enh       enhancementState

	runCtx    context.Context
	loginMu   sync.Mutex
	loginStat LoginStatus
	loginStop context.CancelFunc

	playMu   sync.Mutex
	playGen  int
	playStop context.CancelFunc
	queue    []VideoItem
	qIndex   int
	vid      uint64
	playing  bool

	listenMu  sync.Mutex
	listeners []func()
	authCbs   []func()
}

var (
	once   sync.Once
	shared *Feature
)

// Get returns the singleton YouTube app feature.
func Get() *Feature {
	once.Do(func() {
		shared = &Feature{
			tokens:  map[string]cachedToken{},
			revoked: map[string]bool{},
		}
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

func (f *Feature) Name() string { return "youtube_app" }

func (f *Feature) Entities() []esphome.Entity { return nil }

// Restore loads ytapp.json on boot.
func (f *Feature) Restore(config.Config) {
	s := loadState()
	f.mu.Lock()
	f.state = s
	f.mu.Unlock()
}

// Run keeps a background context alive while the daemon runs.
func (f *Feature) Run(ctx context.Context) error {
	f.mu.Lock()
	f.runCtx = ctx
	f.mu.Unlock()
	go func() {
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return
		}
		f.backfillIncompleteProfiles(ctx)
	}()
	<-ctx.Done()
	f.CancelLogin()
	f.mu.Lock()
	f.runCtx = nil
	f.mu.Unlock()
	return nil
}

// backfillIncompleteProfiles refreshes missing display name, avatar, or obfuscatedGaiaId for any
// saved profile (for example accounts signed in before accounts_list parsing was fixed), then
// re-binds Lounge if the active profile gained its GAIA ID.
func (f *Feature) backfillIncompleteProfiles(ctx context.Context) {
	f.mu.Lock()
	if !f.state.Enabled {
		f.mu.Unlock()
		return
	}
	var todo []Profile
	for _, p := range f.state.Profiles {
		if p.RefreshToken != "" && (p.GaiaID == "" || strings.TrimSpace(p.Name) == "" || p.Name == "YouTube user") {
			todo = append(todo, p)
		}
	}
	f.mu.Unlock()

	for _, p := range todo {
		if ctx.Err() != nil {
			return
		}
		tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		tok, _, err := f.accessToken(tctx, p.ID, false)
		if err != nil || tok == "" {
			cancel()
			continue
		}
		name, handle, avatar, gaia := fetchAccountInfo(tctx, tok)
		cancel()
		improvedName := name != "" && name != "YouTube user" && name != p.Name
		improvedGaia := gaia != "" && gaia != p.GaiaID
		improvedMeta := (handle != "" && handle != p.Handle) || (avatar != "" && avatar != p.AvatarURL)
		if !improvedName && !improvedGaia && !improvedMeta {
			continue
		}
		var activeGaiaUpdated bool
		if err := f.mutate(func(s *savedState) {
			for i := range s.Profiles {
				if s.Profiles[i].ID != p.ID {
					continue
				}
				if improvedName {
					s.Profiles[i].Name = name
				}
				if handle != "" {
					s.Profiles[i].Handle = handle
				}
				if avatar != "" {
					s.Profiles[i].AvatarURL = avatar
				}
				if improvedGaia {
					s.Profiles[i].GaiaID = gaia
					if s.ActiveID == p.ID {
						activeGaiaUpdated = true
					}
				}
				break
			}
		}); err == nil {
			slog.Info("ytapp: profile info backfilled", "hasName", improvedName || (p.Name != "" && p.Name != "YouTube user"), "hasGaia", gaia != "")
			f.emitChanged()
			if activeGaiaUpdated {
				f.emitAuthChanged()
			}
		}
	}
}

// Enabled reports whether the standalone YouTube app is turned on in on-device settings.
func Enabled() bool { return Get().Enabled() }

// Enabled reports whether the standalone YouTube app is turned on.
func (f *Feature) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state.Enabled
}

// SetEnabled turns the standalone YouTube app on or off and saves ytapp.json.
func (f *Feature) SetEnabled(on bool) error {
	var authChanged bool
	err := f.mutate(func(s *savedState) {
		if s.Enabled != on {
			s.Enabled = on
			authChanged = s.ActiveID != ""
		}
	})
	if err == nil {
		if !on {
			f.playMu.Lock()
			if f.playStop != nil {
				f.playStop()
				f.playStop = nil
			}
			f.playGen++
			f.queue, f.qIndex, f.vid, f.playing = nil, 0, 0, false
			f.playMu.Unlock()
			f.stopSponsorWatch()
		}
		slog.Info("ytapp: setting updated", "enabled", on)
		f.emitChanged()
		if authChanged {
			f.emitAuthChanged()
		}
	}
	return err
}

// SponsorBlockEnabled reports whether automatic SponsorBlock segment skipping is enabled.
func (f *Feature) SponsorBlockEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.state.SponsorBlockOff
}

// SetSponsorBlock enables or disables automatic SponsorBlock skipping.
func (f *Feature) SetSponsorBlock(on bool) error {
	err := f.mutate(func(s *savedState) {
		s.SponsorBlockOff = !on
	})
	if err == nil {
		if !on {
			f.stopSponsorWatch()
		}
		slog.Info("ytapp: sponsorblock updated", "enabled", on)
		f.emitChanged()
	}
	return err
}

// DeArrowEnabled reports whether DeArrow clickbait-free titles are enabled in YouTube feeds.
func (f *Feature) DeArrowEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.state.DeArrowOff
}

// SetDeArrow enables or disables DeArrow titles.
func (f *Feature) SetDeArrow(on bool) error {
	err := f.mutate(func(s *savedState) {
		s.DeArrowOff = !on
	})
	if err == nil {
		slog.Info("ytapp: dearrow updated", "enabled", on)
		f.emitChanged()
	}
	return err
}

// AdBlockEnabled reports whether SmartTube-style feed and stream AdBlock is enabled.
func (f *Feature) AdBlockEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.state.AdBlockOff
}

// SetAdBlock enables or disables YouTube feed and stream AdBlock.
func (f *Feature) SetAdBlock(on bool) error {
	err := f.mutate(func(s *savedState) {
		s.AdBlockOff = !on
	})
	if err == nil {
		slog.Info("ytapp: adblock updated", "enabled", on)
		f.emitChanged()
	}
	return err
}

// SetCustomOAuth stores optional user-supplied Google Cloud TV OAuth credentials (empty clears).
func (f *Feature) SetCustomOAuth(clientID, clientSecret string) error {
	cid, csec := strings.TrimSpace(clientID), strings.TrimSpace(clientSecret)
	err := f.mutate(func(s *savedState) {
		s.ClientID = cid
		s.ClientSecret = csec
	})
	if err == nil {
		f.mu.Lock()
		f.tvCreds = oauthClientCreds{}
		f.mu.Unlock()
	}
	return err
}

// HasCustomOAuth reports whether custom OAuth client credentials are saved (without exposing them).
func (f *Feature) HasCustomOAuth() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.TrimSpace(f.state.ClientID) != "" && strings.TrimSpace(f.state.ClientSecret) != ""
}

// Profiles returns safe summaries of all saved user accounts.
func (f *Feature) Profiles() []ProfileSummary {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ProfileSummary, 0, len(f.state.Profiles))
	for _, p := range f.state.Profiles {
		out = append(out, ProfileSummary{
			ID:        p.ID,
			Name:      p.Name,
			Handle:    p.Handle,
			AvatarURL: p.AvatarURL,
			Active:    p.ID == f.state.ActiveID,
			NeedsAuth: f.revoked[p.ID],
		})
	}
	return out
}

// ActiveProfile returns the currently selected signed-in account, or false in Guest mode.
func (f *Feature) ActiveProfile() (ProfileSummary, bool) {
	for _, p := range f.Profiles() {
		if p.Active {
			return p, true
		}
	}
	return ProfileSummary{}, false
}

// SwitchProfile switches the active YouTube profile ("" for Guest mode) and re-binds Cast.
func (f *Feature) SwitchProfile(id string) error {
	changed := false
	err := f.mutate(func(s *savedState) {
		if id != "" {
			ok := false
			for _, p := range s.Profiles {
				if p.ID == id {
					ok = true
					break
				}
			}
			if !ok {
				return
			}
		}
		if s.ActiveID != id {
			s.ActiveID = id
			changed = true
		}
	})
	if err == nil && changed {
		slog.Info("ytapp: active profile switched", "guest", id == "")
		f.emitChanged()
		f.emitAuthChanged()
	}
	return err
}

// RemoveProfile deletes a saved user account and clears its cached tokens.
func (f *Feature) RemoveProfile(id string) error {
	if id == "" {
		return nil
	}
	wasActive := false
	removed := false
	err := f.mutate(func(s *savedState) {
		out := make([]Profile, 0, len(s.Profiles))
		for _, p := range s.Profiles {
			if p.ID == id {
				removed = true
				if s.ActiveID == id {
					wasActive = true
				}
				continue
			}
			out = append(out, p)
		}
		s.Profiles = out
		if wasActive {
			if len(out) > 0 {
				s.ActiveID = out[0].ID
			} else {
				s.ActiveID = ""
			}
		}
	})
	if err == nil && removed {
		f.mu.Lock()
		delete(f.tokens, id)
		delete(f.revoked, id)
		f.mu.Unlock()
		slog.Info("ytapp: profile removed", "switched", wasActive)
		f.emitChanged()
		if wasActive {
			f.emitAuthChanged()
		}
	}
	return err
}

// ActiveAuth implements ytcast.AuthProvider: returns the active profile's Bearer token and GAIA ID
// when the YouTube app is enabled and a signed-in profile is selected.
func (f *Feature) ActiveAuth(ctx context.Context) (accessToken, gaiaID string, ok bool) {
	f.mu.Lock()
	enabled, active := f.state.Enabled, f.state.ActiveID
	f.mu.Unlock()
	if !enabled || active == "" {
		return "", "", false
	}
	tok, gaia, err := f.accessToken(ctx, active, false)
	if err != nil || tok == "" {
		return "", "", false
	}
	return tok, gaia, true
}

// ForceRefreshAuth implements ytcast.AuthProvider for 401 recovery.
func (f *Feature) ForceRefreshAuth(ctx context.Context) (accessToken, gaiaID string, ok bool) {
	f.mu.Lock()
	enabled, active := f.state.Enabled, f.state.ActiveID
	f.mu.Unlock()
	if !enabled || active == "" {
		return "", "", false
	}
	tok, gaia, err := f.accessToken(ctx, active, true)
	if err != nil || tok == "" {
		return "", "", false
	}
	return tok, gaia, true
}

// OnAuthChange implements ytcast.AuthProvider.
func (f *Feature) OnAuthChange(fn func()) {
	f.listenMu.Lock()
	f.authCbs = append(f.authCbs, fn)
	f.listenMu.Unlock()
}

// OnChange registers a UI wake callback when profiles, enabled state, or QR login status changes.
func (f *Feature) OnChange(fn func()) {
	f.listenMu.Lock()
	f.listeners = append(f.listeners, fn)
	f.listenMu.Unlock()
}

func (f *Feature) emitChanged() {
	f.listenMu.Lock()
	cbs := append([]func(){}, f.listeners...)
	f.listenMu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (f *Feature) emitAuthChanged() {
	f.listenMu.Lock()
	cbs := append([]func(){}, f.authCbs...)
	f.listenMu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

// StartLogin begins an asynchronous YouTube TV OAuth Device Code sign-in flow. Progress is read
// via LoginState() and wakes listeners on every state transition.
func (f *Feature) StartLogin() {
	f.CancelLogin()

	f.mu.Lock()
	baseCtx := f.runCtx
	f.mu.Unlock()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(baseCtx)

	f.loginMu.Lock()
	f.loginStop = cancel
	f.loginStat = LoginStatus{Active: true, Loading: true}
	f.loginMu.Unlock()
	f.emitChanged()

	go f.runLogin(ctx)
}

// CancelLogin stops any active QR sign-in flow and clears its state.
func (f *Feature) CancelLogin() {
	f.loginMu.Lock()
	stop := f.loginStop
	f.loginStop = nil
	f.loginStat = LoginStatus{}
	f.loginMu.Unlock()
	if stop != nil {
		stop()
	}
	f.emitChanged()
}

// LoginState returns a snapshot of the active QR sign-in flow.
func (f *Feature) LoginState() LoginStatus {
	f.loginMu.Lock()
	defer f.loginMu.Unlock()
	return f.loginStat
}

func (f *Feature) setLoginState(st LoginStatus) {
	f.loginMu.Lock()
	f.loginStat = st
	f.loginMu.Unlock()
	f.emitChanged()
}

func (f *Feature) runLogin(ctx context.Context) {
	cid, csec, err := f.tvClient(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("ytapp: tv oauth client lookup failed")
			f.setLoginState(LoginStatus{Active: true, Err: authErrorSummary(err)})
		}
		return
	}
	dc, err := requestDeviceCode(ctx, cid)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("ytapp: device code request failed")
			f.setLoginState(LoginStatus{Active: true, Err: authErrorSummary(err)})
		}
		return
	}
	verURL := dc.VerificationURL
	if verURL == "" {
		verURL = "https://www.google.com/device"
	}
	qrURL := qrActivationURL(verURL, dc.VerificationURLComplete, dc.UserCode)
	exp := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	f.setLoginState(LoginStatus{
		Active:          true,
		VerificationURL: verURL,
		QRURL:           qrURL,
		UserCode:        dc.UserCode,
		ExpiresAt:       exp,
	})

	interval := time.Duration(dc.Interval) * time.Second
	for {
		if time.Now().After(exp) {
			f.setLoginState(LoginStatus{Active: true, Err: authErrorSummary(errAuthExpired)})
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		tok, code, err := pollDeviceToken(ctx, cid, csec, dc.DeviceCode)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			// Transient network glitch: keep polling until expiry.
			continue
		}
		switch code {
		case "":
			if tok.RefreshToken == "" {
				f.setLoginState(LoginStatus{Active: true, Err: authErrorSummary(errors.New("missing refresh token"))})
				return
			}
			name, handle, avatar, gaia := fetchAccountInfo(ctx, tok.AccessToken)
			prof, err := f.upsertProfile(name, handle, avatar, gaia, tok.RefreshToken, tok.AccessToken, tok.ExpiresIn)
			if err != nil {
				f.setLoginState(LoginStatus{Active: true, Err: "Could not save account."})
				return
			}
			slog.Info("ytapp: account signed in", "hasGaia", gaia != "")
			f.setLoginState(LoginStatus{Active: true, Done: true, ProfileName: prof.Name})
			f.emitAuthChanged()
			return
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
			continue
		case "access_denied":
			f.setLoginState(LoginStatus{Active: true, Err: authErrorSummary(errAuthDenied)})
			return
		case "expired_token":
			f.setLoginState(LoginStatus{Active: true, Err: authErrorSummary(errAuthExpired)})
			return
		default:
			f.setLoginState(LoginStatus{Active: true, Err: authErrorSummary(errors.New("oauth error"))})
			return
		}
	}
}

func (f *Feature) upsertProfile(name, handle, avatar, gaia, refresh, access string, expiresIn int) (Profile, error) {
	var saved Profile
	err := f.mutate(func(s *savedState) {
		for i, p := range s.Profiles {
			if (gaia != "" && p.GaiaID == gaia) || (gaia == "" && handle != "" && p.Handle == handle) {
				s.Profiles[i].Name = name
				s.Profiles[i].Handle = handle
				s.Profiles[i].AvatarURL = avatar
				if gaia != "" {
					s.Profiles[i].GaiaID = gaia
				}
				s.Profiles[i].RefreshToken = refresh
				s.ActiveID = s.Profiles[i].ID
				saved = s.Profiles[i]
				return
			}
		}
		saved = Profile{
			ID:           newID(),
			Name:         name,
			Handle:       handle,
			AvatarURL:    avatar,
			GaiaID:       gaia,
			RefreshToken: refresh,
		}
		s.Profiles = append(s.Profiles, saved)
		s.ActiveID = saved.ID
	})
	if err != nil {
		return Profile{}, err
	}
	ttl := time.Duration(expiresIn) * time.Second
	if ttl <= 0 {
		ttl = 50 * time.Minute
	}
	f.mu.Lock()
	if f.tokens == nil {
		f.tokens = map[string]cachedToken{}
	}
	f.tokens[saved.ID] = cachedToken{access: access, expires: time.Now().Add(ttl)}
	delete(f.revoked, saved.ID)
	f.mu.Unlock()
	return saved, nil
}

// Browse fetches Home, Subscriptions or History for the active profile.
func (f *Feature) Browse(ctx context.Context, tab, continuation string) (*FeedPage, error) {
	return f.fetchFeed(ctx, tab, "", continuation)
}

// BrowsePlaylists fetches the active user's playlists.
func (f *Feature) BrowsePlaylists(ctx context.Context) (*PlaylistPage, error) {
	return f.fetchPlaylists(ctx)
}

// BrowsePlaylistVideos fetches the videos inside playlistID.
func (f *Feature) BrowsePlaylistVideos(ctx context.Context, playlistID, continuation string) (*FeedPage, error) {
	return f.fetchPlaylistVideos(ctx, playlistID, continuation)
}

// Search queries YouTube via TVHTML5 InnerTube (works signed in or in Guest mode).
func (f *Feature) Search(ctx context.Context, query, continuation string) (*FeedPage, error) {
	return f.fetchFeed(ctx, TabSearch, query, continuation)
}

// Suggest returns live YouTube search autocomplete suggestions for query.
func (f *Feature) Suggest(ctx context.Context, query string) ([]string, error) {
	return fetchSuggestions(ctx, query)
}

// PlayVideo resolves and plays videoID on TECHO5's video player, keeping queue for auto-advance.
func (f *Feature) PlayVideo(videoID string, queue []VideoItem, index int) {
	if !reVideoID.MatchString(videoID) {
		return
	}
	f.mu.Lock()
	baseCtx := f.runCtx
	f.mu.Unlock()
	if baseCtx == nil {
		baseCtx = context.Background()
	}

	f.playMu.Lock()
	if f.playStop != nil {
		f.playStop()
	}
	f.playGen++
	gen := f.playGen
	f.queue = append([]VideoItem(nil), queue...)
	f.qIndex = index
	f.vid = 0
	f.playing = true
	rctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
	f.playStop = cancel
	f.playMu.Unlock()
	f.emitChanged()

	go func() {
		defer cancel()
		streamURL, audioURL, title, err := ytcast.ResolveStream(rctx, videoID)
		f.playMu.Lock()
		if gen != f.playGen {
			f.playMu.Unlock()
			return
		}
		f.playStop = nil
		if err != nil {
			f.playing = false
			f.playMu.Unlock()
			slog.Warn("ytapp: stream resolve failed")
			f.emitChanged()
			return
		}
		if title == "" && index >= 0 && index < len(f.queue) {
			title = f.queue[index].Title
		}
		vid, err := video.Get().Play(video.Request{
			URL:    streamURL,
			Audio:  audioURL,
			Title:  title,
			Origin: video.FromHomeAssistant,
		})
		if err != nil {
			f.playing = false
			f.playMu.Unlock()
			slog.Warn("ytapp: player refused video")
			f.emitChanged()
			return
		}
		f.vid = vid
		f.playMu.Unlock()
		f.WatchVideoForSponsorBlock(videoID, vid)
		f.emitChanged()
	}()
}

// Playing reports whether a video launched from ytapp is currently resolving or active.
func (f *Feature) Playing() bool {
	f.playMu.Lock()
	defer f.playMu.Unlock()
	return f.playing
}

func (f *Feature) videoChanged() {
	f.playMu.Lock()
	vid := f.vid
	if vid == 0 {
		f.playMu.Unlock()
		return
	}
	st := video.Get().State()
	switch {
	case st.Ended == vid:
		nextIdx := f.qIndex + 1
		if nextIdx >= 0 && nextIdx < len(f.queue) {
			nextID := f.queue[nextIdx].ID
			q := append([]VideoItem(nil), f.queue...)
			f.vid = 0
			f.playMu.Unlock()
			f.PlayVideo(nextID, q, nextIdx)
			return
		}
		f.vid, f.playing = 0, false
		f.playMu.Unlock()
		f.emitChanged()
	case st.Failed == vid || st.ID != vid:
		f.vid, f.playing = 0, false
		f.playMu.Unlock()
		f.emitChanged()
	default:
		f.playMu.Unlock()
	}
}

func (f *Feature) mutate(edit func(*savedState)) error {
	f.saveMu.Lock()
	defer f.saveMu.Unlock()
	f.mu.Lock()
	next := f.state
	next.Profiles = append([]Profile(nil), f.state.Profiles...)
	edit(&next)
	f.mu.Unlock()
	if err := saveState(next); err != nil {
		slog.Error("ytapp: saving state failed", "err", err)
		return err
	}
	f.mu.Lock()
	f.state = next
	f.mu.Unlock()
	return nil
}
