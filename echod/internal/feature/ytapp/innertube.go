//go:build !dot && !spot && !panel

package ytapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Feed tabs shown in the standalone YouTube UI.
const (
	TabHome          = "home"
	TabSubscriptions = "subscriptions"
	TabPlaylists     = "playlists"
	TabHistory       = "history"
	TabSearch        = "search"
)

// PlaylistItem is one playlist card shown in the Playlists tab.
type PlaylistItem struct {
	ID       string
	Title    string
	Count    string // e.g. "24 videos"
	Subtitle string
	ThumbURL string
}

// PlaylistPage is the user's playlists list.
type PlaylistPage struct {
	Items       []PlaylistItem
	NeedsSignIn bool
}

// VideoItem is one video card rendered in a feed or search result list.
type VideoItem struct {
	ID       string
	Title    string
	Channel  string
	Meta     string // e.g. "12K views · 2 days ago" or "LIVE"
	Duration string // e.g. "12:34" or "LIVE"
	ThumbURL string
}

// FeedPage is one page of videos plus an optional continuation token for infinite scroll.
type FeedPage struct {
	Items        []VideoItem
	Continuation string
	NeedsSignIn  bool
}

var (
	browseEndpointURL  = "https://www.youtube.com/youtubei/v1/browse?prettyPrint=false"
	searchEndpointURL  = "https://www.youtube.com/youtubei/v1/search?prettyPrint=false"
	suggestEndpointURL = "https://suggestqueries-clients6.youtube.com/complete/search"
	innerTubeClient    = &http.Client{Timeout: 20 * time.Second}
	suggestClient      = &http.Client{Timeout: 4 * time.Second}
	reVideoID          = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
)

func browseIDForTab(tab string) string {
	switch tab {
	case TabSubscriptions:
		return "FEsubscriptions"
	case TabHistory:
		return "FEhistory"
	default:
		return "FEwhat_to_watch"
	}
}

// fetchFeed calls TVHTML5 InnerTube browse (for Home/Subscriptions/History) or search.
func (f *Feature) fetchFeed(ctx context.Context, tab, query, continuation string) (*FeedPage, error) {
	accessToken, _, signedIn := f.ActiveAuth(ctx)
	if tab != TabSearch && !signedIn {
		return &FeedPage{NeedsSignIn: true}, nil
	}

	endpoint := browseEndpointURL
	bodyMap := map[string]any{
		"context": map[string]any{
			"client": map[string]any{
				"clientName":    tvClientName,
				"clientVersion": tvClientVersion,
				"hl":            "en",
			},
		},
	}
	if tab == TabSearch {
		endpoint = searchEndpointURL
		if continuation != "" {
			bodyMap["continuation"] = continuation
		} else {
			q := strings.TrimSpace(query)
			if q == "" {
				return &FeedPage{}, nil
			}
			bodyMap["query"] = q
		}
	} else {
		if continuation != "" {
			bodyMap["continuation"] = continuation
		} else {
			bodyMap["browseId"] = browseIDForTab(tab)
		}
	}

	b, err := f.postInnerTube(ctx, endpoint, bodyMap, accessToken)
	if err != nil {
		return nil, err
	}
	var root any
	if err := json.Unmarshal(b, &root); err != nil {
		return nil, err
	}
	items, nextCont := parseFeedResponseWithOpts(root, f.AdBlockEnabled())
	return &FeedPage{Items: items, Continuation: nextCont}, nil
}

func (f *Feature) postInnerTube(ctx context.Context, endpoint string, bodyMap map[string]any, accessToken string) ([]byte, error) {
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	doReq := func(tok string) ([]byte, int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", tvUserAgent)
		req.Header.Set("X-Youtube-Client-Name", tvClientNum)
		req.Header.Set("X-Youtube-Client-Version", tvClientVersion)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := innerTubeClient.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		b, err := readAllLimit(resp.Body, 8<<20)
		return b, resp.StatusCode, err
	}

	b, status, err := doReq(accessToken)
	if err == nil && status == http.StatusUnauthorized && accessToken != "" {
		// Access token may have expired early; force one refresh and retry.
		if fresh, _, ok := f.ForceRefreshAuth(ctx); ok && fresh != "" {
			b, status, err = doReq(fresh)
		}
	}
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, errors.New("ytapp: youtube request failed")
	}
	return b, nil
}

func readAllLimit(r interface{ Read([]byte) (int, error) }, limit int64) ([]byte, error) {
	var buf bytes.Buffer
	_, err := buf.ReadFrom(&limitedReader{r: r, n: limit})
	return buf.Bytes(), err
}

type limitedReader struct {
	r interface{ Read([]byte) (int, error) }
	n int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, errors.New("ytapp: response too large")
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

// parseFeedResponse extracts deduplicated VideoItems and the first continuation token from
// YouTube TVHTML5 browse/search JSON (with AdBlock filtering enabled by default).
func parseFeedResponse(root any) ([]VideoItem, string) {
	return parseFeedResponseWithOpts(root, true)
}

func parseFeedResponseWithOpts(root any, blockAds bool) ([]VideoItem, string) {
	seen := map[string]bool{}
	var items []VideoItem
	var nextCont string

	add := func(it VideoItem) {
		if !reVideoID.MatchString(it.ID) || strings.TrimSpace(it.Title) == "" || seen[it.ID] {
			return
		}
		seen[it.ID] = true
		if it.ThumbURL == "" {
			it.ThumbURL = "https://i.ytimg.com/vi/" + it.ID + "/mqdefault.jpg"
		}
		items = append(items, it)
	}

	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if lvm, ok := x["lockupViewModel"].(map[string]any); ok {
				if !blockAds || !hasAdMarker(lvm) {
					if it, ok := parseLockupViewModel(lvm); ok {
						add(it)
					}
				}
				return
			}
			if tr, ok := x["tileRenderer"].(map[string]any); ok {
				if !blockAds || !hasAdMarker(tr) {
					if it, ok := parseTileRenderer(tr); ok {
						add(it)
					}
				}
				return
			}
			for _, key := range []string{"videoRenderer", "gridVideoRenderer", "compactVideoRenderer", "playlistVideoRenderer"} {
				if vr, ok := x[key].(map[string]any); ok {
					if !blockAds || !hasAdMarker(vr) {
						if it, ok := parseVideoRenderer(vr); ok {
							add(it)
						}
					}
					return
				}
			}
			if nextCont == "" {
				if ncd, ok := x["nextContinuationData"].(map[string]any); ok {
					if t, ok := ncd["continuation"].(string); ok && len(t) > 10 {
						nextCont = t
					}
				} else if cc, ok := x["continuationCommand"].(map[string]any); ok {
					if t, ok := cc["token"].(string); ok && len(t) > 10 {
						nextCont = t
					}
				}
			}
			keys := make([]string, 0, len(x))
			for k := range x {
				if blockAds && isAdContainerKey(k) {
					continue
				}
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(x[k])
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(root)
	return items, nextCont
}

// isAdContainerKey identifies YouTube ad, promoted-video, sponsor-banner, and merch/promo shelf
// wrappers pruned by SmartTube-style AdBlock.
func isAdContainerKey(key string) bool {
	switch key {
	case "adSlotRenderer", "inFeedAdLayoutRenderer", "adPlacementRenderer",
		"promotedVideoRenderer", "compactPromotedVideoRenderer", "compactPromotedItemRenderer",
		"promotedSparklesWebRenderer", "promotedSparklesTextSearchRenderer", "promotedItemRenderer",
		"displayAdRenderer", "bannerPromoRenderer", "statementBannerRenderer", "mealbarPromoRenderer",
		"brandVideoShelfRenderer", "brandVideoSingletonRenderer", "carouselAdRenderer",
		"searchPyvRenderer", "merchandiseShelfRenderer", "ticketShelfRenderer",
		"offerModuleRenderer", "paidContentOverlayRenderer", "playerLegacyDesktopWatchAdsRenderer":
		return true
	default:
		return false
	}
}

// hasAdMarker detects sponsored/ad metadata attached directly to a lockupViewModel, tileRenderer,
// or videoRenderer (e.g. adBadgeRenderer, isAd, adPlaybackContext, or "Sponsored"/"Ad" badges).
func hasAdMarker(node any) bool {
	switch x := node.(type) {
	case map[string]any:
		if b, ok := x["isAd"].(bool); ok && b {
			return true
		}
		for k, v := range x {
			switch k {
			case "adBadgeRenderer", "adMetadataViewModel", "feedAdMetadataViewModel",
				"adPlaybackContext", "adSlotLoggingData", "adLayoutLoggingData", "adBadge":
				return true
			case "badgeViewModel", "metadataBadgeRenderer":
				if bm, ok := v.(map[string]any); ok {
					lbl := strings.ToLower(strings.TrimSpace(extractText(bm["label"])))
					if lbl == "" {
						lbl = strings.ToLower(strings.TrimSpace(extractText(bm["badgeText"])))
					}
					if lbl == "ad" || lbl == "sponsored" || strings.HasPrefix(lbl, "sponsored ") {
						return true
					}
				}
			}
			if hasAdMarker(v) {
				return true
			}
		}
	case []any:
		for _, child := range x {
			if hasAdMarker(child) {
				return true
			}
		}
	}
	return false
}

func parseLockupViewModel(m map[string]any) (VideoItem, bool) {
	ct, _ := m["contentType"].(string)
	if !isPlayableLockupType(ct) {
		return VideoItem{}, false
	}
	id, _ := m["contentId"].(string)
	if !reVideoID.MatchString(id) {
		return VideoItem{}, false
	}
	it := VideoItem{ID: id}
	if metaWrap, ok := m["metadata"].(map[string]any); ok {
		if lm, ok := metaWrap["lockupMetadataViewModel"].(map[string]any); ok {
			it.Title = extractText(lm["title"])
			if cmWrap, ok := lm["metadata"].(map[string]any); ok {
				if cm, ok := cmWrap["contentMetadataViewModel"].(map[string]any); ok {
					if rows, ok := cm["metadataRows"].([]any); ok {
						var metaParts []string
						for i, r := range rows {
							rm, _ := r.(map[string]any)
							parts, _ := rm["metadataParts"].([]any)
							var line []string
							for _, p := range parts {
								pm, _ := p.(map[string]any)
								if s := extractText(pm["text"]); s != "" {
									line = append(line, s)
								}
							}
							joined := strings.Join(line, " · ")
							if joined == "" {
								continue
							}
							if i == 0 && it.Channel == "" {
								it.Channel = joined
							} else {
								metaParts = append(metaParts, joined)
							}
						}
						it.Meta = strings.Join(metaParts, " · ")
					}
				}
			}
		}
	}
	if ci, ok := m["contentImage"].(map[string]any); ok {
		if tv, ok := ci["thumbnailViewModel"].(map[string]any); ok {
			it.ThumbURL = extractThumbURL(tv["image"])
			it.Duration = extractOverlayBadge(tv["overlays"])
		}
	}
	return it, it.Title != ""
}

func parseTileRenderer(m map[string]any) (VideoItem, bool) {
	id, _ := m["contentId"].(string)
	if !reVideoID.MatchString(id) {
		if cmd, ok := m["onSelectCommand"].(map[string]any); ok {
			if we, ok := cmd["watchEndpoint"].(map[string]any); ok {
				id, _ = we["videoId"].(string)
			}
		}
	}
	if !reVideoID.MatchString(id) {
		return VideoItem{}, false
	}
	it := VideoItem{ID: id}
	if hdr, ok := m["header"].(map[string]any); ok {
		if th, ok := hdr["tileHeaderRenderer"].(map[string]any); ok {
			it.ThumbURL = extractThumbURL(th["thumbnail"])
			it.Duration = extractOverlayBadge(th["thumbnailOverlays"])
		}
	}
	if meta, ok := m["metadata"].(map[string]any); ok {
		if tm, ok := meta["tileMetadataRenderer"].(map[string]any); ok {
			it.Title = extractText(tm["title"])
			if lines, ok := tm["lines"].([]any); ok {
				var rest []string
				for i, l := range lines {
					lm, _ := l.(map[string]any)
					lr, _ := lm["lineRenderer"].(map[string]any)
					items, _ := lr["items"].([]any)
					var parts []string
					for _, li := range items {
						lim, _ := li.(map[string]any)
						if lir, ok := lim["lineItemRenderer"].(map[string]any); ok {
							if s := extractText(lir["text"]); s != "" {
								parts = append(parts, s)
							}
						}
					}
					s := strings.Join(parts, " · ")
					if s == "" {
						continue
					}
					if i == 0 && it.Channel == "" {
						it.Channel = s
					} else {
						rest = append(rest, s)
					}
				}
				it.Meta = strings.Join(rest, " · ")
			}
		}
	}
	return it, it.Title != ""
}

func parseVideoRenderer(m map[string]any) (VideoItem, bool) {
	id, _ := m["videoId"].(string)
	if !reVideoID.MatchString(id) {
		return VideoItem{}, false
	}
	it := VideoItem{
		ID:       id,
		Title:    extractText(m["title"]),
		Channel:  extractText(m["ownerText"]),
		Duration: extractText(m["lengthText"]),
		ThumbURL: extractThumbURL(m["thumbnail"]),
	}
	if it.Channel == "" {
		it.Channel = extractText(m["shortBylineText"])
	}
	if it.Channel == "" {
		it.Channel = extractText(m["longBylineText"])
	}
	var meta []string
	if v := extractText(m["shortViewCountText"]); v != "" {
		meta = append(meta, v)
	}
	if p := extractText(m["publishedTimeText"]); p != "" {
		meta = append(meta, p)
	}
	it.Meta = strings.Join(meta, " · ")
	if it.Duration == "" {
		it.Duration = extractOverlayBadge(m["thumbnailOverlays"])
	}
	return it, it.Title != ""
}

func extractText(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		if s, ok := x["simpleText"].(string); ok && s != "" {
			return strings.TrimSpace(s)
		}
		if s, ok := x["content"].(string); ok && s != "" {
			return strings.TrimSpace(s)
		}
		if runs, ok := x["runs"].([]any); ok {
			var b strings.Builder
			for _, r := range runs {
				rm, _ := r.(map[string]any)
				if t, ok := rm["text"].(string); ok {
					b.WriteString(t)
				}
			}
			return strings.TrimSpace(b.String())
		}
	}
	return ""
}

func extractThumbURL(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	pick := func(arr []any) string {
		bestURL := ""
		bestW := 0
		for _, item := range arr {
			im, _ := item.(map[string]any)
			u, _ := im["url"].(string)
			if u == "" {
				continue
			}
			if strings.HasPrefix(u, "//") {
				u = "https:" + u
			}
			w := 0
			if wf, ok := im["width"].(float64); ok {
				w = int(wf)
			}
			// Prefer ~320-480px wide thumbnails (crisp on Show 8, low RAM/bandwidth).
			if bestURL == "" || (w >= 240 && w <= 640 && (bestW < 240 || bestW > 640 || w > bestW)) || (bestW < 240 && w > bestW) {
				bestURL, bestW = u, w
			}
		}
		return bestURL
	}
	if arr, ok := m["thumbnails"].([]any); ok {
		return pick(arr)
	}
	if arr, ok := m["sources"].([]any); ok {
		return pick(arr)
	}
	return ""
}

func extractOverlayBadge(v any) string {
	arr, ok := v.([]any)
	if !ok {
		return ""
	}
	for _, item := range arr {
		m, _ := item.(map[string]any)
		if ts, ok := m["thumbnailOverlayTimeStatusRenderer"].(map[string]any); ok {
			if s := extractText(ts["text"]); s != "" {
				return s
			}
		}
		if bo, ok := m["thumbnailBottomOverlayViewModel"].(map[string]any); ok {
			if badges, ok := bo["badges"].([]any); ok {
				for _, b := range badges {
					bm, _ := b.(map[string]any)
					if tb, ok := bm["thumbnailBadgeViewModel"].(map[string]any); ok {
						if s := extractText(tb["text"]); s != "" {
							return s
						}
					}
				}
			}
		}
	}
	return ""
}

// fetchSuggestions retrieves live YouTube search autocomplete suggestions for q.
// Neither query text nor suggestions are ever logged.
func fetchSuggestions(ctx context.Context, query string) ([]string, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	sep := "?"
	if strings.Contains(suggestEndpointURL, "?") {
		sep = "&"
	}
	u := suggestEndpointURL + sep + "client=youtube&ds=yt&q=" + url.QueryEscape(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := suggestClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("ytapp: suggestions request failed")
	}
	b, err := readAllLimit(resp.Body, 256<<10)
	if err != nil {
		return nil, err
	}
	return parseSuggestions(b), nil
}

// parseSuggestions parses YouTube's autocomplete payload, handling both JSONP
// (`window.google.ac.h(["q",[["s1",0,...],...]])`) and plain JSON (`["q",["s1",...]]`).
func parseSuggestions(raw []byte) []string {
	s := bytes.TrimSpace(raw)
	start := bytes.IndexByte(s, '[')
	end := bytes.LastIndexByte(s, ']')
	if start < 0 || end <= start {
		return nil
	}
	var arr []any
	if json.Unmarshal(s[start:end+1], &arr) != nil || len(arr) < 2 {
		return nil
	}
	list, ok := arr[1].([]any)
	if !ok {
		return nil
	}
	seen := make(map[string]bool, 6)
	out := make([]string, 0, 6)
	for _, entry := range list {
		var text string
		switch v := entry.(type) {
		case string:
			text = v
		case []any:
			if len(v) > 0 {
				text, _ = v[0].(string)
			}
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		key := strings.ToLower(text)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, text)
		if len(out) >= 6 {
			break
		}
	}
	return out
}

// isPlayableLockupType accepts all playable single-video YouTube lockup types (standard videos,
// music videos, shorts, livestreams, podcast episodes) while excluding playlists/channels/albums.
func isPlayableLockupType(ct string) bool {
	switch ct {
	case "", "LOCKUP_CONTENT_TYPE_VIDEO", "LOCKUP_CONTENT_TYPE_MUSIC",
		"LOCKUP_CONTENT_TYPE_SHORT", "LOCKUP_CONTENT_TYPE_LIVESTREAM",
		"LOCKUP_CONTENT_TYPE_PODCAST_EPISODE":
		return true
	default:
		return false
	}
}

// fetchPlaylists fetches the active user's playlists via TVHTML5 FEplaylist_aggregation (falling
// back to FElibrary if empty).
func (f *Feature) fetchPlaylists(ctx context.Context) (*PlaylistPage, error) {
	accessToken, _, signedIn := f.ActiveAuth(ctx)
	if !signedIn {
		return &PlaylistPage{NeedsSignIn: true}, nil
	}
	var lastErr error
	var anyOK bool
	for _, browseID := range []string{"FEplaylist_aggregation", "FElibrary"} {
		bodyMap := map[string]any{
			"context": map[string]any{
				"client": map[string]any{
					"clientName":    tvClientName,
					"clientVersion": tvClientVersion,
					"hl":            "en",
				},
			},
			"browseId": browseID,
		}
		b, err := f.postInnerTube(ctx, browseEndpointURL, bodyMap, accessToken)
		if err != nil {
			lastErr = err
			continue
		}
		var root any
		if err := json.Unmarshal(b, &root); err != nil {
			lastErr = err
			continue
		}
		anyOK = true
		items := parsePlaylistResponseWithOpts(root, f.AdBlockEnabled())
		if len(items) > 0 {
			return &PlaylistPage{Items: items}, nil
		}
	}
	if !anyOK && lastErr != nil {
		return nil, lastErr
	}
	return &PlaylistPage{}, nil
}

// fetchPlaylistVideos fetches the videos inside playlistID (browseId "VL" + playlistID).
func (f *Feature) fetchPlaylistVideos(ctx context.Context, playlistID, continuation string) (*FeedPage, error) {
	accessToken, _, signedIn := f.ActiveAuth(ctx)
	if !signedIn {
		return &FeedPage{NeedsSignIn: true}, nil
	}
	pid := strings.TrimSpace(playlistID)
	if pid == "" {
		return &FeedPage{}, nil
	}
	bodyMap := map[string]any{
		"context": map[string]any{
			"client": map[string]any{
				"clientName":    tvClientName,
				"clientVersion": tvClientVersion,
				"hl":            "en",
			},
		},
	}
	if continuation != "" {
		bodyMap["continuation"] = continuation
	} else {
		if !strings.HasPrefix(pid, "VL") {
			pid = "VL" + pid
		}
		bodyMap["browseId"] = pid
	}
	b, err := f.postInnerTube(ctx, browseEndpointURL, bodyMap, accessToken)
	if err != nil {
		return nil, err
	}
	var root any
	if err := json.Unmarshal(b, &root); err != nil {
		return nil, err
	}
	items, nextCont := parseFeedResponseWithOpts(root, f.AdBlockEnabled())
	return &FeedPage{Items: items, Continuation: nextCont}, nil
}

// parsePlaylistResponse extracts deduplicated PlaylistItems from YouTube TVHTML5 playlist browse
// responses (supporting 2026 lockupViewModel playlists, tileRenderer, and classic renderers).
func parsePlaylistResponse(root any) []PlaylistItem {
	return parsePlaylistResponseWithOpts(root, true)
}

func parsePlaylistResponseWithOpts(root any, blockAds bool) []PlaylistItem {
	seen := map[string]bool{}
	var out []PlaylistItem
	add := func(pl PlaylistItem) {
		pl.ID = strings.TrimPrefix(strings.TrimSpace(pl.ID), "VL")
		pl.Title = strings.TrimSpace(pl.Title)
		if pl.ID == "" || pl.Title == "" || seen[pl.ID] {
			return
		}
		seen[pl.ID] = true
		out = append(out, pl)
	}

	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if lvm, ok := x["lockupViewModel"].(map[string]any); ok {
				if !blockAds || !hasAdMarker(lvm) {
					if pl, ok := parsePlaylistLockup(lvm); ok {
						add(pl)
					}
				}
				return
			}
			if tr, ok := x["tileRenderer"].(map[string]any); ok {
				if !blockAds || !hasAdMarker(tr) {
					if pl, ok := parsePlaylistTile(tr); ok {
						add(pl)
					}
				}
				return
			}
			for _, key := range []string{"gridPlaylistRenderer", "playlistRenderer"} {
				if pr, ok := x[key].(map[string]any); ok {
					if !blockAds || !hasAdMarker(pr) {
						if pl, ok := parseClassicPlaylist(pr); ok {
							add(pl)
						}
					}
					return
				}
			}
			keys := make([]string, 0, len(x))
			for k := range x {
				if blockAds && isAdContainerKey(k) {
					continue
				}
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(x[k])
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(root)
	return out
}

func parsePlaylistLockup(m map[string]any) (PlaylistItem, bool) {
	ct, _ := m["contentType"].(string)
	if ct != "LOCKUP_CONTENT_TYPE_PLAYLIST" && ct != "LOCKUP_CONTENT_TYPE_PODCAST" {
		return PlaylistItem{}, false
	}
	id, _ := m["contentId"].(string)
	if id == "" {
		return PlaylistItem{}, false
	}
	pl := PlaylistItem{ID: id}
	if metaWrap, ok := m["metadata"].(map[string]any); ok {
		if lm, ok := metaWrap["lockupMetadataViewModel"].(map[string]any); ok {
			pl.Title = extractText(lm["title"])
			if cmWrap, ok := lm["metadata"].(map[string]any); ok {
				if cm, ok := cmWrap["contentMetadataViewModel"].(map[string]any); ok {
					if rows, ok := cm["metadataRows"].([]any); ok {
						var parts []string
						for _, r := range rows {
							rm, _ := r.(map[string]any)
							mp, _ := rm["metadataParts"].([]any)
							for _, p := range mp {
								pm, _ := p.(map[string]any)
								if s := extractText(pm["text"]); s != "" {
									parts = append(parts, s)
								}
							}
						}
						pl.Subtitle = strings.Join(parts, " · ")
					}
				}
			}
		}
	}
	if ci, ok := m["contentImage"].(map[string]any); ok {
		if ctv, ok := ci["collectionThumbnailViewModel"].(map[string]any); ok {
			if pt, ok := ctv["primaryThumbnail"].(map[string]any); ok {
				if tv, ok := pt["thumbnailViewModel"].(map[string]any); ok {
					pl.ThumbURL = extractThumbURL(tv["image"])
					pl.Count = extractOverlayBadge(tv["overlays"])
				}
			}
		}
		if pl.ThumbURL == "" {
			if tv, ok := ci["thumbnailViewModel"].(map[string]any); ok {
				pl.ThumbURL = extractThumbURL(tv["image"])
				if pl.Count == "" {
					pl.Count = extractOverlayBadge(tv["overlays"])
				}
			}
		}
	}
	return pl, pl.Title != ""
}

func parsePlaylistTile(m map[string]any) (PlaylistItem, bool) {
	ct, _ := m["contentType"].(string)
	if ct == "TILE_CONTENT_TYPE_VIDEO" {
		return PlaylistItem{}, false
	}
	var id string
	if cmd, ok := m["onSelectCommand"].(map[string]any); ok {
		if be, ok := cmd["browseEndpoint"].(map[string]any); ok {
			if bid, _ := be["browseId"].(string); strings.HasPrefix(bid, "VL") {
				id = strings.TrimPrefix(bid, "VL")
			}
		}
		if id == "" && ct == "TILE_CONTENT_TYPE_PLAYLIST" {
			if we, ok := cmd["watchEndpoint"].(map[string]any); ok {
				id, _ = we["playlistId"].(string)
			}
		}
	}
	if id == "" && ct == "TILE_CONTENT_TYPE_PLAYLIST" {
		id, _ = m["contentId"].(string)
	}
	if id == "" {
		return PlaylistItem{}, false
	}
	pl := PlaylistItem{ID: id}
	if hdr, ok := m["header"].(map[string]any); ok {
		if th, ok := hdr["tileHeaderRenderer"].(map[string]any); ok {
			pl.ThumbURL = extractThumbURL(th["thumbnail"])
			pl.Count = extractOverlayBadge(th["thumbnailOverlays"])
		}
	}
	if meta, ok := m["metadata"].(map[string]any); ok {
		if tm, ok := meta["tileMetadataRenderer"].(map[string]any); ok {
			pl.Title = extractText(tm["title"])
			if lines, ok := tm["lines"].([]any); ok && len(lines) > 0 {
				var parts []string
				for _, l := range lines {
					lm, _ := l.(map[string]any)
					lr, _ := lm["lineRenderer"].(map[string]any)
					items, _ := lr["items"].([]any)
					for _, li := range items {
						lim, _ := li.(map[string]any)
						if lir, ok := lim["lineItemRenderer"].(map[string]any); ok {
							if s := extractText(lir["text"]); s != "" {
								parts = append(parts, s)
							}
						}
					}
				}
				pl.Subtitle = strings.Join(parts, " · ")
			}
		}
	}
	return pl, pl.Title != ""
}

func parseClassicPlaylist(m map[string]any) (PlaylistItem, bool) {
	id, _ := m["playlistId"].(string)
	if id == "" {
		return PlaylistItem{}, false
	}
	pl := PlaylistItem{
		ID:       id,
		Title:    extractText(m["title"]),
		Count:    extractText(m["videoCountShortText"]),
		Subtitle: extractText(m["shortBylineText"]),
		ThumbURL: extractThumbURL(m["thumbnail"]),
	}
	if pl.Count == "" {
		pl.Count = extractText(m["videoCountText"])
	}
	if pl.ThumbURL == "" {
		if thumbs, ok := m["thumbnails"].([]any); ok && len(thumbs) > 0 {
			pl.ThumbURL = extractThumbURL(thumbs[0])
		}
	}
	return pl, pl.Title != ""
}
