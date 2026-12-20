//go:build !dot && !spot && !panel

package ytapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// OAuth 2.0 Device Authorization Grant for YouTube TV (TVHTML5).
//
// Adding an account on the Echo Show takes ~5 seconds:
//   1. Discover YouTube TV's public OAuth client (or use optional user-supplied TV client keys).
//   2. POST /o/oauth2/device/code -> user_code + verification_url -> displayed as QR + code.
//   3. Poll /o/oauth2/token until the user taps Allow on their phone -> access + refresh token.
//   4. Fetch the account's display name, handle, avatar URL and obfuscatedGaiaId via TVHTML5
//      account_menu so the UI shows who is signed in and Lounge binds as MATCHES_RECEIVER.
//
// Tokens, device codes, user codes and GAIA IDs never cross into log output.

const (
	tvUserAgent     = "Mozilla/5.0 (ChromiumStylePlatform) Cobalt/Version"
	tvClientName    = "TVHTML5"
	tvClientNum     = "7"
	tvClientVersion = "7.20260401.16.00"
	oauthScope      = "http://gdata.youtube.com https://www.googleapis.com/auth/youtube-paid-content"
)

// Endpoint variables for tests.
var (
	ytBaseURL       = "https://www.youtube.com"
	oauthDeviceURL  = "https://www.youtube.com/o/oauth2/device/code"
	oauthTokenURL   = "https://www.youtube.com/o/oauth2/token"
	accountsListURL = "https://www.youtube.com/youtubei/v1/account/accounts_list?prettyPrint=false"
	accountMenuURL  = "https://www.youtube.com/youtubei/v1/account/account_menu?prettyPrint=false"
	oauthHTTPClient = &http.Client{Timeout: 20 * time.Second}
)

var (
	errAuthRevoked   = errors.New("ytapp: authorization revoked")
	errAuthDenied    = errors.New("ytapp: sign-in declined")
	errAuthExpired   = errors.New("ytapp: sign-in code expired")
	errClientMissing = errors.New("ytapp: could not obtain YouTube TV OAuth client")
)

var (
	reTVBaseJS       = regexp.MustCompile(`<script[^>]+id="base-js"[^>]+src="([^"]+)"`)
	reClientIdentity = regexp.MustCompile(`clientId:"([^"]+)",[^"]*?:"([^"]+)"`)
)

type oauthClientCreds struct {
	id     string
	secret string
	at     time.Time
}

type cachedToken struct {
	access  string
	expires time.Time
}

// LoginStatus describes the active on-device QR sign-in session.
type LoginStatus struct {
	Active          bool
	Loading         bool
	VerificationURL string // e.g. "https://www.google.com/device"
	QRURL           string // pre-filled URL for QR code when possible
	UserCode        string // e.g. "ABCD-EFGH"
	ExpiresAt       time.Time
	Done            bool
	ProfileName     string
	Err             string // safe human-readable error message
}

type deviceCodeResp struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURL         string `json:"verification_url"`
	VerificationURLComplete string `json:"verification_url_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
	Error                   string `json:"error"`
}

type tokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Error        string `json:"error"`
}

// tvClient returns the OAuth client credentials: custom user-supplied keys if configured, else
// dynamically discovered from youtube.com/tv's base-js bundle (cached for 6 hours).
func (f *Feature) tvClient(ctx context.Context) (string, string, error) {
	f.mu.Lock()
	cid, csec := strings.TrimSpace(f.state.ClientID), strings.TrimSpace(f.state.ClientSecret)
	cached := f.tvCreds
	f.mu.Unlock()
	if cid != "" && csec != "" {
		return cid, csec, nil
	}
	if cached.id != "" && cached.secret != "" && time.Since(cached.at) < 6*time.Hour {
		return cached.id, cached.secret, nil
	}
	id, sec, err := discoverTVClient(ctx)
	if err != nil {
		return "", "", err
	}
	f.mu.Lock()
	f.tvCreds = oauthClientCreds{id: id, secret: sec, at: time.Now()}
	f.mu.Unlock()
	return id, sec, nil
}

func discoverTVClient(ctx context.Context) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ytBaseURL+"/tv", nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", tvUserAgent)
	req.Header.Set("Referer", ytBaseURL+"/tv")
	req.Header.Set("Accept-Language", "en-US")
	html, err := readBody(oauthHTTPClient, req, 2<<20)
	if err != nil {
		return "", "", err
	}
	m := reTVBaseJS.FindSubmatch(html)
	if len(m) < 2 {
		return "", "", errClientMissing
	}
	jsURL := string(m[1])
	if strings.HasPrefix(jsURL, "/") {
		jsURL = ytBaseURL + jsURL
	}
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, jsURL, nil)
	if err != nil {
		return "", "", err
	}
	req2.Header.Set("User-Agent", tvUserAgent)
	req2.Header.Set("Referer", ytBaseURL+"/tv")
	req2.Header.Set("Accept-Language", "en-US")
	js, err := readBody(oauthHTTPClient, req2, 12<<20)
	if err != nil {
		return "", "", err
	}
	cm := reClientIdentity.FindSubmatch(js)
	if len(cm) < 3 {
		return "", "", errClientMissing
	}
	return string(cm[1]), string(cm[2]), nil
}

func requestDeviceCode(ctx context.Context, clientID string) (deviceCodeResp, error) {
	payload, _ := json.Marshal(map[string]string{
		"client_id":    clientID,
		"scope":        oauthScope,
		"device_id":    newID(),
		"device_model": "ytlr::",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthDeviceURL, bytes.NewReader(payload))
	if err != nil {
		return deviceCodeResp{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", tvUserAgent)
	b, err := readBody(oauthHTTPClient, req, 1<<20)
	if err != nil {
		return deviceCodeResp{}, err
	}
	var out deviceCodeResp
	if err := json.Unmarshal(b, &out); err != nil {
		return deviceCodeResp{}, err
	}
	if out.Error != "" || out.DeviceCode == "" || out.UserCode == "" {
		return deviceCodeResp{}, errors.New("ytapp: invalid device code response")
	}
	if out.Interval < 2 {
		out.Interval = 5
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 1800
	}
	return out, nil
}

func pollDeviceToken(ctx context.Context, clientID, clientSecret, deviceCode string) (tokenResp, string, error) {
	payload, _ := json.Marshal(map[string]string{
		"client_id":     clientID,
		"client_secret": clientSecret,
		"code":          deviceCode,
		"grant_type":    "http://oauth.net/grant_type/device/1.0",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthTokenURL, bytes.NewReader(payload))
	if err != nil {
		return tokenResp{}, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", tvUserAgent)
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return tokenResp{}, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return tokenResp{}, "", err
	}
	var out tokenResp
	_ = json.Unmarshal(b, &out)
	if out.Error != "" {
		return tokenResp{}, out.Error, nil
	}
	if resp.StatusCode != http.StatusOK || out.AccessToken == "" {
		return tokenResp{}, "", fmt.Errorf("ytapp: token http %d", resp.StatusCode)
	}
	return out, "", nil
}

func refreshAccessToken(ctx context.Context, clientID, clientSecret, refreshToken string) (tokenResp, error) {
	payload, _ := json.Marshal(map[string]string{
		"client_id":     clientID,
		"client_secret": clientSecret,
		"refresh_token": refreshToken,
		"grant_type":    "refresh_token",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthTokenURL, bytes.NewReader(payload))
	if err != nil {
		return tokenResp{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", tvUserAgent)
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return tokenResp{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return tokenResp{}, err
	}
	var out tokenResp
	_ = json.Unmarshal(b, &out)
	if out.Error == "invalid_grant" || out.Error == "unauthorized_client" {
		return tokenResp{}, errAuthRevoked
	}
	if out.Error != "" {
		return tokenResp{}, errors.New("ytapp: token refresh refused")
	}
	if resp.StatusCode != http.StatusOK || out.AccessToken == "" {
		return tokenResp{}, fmt.Errorf("ytapp: refresh http %d", resp.StatusCode)
	}
	return out, nil
}

// accessToken returns a valid Bearer access token for profile id, refreshing proactively with
// per-profile single-flight serialization so concurrent callers never trigger duplicate refreshes.
func (f *Feature) accessToken(ctx context.Context, profileID string, forceRefresh bool) (string, string, error) {
	if profileID == "" {
		return "", "", errors.New("ytapp: no active profile")
	}
	f.mu.Lock()
	var prof Profile
	found := false
	for _, p := range f.state.Profiles {
		if p.ID == profileID {
			prof, found = p, true
			break
		}
	}
	if !found || prof.RefreshToken == "" {
		f.mu.Unlock()
		return "", "", errors.New("ytapp: profile not found")
	}
	if !forceRefresh {
		if ct, ok := f.tokens[profileID]; ok && ct.access != "" && time.Now().Add(5*time.Minute).Before(ct.expires) {
			f.mu.Unlock()
			return ct.access, prof.GaiaID, nil
		}
	}
	if f.revoked[profileID] && !forceRefresh {
		f.mu.Unlock()
		return "", "", errAuthRevoked
	}
	f.mu.Unlock()

	f.refreshMu.Lock()
	defer f.refreshMu.Unlock()

	// Re-check after acquiring refreshMu in case another goroutine just refreshed it.
	if !forceRefresh {
		f.mu.Lock()
		if ct, ok := f.tokens[profileID]; ok && ct.access != "" && time.Now().Add(5*time.Minute).Before(ct.expires) {
			gaia := prof.GaiaID
			f.mu.Unlock()
			return ct.access, gaia, nil
		}
		f.mu.Unlock()
	}

	cid, csec, err := f.tvClient(ctx)
	if err != nil {
		return "", "", err
	}
	tok, err := refreshAccessToken(ctx, cid, csec, prof.RefreshToken)
	if err != nil {
		if errors.Is(err, errAuthRevoked) {
			f.mu.Lock()
			f.revoked[profileID] = true
			delete(f.tokens, profileID)
			f.mu.Unlock()
			f.emitChanged()
		}
		return "", "", err
	}
	ttl := time.Duration(tok.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 50 * time.Minute
	}
	f.mu.Lock()
	if f.tokens == nil {
		f.tokens = map[string]cachedToken{}
	}
	f.tokens[profileID] = cachedToken{access: tok.AccessToken, expires: time.Now().Add(ttl)}
	delete(f.revoked, profileID)
	f.mu.Unlock()
	return tok.AccessToken, prof.GaiaID, nil
}

// fetchAccountInfo calls InnerTube account/accounts_list (TVHTML5's real identity endpoint,
// falling back to account/account_menu) with the Bearer token to read the user's display name,
// handle, avatar URL and obfuscatedGaiaId.
func fetchAccountInfo(ctx context.Context, accessToken string) (name, handle, avatarURL, gaiaID string) {
	post := func(endpoint string, payload map[string]any) (n, h, av, g string) {
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return "", "", "", ""
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", tvUserAgent)
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("X-Youtube-Client-Name", tvClientNum)
		req.Header.Set("X-Youtube-Client-Version", tvClientVersion)
		b, err := readBody(oauthHTTPClient, req, 2<<20)
		if err != nil {
			return "", "", "", ""
		}
		var root any
		if json.Unmarshal(b, &root) != nil {
			return "", "", "", ""
		}
		return parseAccountMenu(root)
	}

	clientCtx := map[string]any{
		"client": map[string]any{
			"clientName":    tvClientName,
			"clientVersion": tvClientVersion,
			"hl":            "en",
		},
	}
	name, handle, avatarURL, gaiaID = post(accountsListURL, map[string]any{
		"context": clientCtx,
		"accountReadMask": map[string]any{
			"returnOwner": true,
		},
	})
	if name == "" || gaiaID == "" {
		n2, h2, av2, g2 := post(accountMenuURL, map[string]any{
			"context": clientCtx,
		})
		if name == "" {
			name = n2
		}
		if handle == "" {
			handle = h2
		}
		if avatarURL == "" {
			avatarURL = av2
		}
		if gaiaID == "" {
			gaiaID = g2
		}
	}
	if strings.TrimSpace(name) == "" {
		name = "YouTube user"
	}
	return name, handle, avatarURL, gaiaID
}

type accountCandidate struct {
	name      string
	handle    string
	avatarURL string
	gaiaID    string
	selected  bool
	child     bool
}

// parseAccountMenu walks YouTube's accounts_list or account_menu response defensively to extract
// account name, handle, avatar URL and obfuscatedGaiaId across schema revisions.
func parseAccountMenu(root any) (name, handle, avatarURL, gaiaID string) {
	var (
		hdrName, hdrHandle, hdrAvatar string
		fallbackGaia                  string
		cands                         []accountCandidate
	)
	readItem := func(item map[string]any) {
		var c accountCandidate
		c.name = extractText(item["accountName"])
		c.handle = extractText(item["accountByline"])
		if c.handle == "" {
			c.handle = extractText(item["channelHandle"])
		}
		if c.handle == "" {
			c.handle = extractText(item["email"])
		}
		c.avatarURL = extractThumbURL(item["accountPhoto"])
		c.gaiaID, c.child = extractGaiaFromTokens(item["serviceEndpoint"])
		if c.gaiaID == "" {
			if g, ok := item["obfuscatedGaiaId"].(string); ok && g != "" {
				c.gaiaID = g
			}
		}
		c.selected, _ = item["isSelected"].(bool)
		if c.name != "" || c.gaiaID != "" {
			cands = append(cands, c)
		}
	}

	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if hdr, ok := x["activeAccountHeaderRenderer"].(map[string]any); ok {
				if hdrName == "" {
					hdrName = extractText(hdr["accountName"])
				}
				if hdrHandle == "" {
					hdrHandle = extractText(hdr["channelHandle"])
					if hdrHandle == "" {
						hdrHandle = extractText(hdr["email"])
					}
				}
				if hdrAvatar == "" {
					hdrAvatar = extractThumbURL(hdr["accountPhoto"])
				}
			}
			if item, ok := x["accountItem"].(map[string]any); ok {
				readItem(item)
			}
			if item, ok := x["accountItemRenderer"].(map[string]any); ok {
				readItem(item)
			}
			if fallbackGaia == "" {
				if g, ok := x["obfuscatedGaiaId"].(string); ok && g != "" {
					fallbackGaia = g
				} else if ds, ok := x["datasyncId"].(string); ok && ds != "" {
					// datasyncId looks like "123456789012345678901||" or "123456789012345678901||..."
					if head, _, _ := strings.Cut(ds, "|"); len(head) >= 15 {
						fallbackGaia = head
					}
				}
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(root)

	// Pick the selected account item if marked, else the first core (non-child) account item, else
	// the first item. This matches TVHTML5 accounts_list where isSelected is often omitted.
	var picked *accountCandidate
	for i := range cands {
		if cands[i].selected {
			picked = &cands[i]
			break
		}
	}
	if picked == nil {
		for i := range cands {
			if !cands[i].child {
				picked = &cands[i]
				break
			}
		}
	}
	if picked == nil && len(cands) > 0 {
		picked = &cands[0]
	}

	name, handle, avatarURL = hdrName, hdrHandle, hdrAvatar
	if picked != nil {
		if name == "" {
			name = picked.name
		}
		if handle == "" {
			handle = picked.handle
		}
		if avatarURL == "" {
			avatarURL = picked.avatarURL
		}
		gaiaID = picked.gaiaID
	}
	if gaiaID == "" {
		gaiaID = fallbackGaia
	}
	return name, handle, avatarURL, gaiaID
}

func extractGaiaFromTokens(v any) (gaia string, isChild bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return "", false
	}
	if si, ok := m["selectActiveIdentityEndpoint"].(map[string]any); ok {
		if toks, ok := si["supportedTokens"].([]any); ok {
			for _, t := range toks {
				tm, _ := t.(map[string]any)
				if _, ok := tm["personaIdToken"].(map[string]any); ok {
					isChild = true
				}
				if _, ok := tm["ulpIdToken"].(map[string]any); ok {
					isChild = true
				}
				if at, ok := tm["accountSigninToken"].(map[string]any); ok {
					if g, ok := at["obfuscatedGaiaId"].(string); ok && g != "" && gaia == "" {
						gaia = g
					}
				}
				if ds, ok := tm["datasyncIdToken"].(map[string]any); ok {
					if s, ok := ds["datasyncIdToken"].(string); ok && gaia == "" {
						if head, _, _ := strings.Cut(s, "|"); len(head) >= 15 {
							gaia = head
						}
					}
				}
			}
		}
	}
	return gaia, isChild
}

func qrActivationURL(verURL, verComplete, userCode string) string {
	if verComplete != "" {
		return verComplete
	}
	if verURL == "" {
		verURL = "https://www.google.com/device"
	}
	if userCode == "" {
		return verURL
	}
	u, err := url.Parse(verURL)
	if err != nil {
		return verURL
	}
	q := u.Query()
	q.Set("user_code", userCode)
	u.RawQuery = q.Encode()
	return u.String()
}

func readBody(client *http.Client, req *http.Request, limit int64) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ytapp: http %d", resp.StatusCode)
	}
	return b, nil
}

// authErrorSummary maps OAuth errors to safe user-facing messages with zero secret leakage.
func authErrorSummary(err error) string {
	switch {
	case errors.Is(err, errAuthDenied):
		return "Sign-in was declined on your phone."
	case errors.Is(err, errAuthExpired):
		return "Code expired. Tap Add account to try again."
	case errors.Is(err, errAuthRevoked):
		return "Account sign-in expired. Please sign in again."
	case errors.Is(err, errClientMissing):
		return "Could not initialize YouTube TV sign-in."
	case errors.Is(err, context.Canceled):
		return ""
	default:
		return "Sign-in failed. Check Wi-Fi and try again."
	}
}
