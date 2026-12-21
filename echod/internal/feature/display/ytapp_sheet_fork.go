//go:build !dot && !spot && !panel

package display

import (
	"context"
	"image"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/ytapp"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/touch"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
)

// Standalone YouTube app UI controller (fork-only, FORK.md).
//
// Owns open/tab/scroll/search-keyboard/profile-switcher/QR-login state under its own mutex
// (never acquired while holding Display.mu). Snapshots an immutable *ytAppView into each scene
// for ytapp_draw_fork.go.

type ytAppState struct {
	mu            sync.Mutex
	open          bool
	tab           string // ytapp.TabHome / TabSubscriptions / TabHistory / TabSearch
	query         string
	draft         string
	typing        bool
	shifted       bool
	symbols       bool
	optionsOpen   bool
	optionsScroll int
	profilesOpen  bool
	loginOpen     bool
	removeArmID   string
	removeArmAt   time.Time

	items             []ytapp.VideoItem
	playlists         []ytapp.PlaylistItem
	openPlaylistID    string
	openPlaylistTitle string
	suggestions       []string
	suggestGen        int
	continuation      string
	loading           bool
	loadingMore       bool
	needsSignIn       bool
	err               string
	scroll            int
	maxScroll         int
	fetchGen          int
	loadedFor         string // active profile ID + "|" + tab + "|" + query + "|" + openPlaylistID
}

// ytAppView is the immutable per-frame snapshot rendered by ytapp_draw_fork.go.
type ytAppView struct {
	tab           string
	query         string
	draft         string
	typing        bool
	shifted       bool
	symbols       bool
	optionsOpen   bool
	optionsScroll int
	profilesOpen  bool
	loginOpen     bool
	removeArmID   string

	items             []ytapp.VideoItem
	playlists         []ytapp.PlaylistItem
	openPlaylistID    string
	openPlaylistTitle string
	suggestions       []string
	loading           bool
	loadingMore       bool
	needsSignIn       bool
	err               string
	scroll            int
	videoOff          bool
	resolving         bool

	profiles []ytapp.ProfileSummary
	active   ytapp.ProfileSummary
	signedIn bool
	login    ytapp.LoginStatus
}

// ytZone is a clickable region published by ytapp_draw_fork.go under r.zmu.
type ytZone struct {
	r    image.Rectangle
	kind string // "close", "profile", "tab", "card", "searchbox", "clearsearch", "signin", "guestsearch", "pickprofile", "pickguest", "removeprofile", "addaccount", "modalclose", "logincancel", "loginretry"
	id   string
	idx  int
}

type ytAppZones struct {
	zones        []ytZone
	maxScroll    int
	optMaxScroll int
	anim         gpuAnimTouch
}

func ytZoneScrollable(kind string) bool {
	return kind == "card" || kind == "playlist" || kind == "option"
}

func (r *renderer) retimeYTAppAnim(at time.Time) {
	r.zmu.Lock()
	if r.ytZones.anim.active {
		r.ytZones.anim.at = at
	}
	r.zmu.Unlock()
}

func (d *Display) ytappInit() {
	ytPics.setChanged(d.wake)
	ytapp.Get().OnChange(func() {
		d.ytappHandleFeatureChange()
		d.wake()
	})
}

func (d *Display) ytappHandleFeatureChange() {
	login := ytapp.Get().LoginState()
	d.ytapp.mu.Lock()
	open := d.ytapp.open
	loginOpen := d.ytapp.loginOpen
	if loginOpen && login.Done {
		d.ytapp.loginOpen = false
		d.ytapp.profilesOpen = false
		d.ytapp.loadedFor = "" // force feed reload for newly signed-in account
	}
	d.ytapp.mu.Unlock()
	if loginOpen && login.Done {
		ytapp.Get().CancelLogin()
		if open {
			d.ytappReloadFeed()
		}
	}
}

// openYouTube opens the full-screen YouTube app on its last tab (defaulting to Home).
func (d *Display) openYouTube() {
	if !ytapp.Enabled() {
		return
	}
	d.ytapp.mu.Lock()
	d.ytapp.open = true
	if d.ytapp.tab == "" {
		d.ytapp.tab = ytapp.TabHome
	}
	d.ytapp.typing = false
	d.ytapp.optionsOpen = false
	d.ytapp.optionsScroll = 0
	d.ytapp.profilesOpen = false
	d.ytapp.loginOpen = false
	needLoad := d.ytapp.loadedFor != d.ytappFeedKeyLocked()
	d.ytapp.mu.Unlock()
	if needLoad {
		d.ytappReloadFeed()
	}
	d.wake()
}

func (d *Display) closeYouTube() {
	d.ytapp.mu.Lock()
	wasLogin := d.ytapp.loginOpen
	d.ytapp.open = false
	d.ytapp.typing = false
	d.ytapp.optionsOpen = false
	d.ytapp.optionsScroll = 0
	d.ytapp.profilesOpen = false
	d.ytapp.loginOpen = false
	d.ytapp.removeArmID = ""
	d.ytapp.mu.Unlock()
	if wasLogin {
		ytapp.Get().CancelLogin()
	}
	d.wake()
}

func (d *Display) ytappShowing() bool {
	if !ytapp.Enabled() {
		return false
	}
	d.ytapp.mu.Lock()
	open := d.ytapp.open
	d.ytapp.mu.Unlock()
	return open
}

func (d *Display) ytappScene(s *scene) {
	if !ytapp.Enabled() {
		return
	}
	d.ytapp.mu.Lock()
	if !d.ytapp.open {
		d.ytapp.mu.Unlock()
		return
	}
	// Higher-priority full-screen pages hide the YouTube page without closing it (so stopping a
	// video returns right back to the feed at the exact scroll position).
	if s.showSheet || s.showCamera || s.showAlert || s.showCalendar || s.showWifi || s.callPageUp() || s.ring.any() || s.pin.open || s.setupAsking {
		d.ytapp.mu.Unlock()
		return
	}
	if d.ytapp.removeArmID != "" && time.Since(d.ytapp.removeArmAt) > 5*time.Second {
		d.ytapp.removeArmID = ""
	}
	active, signedIn := ytapp.Get().ActiveProfile()
	v := &ytAppView{
		tab:               d.ytapp.tab,
		query:             d.ytapp.query,
		draft:             d.ytapp.draft,
		typing:            d.ytapp.typing,
		shifted:           d.ytapp.shifted,
		symbols:           d.ytapp.symbols,
		optionsOpen:       d.ytapp.optionsOpen,
		optionsScroll:     d.ytapp.optionsScroll,
		profilesOpen:      d.ytapp.profilesOpen,
		loginOpen:         d.ytapp.loginOpen,
		removeArmID:       d.ytapp.removeArmID,
		items:             append([]ytapp.VideoItem(nil), d.ytapp.items...),
		playlists:         append([]ytapp.PlaylistItem(nil), d.ytapp.playlists...),
		openPlaylistID:    d.ytapp.openPlaylistID,
		openPlaylistTitle: d.ytapp.openPlaylistTitle,
		suggestions:       append([]string(nil), d.ytapp.suggestions...),
		loading:           d.ytapp.loading,
		loadingMore:       d.ytapp.loadingMore,
		needsSignIn:       d.ytapp.needsSignIn,
		err:               d.ytapp.err,
		scroll:            d.ytapp.scroll,
		videoOff:          !config.Get().Video.On,
		resolving:         ytapp.Get().Playing(),
		profiles:          ytapp.Get().Profiles(),
		active:            active,
		signedIn:          signedIn,
		login:             ytapp.Get().LoginState(),
	}
	d.ytapp.mu.Unlock()
	s.ytapp = v
}

func (d *Display) ytappFeedKeyLocked() string {
	active, _ := ytapp.Get().ActiveProfile()
	ad := "0"
	if ytapp.Get().AdBlockEnabled() {
		ad = "1"
	}
	da := "0"
	if ytapp.Get().DeArrowEnabled() {
		da = "1"
	}
	return active.ID + "|" + d.ytapp.tab + "|" + d.ytapp.query + "|" + d.ytapp.openPlaylistID + "|" + ad + "|" + da
}

func (d *Display) ytappReloadFeed() {
	d.ytapp.mu.Lock()
	d.ytapp.fetchGen++
	gen := d.ytapp.fetchGen
	tab := d.ytapp.tab
	query := d.ytapp.query
	plID := d.ytapp.openPlaylistID
	key := d.ytappFeedKeyLocked()
	d.ytapp.items = nil
	if tab != ytapp.TabPlaylists || plID == "" {
		d.ytapp.playlists = nil
	}
	d.ytapp.continuation = ""
	d.ytapp.scroll = 0
	d.ytapp.err = ""
	d.ytapp.needsSignIn = false
	d.ytapp.loadingMore = false
	if tab == ytapp.TabSearch && strings.TrimSpace(query) == "" {
		d.ytapp.loading = false
		d.ytapp.loadedFor = key
		d.ytapp.mu.Unlock()
		d.wake()
		return
	}
	d.ytapp.loading = true
	d.ytapp.loadedFor = key
	d.ytapp.mu.Unlock()
	d.wake()

	safe.Go("ytapp feed", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if tab == ytapp.TabPlaylists && plID == "" {
			plPage, err := ytapp.Get().BrowsePlaylists(ctx)
			d.ytapp.mu.Lock()
			if gen != d.ytapp.fetchGen {
				d.ytapp.mu.Unlock()
				return
			}
			d.ytapp.loading = false
			if err != nil {
				d.ytapp.err = tr("ytapp_load_failed")
			} else if plPage != nil {
				d.ytapp.playlists = plPage.Items
				d.ytapp.needsSignIn = plPage.NeedsSignIn
			}
			d.ytapp.mu.Unlock()
			d.wake()
			return
		}
		var (
			page *ytapp.FeedPage
			err  error
		)
		switch {
		case tab == ytapp.TabSearch:
			page, err = ytapp.Get().Search(ctx, query, "")
		case tab == ytapp.TabPlaylists && plID != "":
			page, err = ytapp.Get().BrowsePlaylistVideos(ctx, plID, "")
		default:
			page, err = ytapp.Get().Browse(ctx, tab, "")
		}
		d.ytapp.mu.Lock()
		if gen != d.ytapp.fetchGen {
			d.ytapp.mu.Unlock()
			return
		}
		d.ytapp.loading = false
		var loadedItems []ytapp.VideoItem
		if err != nil {
			d.ytapp.err = tr("ytapp_load_failed")
		} else if page != nil {
			d.ytapp.items = page.Items
			d.ytapp.continuation = page.Continuation
			d.ytapp.needsSignIn = page.NeedsSignIn
			loadedItems = append([]ytapp.VideoItem(nil), page.Items...)
		}
		d.ytapp.mu.Unlock()
		d.wake()

		// Enrich titles asynchronously via DeArrow so feeds appear immediately with zero latency.
		if len(loadedItems) > 0 && ytapp.Get().DeArrowEnabled() {
			dctx, dcancel := context.WithTimeout(context.Background(), 8*time.Second)
			updated, changed := ytapp.Get().ApplyDeArrow(dctx, loadedItems)
			dcancel()
			if changed {
				d.ytapp.mu.Lock()
				if gen == d.ytapp.fetchGen && len(d.ytapp.items) >= len(updated) {
					for i := range updated {
						if d.ytapp.items[i].ID == updated[i].ID {
							d.ytapp.items[i].Title = updated[i].Title
						}
					}
					d.ytapp.mu.Unlock()
					d.wake()
					return
				}
				d.ytapp.mu.Unlock()
			}
		}
	})
}

func (d *Display) ytappLoadMore() {
	d.ytapp.mu.Lock()
	if d.ytapp.loading || d.ytapp.loadingMore || d.ytapp.continuation == "" {
		d.ytapp.mu.Unlock()
		return
	}
	gen := d.ytapp.fetchGen
	tab := d.ytapp.tab
	query := d.ytapp.query
	plID := d.ytapp.openPlaylistID
	cont := d.ytapp.continuation
	d.ytapp.loadingMore = true
	d.ytapp.mu.Unlock()

	safe.Go("ytapp more", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var (
			page *ytapp.FeedPage
			err  error
		)
		switch {
		case tab == ytapp.TabSearch:
			page, err = ytapp.Get().Search(ctx, query, cont)
		case tab == ytapp.TabPlaylists && plID != "":
			page, err = ytapp.Get().BrowsePlaylistVideos(ctx, plID, cont)
		default:
			page, err = ytapp.Get().Browse(ctx, tab, cont)
		}
		d.ytapp.mu.Lock()
		if gen != d.ytapp.fetchGen {
			d.ytapp.mu.Unlock()
			return
		}
		d.ytapp.loadingMore = false
		var appended []ytapp.VideoItem
		if err == nil && page != nil {
			seen := make(map[string]bool, len(d.ytapp.items))
			for _, it := range d.ytapp.items {
				seen[it.ID] = true
			}
			for _, it := range page.Items {
				if !seen[it.ID] {
					seen[it.ID] = true
					d.ytapp.items = append(d.ytapp.items, it)
					appended = append(appended, it)
				}
			}
			d.ytapp.continuation = page.Continuation
		} else {
			d.ytapp.continuation = ""
		}
		d.ytapp.mu.Unlock()
		d.wake()

		if len(appended) > 0 && ytapp.Get().DeArrowEnabled() {
			dctx, dcancel := context.WithTimeout(context.Background(), 8*time.Second)
			updated, changed := ytapp.Get().ApplyDeArrow(dctx, appended)
			dcancel()
			if changed {
				byID := make(map[string]string, len(updated))
				for _, u := range updated {
					byID[u.ID] = u.Title
				}
				d.ytapp.mu.Lock()
				if gen == d.ytapp.fetchGen {
					for i := range d.ytapp.items {
						if t, ok := byID[d.ytapp.items[i].ID]; ok {
							d.ytapp.items[i].Title = t
						}
					}
					d.ytapp.mu.Unlock()
					d.wake()
					return
				}
				d.ytapp.mu.Unlock()
			}
		}
	})
}

func (d *Display) ytappScheduleSuggestLocked() {
	d.ytapp.suggestGen++
	gen := d.ytapp.suggestGen
	q := strings.TrimSpace(d.ytapp.draft)
	if q == "" {
		d.ytapp.suggestions = nil
		return
	}
	safe.Go("ytapp suggest", func() {
		time.Sleep(180 * time.Millisecond)
		d.ytapp.mu.Lock()
		stale := gen != d.ytapp.suggestGen || !d.ytapp.typing || !d.ytapp.open
		d.ytapp.mu.Unlock()
		if stale {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		sugs, err := ytapp.Get().Suggest(ctx, q)
		if err != nil {
			return
		}
		d.ytapp.mu.Lock()
		if gen != d.ytapp.suggestGen || !d.ytapp.typing || !d.ytapp.open {
			d.ytapp.mu.Unlock()
			return
		}
		d.ytapp.suggestions = sugs
		d.ytapp.mu.Unlock()
		d.wake()
	})
}

func (d *Display) ytappGesture(g touch.Gesture) {
	if d.r == nil {
		return
	}
	d.ytapp.mu.Lock()
	typing := d.ytapp.typing
	symbols := d.ytapp.symbols
	optionsOpen := d.ytapp.optionsOpen
	modal := optionsOpen || d.ytapp.profilesOpen || d.ytapp.loginOpen
	d.ytapp.mu.Unlock()

	if typing {
		switch g.Kind {
		case touch.Tap:
			if key, onKB := d.r.ytBottomKeyAt(g.X, g.Y, symbols); onKB {
				if key != "" {
					d.ytappKeyTap(key)
				}
				return
			}
			pt := image.Pt(g.X, g.Y)
			d.r.zmu.Lock()
			zones := append([]ytZone(nil), d.r.ytZones.zones...)
			anim := d.r.ytZones.anim
			d.r.zmu.Unlock()
			scrollPt := anim.mapPoint(pt, time.Now())
			for i := len(zones) - 1; i >= 0; i-- {
				p := pt
				if ytZoneScrollable(zones[i].kind) {
					if anim.active && !anim.list.Empty() && !pt.In(anim.list) {
						continue
					}
					p = scrollPt
				}
				if p.In(zones[i].r) {
					d.ytappHandleZone(zones[i])
					return
				}
			}
			// Tapping empty background above the keyboard dismisses the keyboard cleanly.
			d.ytapp.mu.Lock()
			d.ytapp.typing = false
			d.ytapp.mu.Unlock()
		case touch.SwipeRight:
			if g.X < d.r.drawerEdge() {
				d.ytapp.mu.Lock()
				d.ytapp.typing = false
				d.ytapp.mu.Unlock()
			}
		case touch.SwipeUp, touch.SwipeDown:
			if g.Y < d.r.ytBottomKBTop() {
				d.ytappScrollStep(g.Kind)
			}
		}
		return
	}

	switch g.Kind {
	case touch.SwipeUp, touch.SwipeDown:
		if optionsOpen {
			by := d.r.s(notchPx * 2)
			if g.Kind == touch.SwipeDown {
				by = -by
			}
			d.r.zmu.Lock()
			maxS := d.r.ytZones.optMaxScroll
			d.r.zmu.Unlock()
			d.ytapp.mu.Lock()
			d.ytapp.optionsScroll = min(max(d.ytapp.optionsScroll+by, 0), maxS)
			d.ytapp.mu.Unlock()
			return
		}
		if modal {
			return
		}
		d.ytappScrollStep(g.Kind)
	case touch.SwipeRight:
		// Only a deliberate swipe from the left edge dismisses a modal, leaves an open playlist,
		// or exits YouTube (matching cast.go). Middle-of-screen horizontal swipes are swallowed
		// cleanly so they never accidentally drop back to the clock.
		if g.X >= d.r.drawerEdge() {
			return
		}
		if modal {
			d.ytappDismissModal()
			return
		}
		d.ytapp.mu.Lock()
		inPlaylist := d.ytapp.tab == ytapp.TabPlaylists && d.ytapp.openPlaylistID != ""
		if inPlaylist {
			d.ytapp.openPlaylistID = ""
			d.ytapp.openPlaylistTitle = ""
			d.ytapp.scroll = 0
		}
		d.ytapp.mu.Unlock()
		if inPlaylist {
			d.ytappReloadFeed()
			return
		}
		d.closeYouTube()
	case touch.SwipeLeft:
		// Swallowed cleanly so horizontal drags inside YouTube never leak to the clock.
	case touch.Tap:
		pt := image.Pt(g.X, g.Y)
		d.r.zmu.Lock()
		zones := append([]ytZone(nil), d.r.ytZones.zones...)
		anim := d.r.ytZones.anim
		d.r.zmu.Unlock()
		scrollPt := anim.mapPoint(pt, time.Now())
		// Last-added zones win (modals are drawn on top).
		for i := len(zones) - 1; i >= 0; i-- {
			p := pt
			if ytZoneScrollable(zones[i].kind) {
				if anim.active && !anim.list.Empty() && !pt.In(anim.list) {
					continue
				}
				p = scrollPt
			}
			if p.In(zones[i].r) {
				d.ytappHandleZone(zones[i])
				return
			}
		}
	}
}

func (d *Display) ytappScrollStep(kind touch.Kind) {
	by := d.r.s(notchPx * 2)
	if kind == touch.SwipeDown {
		by = -by
	}
	d.r.zmu.Lock()
	maxS := d.r.ytZones.maxScroll
	d.r.zmu.Unlock()
	d.ytapp.mu.Lock()
	d.ytapp.maxScroll = maxS
	d.ytapp.scroll = min(max(d.ytapp.scroll+by, 0), maxS)
	nearEnd := maxS > 0 && d.ytapp.scroll >= maxS-d.r.h
	d.ytapp.mu.Unlock()
	if nearEnd {
		d.ytappLoadMore()
	}
}

func (d *Display) ytappDismissModal() {
	d.ytapp.mu.Lock()
	wasLogin := d.ytapp.loginOpen
	d.ytapp.optionsOpen = false
	d.ytapp.optionsScroll = 0
	d.ytapp.loginOpen = false
	d.ytapp.profilesOpen = false
	d.ytapp.removeArmID = ""
	d.ytapp.mu.Unlock()
	if wasLogin {
		ytapp.Get().CancelLogin()
	}
}

func (d *Display) ytappKeyTap(key string) {
	if key == "" {
		return
	}
	switch key {
	case "shift":
		d.ytapp.mu.Lock()
		d.ytapp.shifted = !d.ytapp.shifted
		d.ytapp.mu.Unlock()
	case "symbols":
		d.ytapp.mu.Lock()
		d.ytapp.symbols = !d.ytapp.symbols
		d.ytapp.shifted = false
		d.ytapp.mu.Unlock()
	case "space":
		d.ytapp.mu.Lock()
		if utf8.RuneCountInString(d.ytapp.draft) < 80 {
			d.ytapp.draft += " "
			d.ytappScheduleSuggestLocked()
		}
		d.ytapp.mu.Unlock()
	case "backspace":
		d.ytapp.mu.Lock()
		if d.ytapp.draft != "" {
			_, sz := utf8.DecodeLastRuneInString(d.ytapp.draft)
			d.ytapp.draft = d.ytapp.draft[:len(d.ytapp.draft)-sz]
			d.ytappScheduleSuggestLocked()
		}
		d.ytapp.mu.Unlock()
	case "cancel":
		d.ytapp.mu.Lock()
		d.ytapp.typing = false
		d.ytapp.mu.Unlock()
	case "join":
		d.ytapp.mu.Lock()
		q := strings.TrimSpace(d.ytapp.draft)
		d.ytapp.query = q
		d.ytapp.tab = ytapp.TabSearch
		d.ytapp.typing = false
		d.ytapp.suggestions = nil
		d.ytapp.mu.Unlock()
		d.ytappReloadFeed()
	default:
		d.ytapp.mu.Lock()
		if utf8.RuneCountInString(d.ytapp.draft) < 80 {
			if d.ytapp.shifted && !d.ytapp.symbols {
				key = strings.ToUpper(key)
				d.ytapp.shifted = false
			}
			d.ytapp.draft += key
			d.ytappScheduleSuggestLocked()
		}
		d.ytapp.mu.Unlock()
	}
}

func (d *Display) ytappHandleZone(z ytZone) {
	switch z.kind {
	case "close":
		d.closeYouTube()
	case "options":
		d.ytapp.mu.Lock()
		d.ytapp.typing = false
		d.ytapp.optionsOpen = true
		d.ytapp.optionsScroll = 0
		d.ytapp.profilesOpen = false
		d.ytapp.loginOpen = false
		d.ytapp.mu.Unlock()
	case "option":
		if opt, ok := ytAppOptionByID(z.id); ok && opt.OnTap != nil {
			opt.OnTap(d)
		}
	case "profile":
		d.ytapp.mu.Lock()
		d.ytapp.typing = false
		d.ytapp.optionsOpen = false
		d.ytapp.profilesOpen = true
		d.ytapp.loginOpen = false
		d.ytapp.removeArmID = ""
		d.ytapp.mu.Unlock()
	case "modalclose":
		d.ytappDismissModal()
	case "logincancel":
		d.ytappDismissModal()
	case "loginretry":
		ytapp.Get().StartLogin()
	case "addaccount", "signin":
		d.ytapp.mu.Lock()
		d.ytapp.typing = false
		d.ytapp.profilesOpen = false
		d.ytapp.loginOpen = true
		d.ytapp.mu.Unlock()
		ytapp.Get().StartLogin()
	case "guestsearch":
		d.ytapp.mu.Lock()
		d.ytapp.tab = ytapp.TabSearch
		d.ytapp.draft = d.ytapp.query
		d.ytapp.typing = true
		d.ytapp.shifted = false
		d.ytapp.symbols = false
		d.ytappScheduleSuggestLocked()
		d.ytapp.mu.Unlock()
	case "tab":
		d.ytapp.mu.Lock()
		changed := d.ytapp.tab != z.id || (z.id == ytapp.TabPlaylists && d.ytapp.openPlaylistID != "")
		d.ytapp.tab = z.id
		d.ytapp.openPlaylistID = ""
		d.ytapp.openPlaylistTitle = ""
		if z.id == ytapp.TabSearch && d.ytapp.query == "" {
			d.ytapp.draft = ""
			d.ytapp.typing = true
			d.ytapp.shifted = false
			d.ytapp.symbols = false
			d.ytapp.suggestions = nil
		} else {
			d.ytapp.typing = false
		}
		d.ytapp.mu.Unlock()
		if changed {
			d.ytappReloadFeed()
		}
	case "playlist":
		d.ytapp.mu.Lock()
		title := ""
		for _, pl := range d.ytapp.playlists {
			if pl.ID == z.id {
				title = pl.Title
				break
			}
		}
		d.ytapp.openPlaylistID = z.id
		d.ytapp.openPlaylistTitle = title
		d.ytapp.scroll = 0
		d.ytapp.mu.Unlock()
		d.ytappReloadFeed()
	case "playlistback":
		d.ytapp.mu.Lock()
		d.ytapp.openPlaylistID = ""
		d.ytapp.openPlaylistTitle = ""
		d.ytapp.scroll = 0
		d.ytapp.mu.Unlock()
		d.ytappReloadFeed()
	case "playlistplayall":
		d.ytapp.mu.Lock()
		items := append([]ytapp.VideoItem(nil), d.ytapp.items...)
		d.ytapp.mu.Unlock()
		if len(items) > 0 {
			ytapp.Get().PlayVideo(items[0].ID, items, 0)
		}
	case "searchbox":
		d.ytapp.mu.Lock()
		if !d.ytapp.typing {
			d.ytapp.draft = d.ytapp.query
			d.ytapp.typing = true
			d.ytapp.shifted = false
			d.ytapp.symbols = false
			d.ytappScheduleSuggestLocked()
		}
		d.ytapp.mu.Unlock()
	case "suggestion":
		q := strings.TrimSpace(z.id)
		if q == "" {
			return
		}
		d.ytapp.mu.Lock()
		d.ytapp.tab = ytapp.TabSearch
		d.ytapp.draft = q
		d.ytapp.query = q
		d.ytapp.typing = false
		d.ytapp.suggestions = nil
		d.ytapp.mu.Unlock()
		d.ytappReloadFeed()
	case "clearsearch":
		d.ytapp.mu.Lock()
		d.ytapp.query = ""
		d.ytapp.draft = ""
		d.ytapp.suggestions = nil
		d.ytapp.suggestGen++
		d.ytapp.items = nil
		d.ytapp.continuation = ""
		d.ytapp.scroll = 0
		d.ytapp.mu.Unlock()
	case "card":
		d.ytapp.mu.Lock()
		d.ytapp.typing = false
		items := append([]ytapp.VideoItem(nil), d.ytapp.items...)
		d.ytapp.mu.Unlock()
		if z.idx >= 0 && z.idx < len(items) {
			ytapp.Get().PlayVideo(items[z.idx].ID, items, z.idx)
		}
	case "pickprofile":
		d.ytapp.mu.Lock()
		d.ytapp.profilesOpen = false
		d.ytapp.removeArmID = ""
		d.ytapp.openPlaylistID = ""
		d.ytapp.openPlaylistTitle = ""
		d.ytapp.loadedFor = ""
		d.ytapp.mu.Unlock()
		safe.Go("ytapp switch profile", func() {
			_ = ytapp.Get().SwitchProfile(z.id)
			d.ytappReloadFeed()
		})
	case "pickguest":
		d.ytapp.mu.Lock()
		d.ytapp.profilesOpen = false
		d.ytapp.removeArmID = ""
		d.ytapp.openPlaylistID = ""
		d.ytapp.openPlaylistTitle = ""
		d.ytapp.loadedFor = ""
		d.ytapp.mu.Unlock()
		safe.Go("ytapp guest mode", func() {
			_ = ytapp.Get().SwitchProfile("")
			d.ytappReloadFeed()
		})
	case "removeprofile":
		d.ytapp.mu.Lock()
		armed := d.ytapp.removeArmID == z.id && time.Since(d.ytapp.removeArmAt) < 5*time.Second
		if armed {
			d.ytapp.removeArmID = ""
			d.ytapp.openPlaylistID = ""
			d.ytapp.openPlaylistTitle = ""
			d.ytapp.loadedFor = ""
		} else {
			d.ytapp.removeArmID = z.id
			d.ytapp.removeArmAt = time.Now()
		}
		d.ytapp.mu.Unlock()
		if armed {
			safe.Go("ytapp remove profile", func() {
				_ = ytapp.Get().RemoveProfile(z.id)
				d.ytappReloadFeed()
			})
		}
	}
}
