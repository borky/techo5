//go:build !dot && !spot && !panel

package ytapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
)

// SmartTube-style SponsorBlock + DeArrow integrations (fork-only, FORK.md).
//
// Both APIs use privacy-preserving 4-hex-char SHA-256 hash-prefix lookups so full video IDs are
// never transmitted to SponsorBlock/DeArrow servers, and neither video IDs nor titles are logged.

var (
	sponsorBlockURL = "https://sponsor.ajay.app/api/skipSegments"
	deArrowURL      = "https://sponsor.ajay.app/api/branding"
	sbHTTPClient    = &http.Client{Timeout: 6 * time.Second}
	sbSeekVideo     = video.Seek
	sbVideoState    = func() video.State { return video.Get().State() }
	sbPollInterval  = 250 * time.Millisecond
)

var sponsorCategories = []string{
	"sponsor",
	"selfpromo",
	"interaction",
	"intro",
	"outro",
	"music_offtopic",
}

type sponsorSegment struct {
	UUID     string
	Category string
	Start    time.Duration
	End      time.Duration
}

type deArrowEntry struct {
	title     string
	checkedAt time.Time
}

type enhancementState struct {
	mu           sync.Mutex
	watchGen     int
	watchStop    context.CancelFunc
	notice       string
	noticeUntil  time.Time
	deArrowCache map[string]deArrowEntry
}

const (
	deArrowCacheMax = 512
	deArrowTTL      = time.Hour
	skipNoticeTTL   = 3500 * time.Millisecond
)

func sha256Prefix4(videoID string) string {
	sum := sha256.Sum256([]byte(videoID))
	return hex.EncodeToString(sum[:2])
}

func sponsorCategoryLabel(cat string) string {
	switch cat {
	case "sponsor":
		return "sponsor"
	case "selfpromo":
		return "self-promo"
	case "interaction":
		return "reminder"
	case "intro":
		return "intro"
	case "outro":
		return "outro"
	case "music_offtopic":
		return "non-music"
	default:
		return "segment"
	}
}

// fetchSponsorSegments queries SponsorBlock's hash-prefix endpoint and returns sorted skip
// segments for videoID.
func fetchSponsorSegments(ctx context.Context, videoID string) ([]sponsorSegment, error) {
	if !reVideoID.MatchString(videoID) {
		return nil, nil
	}
	q := url.Values{}
	for _, cat := range sponsorCategories {
		q.Add("category", cat)
	}
	q.Set("actionType", "skip")
	u := strings.TrimRight(sponsorBlockURL, "/") + "/" + sha256Prefix4(videoID) + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "TECHO5-YouTube/1.0")
	resp, err := sbHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil
	}
	b, err := readAllLimit(resp.Body, 512<<10)
	if err != nil {
		return nil, err
	}
	var entries []struct {
		VideoID  string `json:"videoID"`
		Segments []struct {
			UUID       string    `json:"UUID"`
			Category   string    `json:"category"`
			ActionType string    `json:"actionType"`
			Segment    []float64 `json:"segment"`
		} `json:"segments"`
	}
	if json.Unmarshal(b, &entries) != nil {
		return nil, nil
	}
	var out []sponsorSegment
	for _, e := range entries {
		if e.VideoID != videoID {
			continue
		}
		for _, s := range e.Segments {
			if len(s.Segment) < 2 {
				continue
			}
			if s.ActionType != "" && s.ActionType != "skip" {
				continue
			}
			start := time.Duration(s.Segment[0] * float64(time.Second))
			end := time.Duration(s.Segment[1] * float64(time.Second))
			if end-start < 500*time.Millisecond {
				continue
			}
			out = append(out, sponsorSegment{
				UUID:     s.UUID,
				Category: s.Category,
				Start:    start,
				End:      end,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	return out, nil
}

// WatchVideoForSponsorBlock starts a lightweight background SponsorBlock monitor for videoID
// playing under playerID. Works for videos started from either ytapp or ytcast.
func (f *Feature) WatchVideoForSponsorBlock(videoID string, playerID uint64) {
	if !reVideoID.MatchString(videoID) || playerID == 0 || !f.Enabled() || !f.SponsorBlockEnabled() {
		f.stopSponsorWatch()
		return
	}
	f.mu.Lock()
	baseCtx := f.runCtx
	f.mu.Unlock()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(baseCtx)
	f.enh.mu.Lock()
	if f.enh.watchStop != nil {
		f.enh.watchStop()
	}
	f.enh.watchGen++
	gen := f.enh.watchGen
	f.enh.watchStop = cancel
	f.enh.mu.Unlock()

	go func() {
		defer cancel()
		fctx, fcancel := context.WithTimeout(ctx, 6*time.Second)
		segs, err := fetchSponsorSegments(fctx, videoID)
		fcancel()
		if err != nil || len(segs) == 0 || ctx.Err() != nil {
			return
		}
		skipped := make(map[string]bool, len(segs))
		tick := time.NewTicker(sbPollInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if !f.SponsorBlockEnabled() {
					return
				}
				st := sbVideoState()
				if st.ID != playerID || !st.Active() {
					return
				}
				if st.Phase != video.Playing {
					continue
				}
				for _, seg := range segs {
					key := seg.UUID
					if key == "" {
						key = seg.Category + ":" + seg.Start.String()
					}
					if skipped[key] {
						continue
					}
					if st.Pos >= seg.Start && st.Pos < seg.End-500*time.Millisecond {
						target := seg.End
						if st.Dur > 2*time.Second && target > st.Dur-time.Second {
							target = st.Dur - time.Second
						}
						if target <= st.Pos+500*time.Millisecond {
							skipped[key] = true
							continue
						}
						skipped[key] = true
						if err := sbSeekVideo(playerID, target); err == nil {
							f.setSkipNotice("Skipped " + sponsorCategoryLabel(seg.Category))
						}
						break
					}
				}
				f.enh.mu.Lock()
				stale := gen != f.enh.watchGen
				f.enh.mu.Unlock()
				if stale {
					return
				}
			}
		}
	}()
}

func (f *Feature) stopSponsorWatch() {
	f.enh.mu.Lock()
	if f.enh.watchStop != nil {
		f.enh.watchStop()
		f.enh.watchStop = nil
	}
	f.enh.watchGen++
	f.enh.mu.Unlock()
}

func (f *Feature) setSkipNotice(msg string) {
	f.enh.mu.Lock()
	f.enh.notice = msg
	f.enh.noticeUntil = time.Now().Add(skipNoticeTTL)
	f.enh.mu.Unlock()
	f.emitChanged()
}

// SkipNotice returns a brief SponsorBlock toast (e.g. "Skipped sponsor") while active, or "".
func SkipNotice() string {
	return Get().SkipNotice()
}

// SkipNotice returns the active SponsorBlock toast message, or empty once expired.
func (f *Feature) SkipNotice() string {
	f.enh.mu.Lock()
	defer f.enh.mu.Unlock()
	if f.enh.notice != "" && time.Now().Before(f.enh.noticeUntil) {
		return f.enh.notice
	}
	return ""
}

// cleanDeArrowTitle strips DeArrow's optional `>` word-case-preservation markers cleanly.
func cleanDeArrowTitle(s string) string {
	if !strings.Contains(s, ">") {
		return strings.TrimSpace(s)
	}
	parts := strings.Fields(s)
	for i, p := range parts {
		parts[i] = strings.TrimPrefix(p, ">")
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

// pickDeArrowTitle selects the top community-voted non-original title from a DeArrow branding entry.
func pickDeArrowTitle(titles []deArrowTitleResp) string {
	var best string
	bestVotes := -1
	bestLocked := false
	for _, t := range titles {
		if t.Original || t.Votes < 0 {
			continue
		}
		clean := cleanDeArrowTitle(t.Title)
		if clean == "" {
			continue
		}
		if t.Locked && (!bestLocked || t.Votes > bestVotes) {
			best, bestVotes, bestLocked = clean, t.Votes, true
		} else if !bestLocked && t.Votes > bestVotes {
			best, bestVotes = clean, t.Votes
		}
	}
	return best
}

type deArrowTitleResp struct {
	Title    string `json:"title"`
	Original bool   `json:"original"`
	Votes    int    `json:"votes"`
	Locked   bool   `json:"locked"`
}

// fetchDeArrowPrefix fetches DeArrow titles for all videos matching a 4-hex-char SHA-256 prefix.
// ok is true only when the server answered cleanly (HTTP 200 or 404), so transient errors/timeouts
// are never cached.
func fetchDeArrowPrefix(ctx context.Context, prefix string) (map[string]string, bool) {
	u := strings.TrimRight(deArrowURL, "/") + "/" + prefix
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("User-Agent", "TECHO5-YouTube/1.0")
	resp, err := sbHTTPClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return map[string]string{}, true
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	b, err := readAllLimit(resp.Body, 512<<10)
	if err != nil {
		return nil, false
	}
	var payload map[string]struct {
		Titles []deArrowTitleResp `json:"titles"`
	}
	if json.Unmarshal(b, &payload) != nil {
		return nil, false
	}
	out := make(map[string]string, len(payload))
	for vid, data := range payload {
		if t := pickDeArrowTitle(data.Titles); t != "" {
			out[vid] = t
		}
	}
	return out, true
}

// ApplyDeArrow replaces clickbait titles in items with community-voted DeArrow titles when
// enabled. Processes all uncached prefixes with a bounded worker pool (5 concurrent requests)
// and only caches successful HTTP 200/404 lookups so timeouts retry cleanly.
func (f *Feature) ApplyDeArrow(ctx context.Context, items []VideoItem) ([]VideoItem, bool) {
	if !f.Enabled() || !f.DeArrowEnabled() || len(items) == 0 {
		return items, false
	}
	now := time.Now()

	// Group all uncached video IDs by their 4-char SHA-256 prefix.
	prefixes := map[string][]string{}
	f.enh.mu.Lock()
	if f.enh.deArrowCache == nil {
		f.enh.deArrowCache = map[string]deArrowEntry{}
	}
	for i := range items {
		vid := items[i].ID
		if !reVideoID.MatchString(vid) {
			continue
		}
		if e, ok := f.enh.deArrowCache[vid]; ok && now.Sub(e.checkedAt) < deArrowTTL {
			continue
		}
		p := sha256Prefix4(vid)
		prefixes[p] = append(prefixes[p], vid)
	}
	f.enh.mu.Unlock()

	if len(prefixes) > 0 {
		const maxConc = 5
		sem := make(chan struct{}, maxConc)
		var wg sync.WaitGroup
		var resMu sync.Mutex
		fetched := map[string]string{}
		succeeded := map[string]bool{}
		for pref := range prefixes {
			if ctx.Err() != nil {
				break
			}
			pref := pref
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-sem }()
				m, ok := fetchDeArrowPrefix(ctx, pref)
				if !ok {
					return
				}
				resMu.Lock()
				succeeded[pref] = true
				for k, v := range m {
					fetched[k] = v
				}
				resMu.Unlock()
			}()
		}
		wg.Wait()

		if len(succeeded) > 0 {
			f.enh.mu.Lock()
			if len(f.enh.deArrowCache) > deArrowCacheMax {
				for k, e := range f.enh.deArrowCache {
					if now.Sub(e.checkedAt) >= deArrowTTL {
						delete(f.enh.deArrowCache, k)
					}
				}
				if len(f.enh.deArrowCache) > deArrowCacheMax {
					f.enh.deArrowCache = map[string]deArrowEntry{}
				}
			}
			for pref, vids := range prefixes {
				if !succeeded[pref] {
					continue
				}
				for _, vid := range vids {
					f.enh.deArrowCache[vid] = deArrowEntry{
						title:     fetched[vid],
						checkedAt: now,
					}
				}
			}
			f.enh.mu.Unlock()
		}
	}

	out := append([]VideoItem(nil), items...)
	changed := false
	f.enh.mu.Lock()
	for i := range out {
		if e, ok := f.enh.deArrowCache[out[i].ID]; ok && e.title != "" && e.title != out[i].Title {
			out[i].Title = e.title
			changed = true
		}
	}
	f.enh.mu.Unlock()
	return out, changed
}
