//go:build !dot && !panel

package ytcast

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The Lounge: YouTube's service a TV and the phones casting to it meet at. The screen has an id it
// keeps (generate_screen_id) and a token for it that lasts about two weeks (get_lounge_token_batch);
// with the token it opens a session (bind), whose long poll brings what the phones send, and posts to
// the same address what it has to say. A pairing code from a phone's DIAL launch, registered for the
// screen, is what lets that phone in.

const loungeBase = "https://www.youtube.com/api/lounge"

// loungeURL is where the Lounge is; a variable for the tests.
var loungeURL = loungeBase

var hc = &http.Client{Timeout: 30 * time.Second}

// Neither the bind URL nor the registration form may follow a redirect.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

var loungeClient = &http.Client{Timeout: 30 * time.Second, CheckRedirect: noRedirect}

// pollClient has no timeout of its own: a long poll is held open by YouTube for minutes, and ends with
// ctx or when YouTube closes it.
var pollClient = &http.Client{CheckRedirect: noRedirect}

// session is one bind: its ids, and the counters both sides number messages by.
type session struct {
	f        *Feature
	screen   string
	secret   string
	received bool // first message on the poll, not merely a successful bind
	device   string
	token    string
	gaia     string
	signedIn bool
	authGen  uint64
	bindMsgs []message // initial messages returned in the bind response, handled once run() starts
	stop     context.CancelFunc

	// ctx is the session's: what is sent on it ends with it.
	ctx context.Context
	// out is what is waiting to be sent, in order (sender).
	out chan []outgoing

	mu   sync.Mutex
	sid  string
	gsid string
	rid  int
	aid  int // the last message from YouTube seen: the poll asks for what came after it
	ofs  int // how many messages this side has sent
}

// errGone is the session YouTube no longer knows (an unknown SID, 400 or 410): a new one is opened.
var errGone = errors.New("ytcast: lounge session gone")

// errToken is a token YouTube refused (401): a new one is fetched.
var errToken = errors.New("ytcast: lounge token refused")

// Network errors can include the whole request URL, including pairing and viewing information.
// Only known categories cross the logging boundary, even at Debug.
func failure(err error) string {
	var status *httpFailure
	if errors.As(err, &status) {
		return status.Error()
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errGone):
		return "session ended"
	case errors.Is(err, errToken):
		return "token refused"
	case errors.Is(err, errNotPlayable):
		var pe playabilityErr
		if errors.As(err, &pe) && pe.code != "" {
			return "unavailable (" + pe.code + ")"
		}
		return "unavailable"
	default:
		return "request failed"
	}
}

// lounge keeps a session open until ctx ends, opening a new one whenever YouTube drops it, and
// registers each phone's pairing code as it comes.
func (f *Feature) lounge(ctx context.Context) {
	for wait := 2 * time.Second; ctx.Err() == nil; wait = min(wait*2, 5*time.Minute) {
		s, stage, err := f.open(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("ytcast: no lounge session", "stage", stage, "reason", failure(err), "again in", wait)
			}
			if !f.waitForRetry(ctx, wait, err) {
				return
			}
			continue
		}
		err = s.run(ctx)
		if ctx.Err() != nil {
			return
		}
		if s.received {
			wait = 2 * time.Second
		}
		if s.signedIn && errors.Is(err, errToken) {
			_, _, _ = refreshAuth(ctx)
		}
		slog.Info("ytcast: lounge session ended, opening another", "stage", "poll", "reason", failure(err), "again in", wait)
		if !f.waitForRetry(ctx, wait, err) {
			return
		}
	}
}

// authChanged wakes and re-binds the active Lounge session when the user signs in, switches
// profile, or signs out in feature/ytapp, without stopping any playing video.
func (f *Feature) authChanged() {
	f.mu.Lock()
	f.authGen++
	s := f.sess
	var stop context.CancelFunc
	if s != nil {
		stop = s.stop
	}
	select {
	case f.retry <- struct{}{}:
	default:
	}
	f.mu.Unlock()
	if stop != nil {
		slog.Info("ytcast: account changed, re-binding lounge session")
		stop()
	}
}

func attachAuth(ctx context.Context, req *http.Request) {
	if tok, _, ok := currentAuth(ctx); ok && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

// open makes sure the screen has an id and a token, and binds a session with them.
func (f *Feature) open(ctx context.Context) (*session, string, error) {
	f.mu.Lock()
	agen := f.authGen
	f.mu.Unlock()
	screen, secret, device := f.ids()
	_, gaia, signedIn := currentAuth(ctx)
	// Legacy ids cannot be upgraded in place. Replace the pair only after a valid answer.
	if screen == "" || secret == "" {
		id, key, err := screenID(ctx)
		if err != nil {
			return nil, "screen id", err
		}
		if err := f.setScreenID(id, key); err != nil {
			return nil, "save screen", err
		}
		screen, secret = id, key
	}
	token, err := loungeToken(ctx, screen)
	if err != nil {
		return nil, "token", err
	}
	s := &session{f: f, screen: screen, secret: secret, device: device, token: token, gaia: gaia, signedIn: signedIn, authGen: agen, rid: 41000 + rand.IntN(9000)}
	if err := s.bind(ctx); err != nil {
		if signedIn && errors.Is(err, errToken) {
			_, _, _ = refreshAuth(ctx)
		}
		return nil, "bind", err
	}
	return s, "", nil
}

// screenID asks YouTube for a new screen id.
func screenID(ctx context.Context) (string, string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, loungeURL+"/pairing/generate_screen_id?enable_screen_id_secret_generation=true", nil)
	attachAuth(ctx, req)
	b, err := request(loungeClient, req)
	if err != nil {
		return "", "", err
	}
	var pair struct {
		ID     string `json:"screenId"`
		Secret string `json:"screenIdSecret"`
	}
	if json.Unmarshal(b, &pair) != nil || len(pair.ID) > 128 || len(pair.Secret) > 512 ||
		strings.TrimSpace(pair.ID) == "" || strings.TrimSpace(pair.Secret) == "" {
		return "", "", errors.New("invalid screen credentials")
	}
	return pair.ID, pair.Secret, nil
}

// loungeToken asks YouTube for the screen's token.
func loungeToken(ctx context.Context, screen string) (string, error) {
	form := url.Values{"screen_ids": {screen}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, loungeURL+"/pairing/get_lounge_token_batch",
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	attachAuth(ctx, req)
	b, err := request(loungeClient, req)
	if err != nil {
		return "", err
	}
	var answer struct {
		Screens []struct {
			ScreenID    string `json:"screenId"`
			LoungeToken string `json:"loungeToken"`
		} `json:"screens"`
	}
	if err := json.Unmarshal(b, &answer); err != nil {
		return "", err
	}
	for _, s := range answer.Screens {
		if s.ScreenID == screen && s.LoungeToken != "" {
			return s.LoungeToken, nil
		}
	}
	return "", errors.New("no token for the screen in the answer")
}

// register tells YouTube a phone's pairing code is this screen's, which lets the phone in.
func (s *session) register(ctx context.Context, code string) error {
	form := url.Values{
		"access_type":  {"permanent"},
		"app":          {"lb-v4"},
		"pairing_code": {code},
		"screen_id":    {s.screen},
		"screen_name":  {friendlyName()},
		"device_id":    {s.device},
	}
	s.authenticate(form)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, loungeURL+"/pairing/register_pairing_code",
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	attachAuth(ctx, req)
	_, err := request(loungeClient, req)
	return err
}

func do(req *http.Request) ([]byte, error) {
	return request(hc, req)
}

func request(client *http.Client, req *http.Request) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, statusErr(resp.StatusCode, b)
	}
	return b, nil
}

// Keep only a status and a known category, never a response body or a URL.
type httpFailure struct {
	code           int
	screenRejected bool
}

func (e *httpFailure) Error() string {
	if e.screenRejected {
		return "http 403: screen credentials rejected"
	}
	return fmt.Sprintf("http %d", e.code)
}

func (e *httpFailure) Unwrap() error {
	switch e.code {
	case http.StatusBadRequest, http.StatusGone, http.StatusNotFound:
		return errGone
	case http.StatusUnauthorized:
		return errToken
	}
	return nil
}

func statusErr(code int, body []byte) error {
	return &httpFailure{code, code == http.StatusForbidden && bytes.Contains(body, []byte("Invalid or missing screen id secret"))}
}

// Launches can wake a long network backoff, but never speed up a refusal or rate limit.
func (f *Feature) waitForRetry(ctx context.Context, wait time.Duration, err error) bool {
	var status *httpFailure
	if errors.As(err, &status) && (status.code == 401 || status.code == 403 || status.code == 429) {
		return after(ctx, wait)
	}
	minimum := min(2*time.Second, wait)
	if !after(ctx, minimum) {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-f.retry:
	case <-time.After(wait - minimum):
	}
	return ctx.Err() == nil
}

func (s *session) authenticate(v url.Values) {
	v.Set("screenIdSecret", s.secret)
	v.Set("enforce_screen_id_secret_validation", "true")
}

// params are the query every bind request carries, and what its kind adds.
func (s *session) params(kind string) url.Values {
	v := url.Values{
		"device":           {"LOUNGE_SCREEN"},
		"id":               {s.device},
		"obfuscatedGaiaId": {s.gaia},
		"name":             {friendlyName()},
		"app":              {"lb-v4"},
		"theme":            {"cl"},
		"capabilities":     {"dsp,dpa,mic,ntb,ipv,ads,asw,apw,pas,dcn,dcp,drq,sads,que,mus"},
		"cst":              {"m"},
		"mdxVersion":       {"3"},
		"loungeIdToken":    {s.token},
		"VER":              {"8"},
		"v":                {"2"},
		"zx":               {strconv.FormatUint(rand.Uint64(), 36)},
		"t":                {"1"},
	}
	s.authenticate(v)
	info, _ := json.Marshal(map[string]any{
		"brand": "TECHO5", "model": "Echo", "year": 0, "os": "Linux", "osVersion": "", "chipset": "",
		"clientName": "TVHTML5", "dialAdditionalDataSupportLevel": "full",
		"mdxDialServerType": "MDX_DIAL_SERVER_TYPE_SYSTEM",
	})
	switch kind {
	case "bind":
		v.Set("deviceInfo", string(info))
		v.Set("RID", strconv.Itoa(s.rid))
		v.Set("CVER", "1")
		s.rid++
	case "send":
		v.Set("deviceInfo", string(info))
		v.Set("SID", s.sid)
		v.Set("gsessionid", s.gsid)
		v.Set("RID", strconv.Itoa(s.rid))
		v.Set("AID", strconv.Itoa(s.aid))
		s.rid++
	case "poll":
		v.Set("RID", "rpc")
		v.Set("SID", s.sid)
		v.Set("gsessionid", s.gsid)
		v.Set("CI", "0")
		v.Set("AID", strconv.Itoa(s.aid))
		v.Set("TYPE", "xmlhttp")
	}
	return v
}

// bind opens the session: YouTube answers with its ids (c, S) and whatever is waiting.
func (s *session) bind(ctx context.Context) error {
	s.mu.Lock()
	q := s.params("bind").Encode()
	s.mu.Unlock()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, loungeURL+"/bc/bind?"+q, strings.NewReader("count=0"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	attachAuth(ctx, req)
	b, err := request(loungeClient, req)
	if err != nil {
		return err
	}
	msgs, err := parse(bytes.NewReader(b))
	if err != nil && len(msgs) == 0 {
		return err
	}
	s.take(msgs)
	s.bindMsgs = msgs
	if s.sid == "" || s.gsid == "" {
		return errors.New("no session ids in the answer")
	}
	slog.Info("ytcast: lounge session open", "signedIn", s.signedIn, "hasGaia", s.gaia != "")
	return nil
}

// run reads the session's long polls until it ends, handling each message, sends what the Show has to
// say one message batch at a time (sender), and registers the pairing codes the phones bring meanwhile.
func (s *session) run(ctx context.Context) error {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.ctx = rctx
	s.stop = cancel
	s.out = make(chan []outgoing, 32)
	s.f.mu.Lock()
	if s.f.authGen != s.authGen {
		s.f.mu.Unlock()
		return errGone
	}
	s.f.sess = s
	clearLaunches(s.f.retry)
	s.f.mu.Unlock()
	defer func() {
		s.f.mu.Lock()
		if s.f.sess == s {
			s.f.sess = nil
		}
		s.f.mu.Unlock()
	}()
	go s.sender(rctx)
	go s.f.keepTelling(rctx)
	// Dispatch any initial messages that arrived in the bind response (such as loungeStatus,
	// getNowPlaying, getDiscoveryDeviceId) now that s.out and f.sess are active.
	for _, m := range s.bindMsgs {
		s.handle(m)
	}
	s.bindMsgs = nil
	go func() {
		for {
			select {
			case <-rctx.Done():
				return
			case code := <-s.f.launched:
				if err := s.register(rctx, code); err != nil {
					slog.Warn("ytcast: registering a phone's pairing code failed", "reason", failure(err))
				} else {
					slog.Info("ytcast: a phone's pairing code registered")
				}
			}
		}
	}()
	for rctx.Err() == nil {
		began := time.Now()
		n, err := s.poll(rctx)
		if err != nil {
			return err
		}
		// A poll answered at once with nothing in it is not asked again at once.
		if n == 0 && time.Since(began) < time.Second && !after(rctx, time.Second) {
			break
		}
	}
	return rctx.Err()
}

// quiet is how long a poll may bring nothing before its connection is taken for dead: YouTube sends a
// noop about every 30 s, and a connection that dropped without a word (Wi-Fi gone a moment) would
// otherwise be noticed only by the kernel's keepalive, minutes later.
const quiet = 90 * time.Second

// poll is one long poll: each message is handled as it arrives. It says how many came.
func (s *session) poll(ctx context.Context) (int, error) {
	s.mu.Lock()
	q := s.params("poll").Encode()
	s.mu.Unlock()
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(quiet, cancel)
	defer idle.Stop()
	req, _ := http.NewRequestWithContext(pctx, http.MethodGet, loungeURL+"/bc/bind?"+q, nil)
	attachAuth(ctx, req)
	resp, err := pollClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, statusErr(resp.StatusCode, nil)
	}
	n := 0
	err = each(resp.Body, func(m message) {
		if !s.received {
			s.received = true
			slog.Info("ytcast: lounge poll active")
		}
		idle.Reset(quiet)
		n++
		s.take([]message{m})
		s.handle(m)
	})
	if err != nil && pctx.Err() != nil && ctx.Err() == nil {
		return n, errors.New("ytcast: the lounge went quiet")
	}
	return n, err
}

// take keeps what the session numbers by from YouTube's messages: its ids, and the last one seen.
func (s *session) take(msgs []message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range msgs {
		s.aid = max(s.aid, m.aid)
		switch m.name {
		case "c":
			if len(m.args) > 0 {
				_ = json.Unmarshal(m.args[0], &s.sid)
			}
		case "S":
			if len(m.args) > 0 {
				_ = json.Unmarshal(m.args[0], &s.gsid)
			}
		}
	}
}

// queue hands messages to the session's sender, without waiting: what the Show says is said again
// soon (keepTelling, a phone asking), so a batch that finds the queue full is dropped.
func (s *session) queue(out ...outgoing) {
	select {
	case s.out <- out:
	default:
		slog.Debug("ytcast: telling the phones fell behind, a message dropped")
	}
}

// sender posts the queued batches one after another: the session numbers what it sends (ofs), and
// YouTube takes them in that order, one request at a time.
func (s *session) sender(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case out := <-s.out:
			if err := s.send(ctx, out...); err != nil && ctx.Err() == nil {
				slog.Warn("ytcast: telling the phones failed", "reason", failure(err))
			}
		}
	}
}

// send posts messages to the phones: each a name and its fields. They are counted as sent (ofs) only
// once YouTube took them, so one lost on the way leaves no gap in the numbering.
func (s *session) send(ctx context.Context, out ...outgoing) error {
	s.mu.Lock()
	q := s.params("send").Encode()
	form := url.Values{"count": {strconv.Itoa(len(out))}, "ofs": {strconv.Itoa(s.ofs)}}
	for i, o := range out {
		p := "req" + strconv.Itoa(i) + "_"
		form.Set(p+"_sc", o.name)
		for k, v := range o.fields {
			form.Set(p+k, v)
		}
	}
	s.mu.Unlock()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, loungeURL+"/bc/bind?"+q, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	attachAuth(ctx, req)
	if _, err := request(loungeClient, req); err != nil {
		return err
	}
	s.mu.Lock()
	s.ofs += len(out)
	s.mu.Unlock()
	return nil
}

// outgoing is a message to the phones.
type outgoing struct {
	name   string
	fields map[string]string
}

// handle answers what a phone sent: a phone connecting is told what plays, where the queue is and the
// volume, which is what brings its controls up; the last phone leaving stops the video, when the
// switch for that is on (phones); the rest is playback (play.go).
func (s *session) handle(m message) {
	s.f.pb.mu.Lock()
	defer s.f.pb.mu.Unlock()
	switch m.name {
	case "noop", "c", "S":
		return
	case "loungeStatus":
		fl := m.fields()
		n, matchStatuses, uiFlag := inspectLoungeDevices(fl["devices"])
		if uiFlag == "" {
			uiFlag = sanitizeConnUI(fl["connectionEventDetails"])
		}
		was := s.f.pb.phones
		keys := sortedKeys(fl)
		sig := loungeStatusSig{seen: true, phones: n, match: matchStatuses, ui: uiFlag, keys: keys}
		if sig != s.f.pb.lastLoungeStatus || (n > 0 && n != was) {
			s.f.pb.lastLoungeStatus = sig
			slog.Info("ytcast: lounge", "message", m.name, "phones", n, "match", matchStatuses, "ui", uiFlag, "keys", keys)
		} else {
			slog.Debug("ytcast: lounge", "message", m.name, "phones", n, "match", matchStatuses, "ui", uiFlag, "keys", keys)
		}
		s.f.phones(n)
		if n > 0 && n != was {
			out := []outgoing{
				s.f.autoplayMessage(),
				s.f.playlistModeMessage(),
				s.f.navMessage(),
				s.f.nowPlayingNow(),
				volumeMessage(),
			}
			if st, ok := s.f.ours(); ok {
				out = append(out, s.f.stateMsg(phaseState(st.Phase), st.Pos, st.Dur))
			}
			s.f.tell(out...)
		}
	case "remoteConnected":
		fl := m.fields()
		slog.Info("ytcast: lounge", "message", m.name, "keys", sortedKeys(fl))
		// loungeStatus arrives right before remoteConnected with the updated phone count and
		// already sends the connect state; only send here if loungeStatus hasn't seen a phone yet.
		if s.f.pb.phones <= 0 {
			s.f.tell(s.f.autoplayMessage(), s.f.playlistModeMessage(), s.f.navMessage(), s.f.nowPlayingNow(), volumeMessage())
		}
	case "remoteDisconnected":
		fl := m.fields()
		uiFlag := sanitizeUIValue(fl["ui"])
		if uiFlag == "" {
			uiFlag = sanitizeConnUI(fl["connectionEventDetails"])
		}
		slog.Info("ytcast: lounge", "message", m.name, "ui", uiFlag, "keys", sortedKeys(fl))
	case "getDiscoveryDeviceId":
		slog.Info("ytcast: lounge", "message", m.name)
		if s.device != "" {
			s.f.tell(outgoing{"setDiscoveryDeviceId", map[string]string{"discoveryDeviceId": s.device}})
		}
	default:
		slog.Debug("ytcast: lounge message", "message", m.name, "keys", sortedKeys(m.fields()))
		s.f.command(m)
	}
}

func sortedKeys(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

func sanitizeMatchStatus(v string) string {
	switch v {
	case "":
		return ""
	case "IS_RECEIVER", "MATCHES_RECEIVER", "DOES_NOT_MATCH_RECEIVER", "UNKNOWN", "INCOGNITO":
		return v
	default:
		return "other"
	}
}

func sanitizeUIValue(v string) string {
	switch v {
	case "":
		return ""
	case "true", "false":
		return v
	default:
		return "other"
	}
}

func sanitizeConnUI(raw string) string {
	if raw == "" {
		return ""
	}
	var d struct {
		UI any `json:"ui"`
	}
	if json.Unmarshal([]byte(raw), &d) != nil || d.UI == nil {
		return ""
	}
	switch v := d.UI.(type) {
	case bool:
		return strconv.FormatBool(v)
	case string:
		if v == "true" || v == "false" {
			return v
		}
		return "other"
	default:
		return "other"
	}
}

func decodeJSONStringOrObject(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	if raw[0] == '{' {
		return string(raw)
	}
	return ""
}

// inspectLoungeDevices counts remote controls and extracts privacy-safe diagnostic flags
// (receiverIdentityMatchStatus and connectionEventDetails.ui) without ever logging names or IDs.
func inspectLoungeDevices(devices string) (remoteCount int, matchStatuses string, uiFlag string) {
	var list []struct {
		Type        string          `json:"type"`
		DeviceInfo  json.RawMessage `json:"deviceInfo"`
		MatchStatus json.RawMessage `json:"receiverIdentityMatchStatus"`
		ConnDetails json.RawMessage `json:"connectionEventDetails"`
	}
	if json.Unmarshal([]byte(devices), &list) != nil {
		return -1, "", ""
	}
	var matches []string
	for _, d := range list {
		if d.Type == "REMOTE_CONTROL" {
			remoteCount++
		}
		var matchStr string
		_ = json.Unmarshal(d.MatchStatus, &matchStr)
		if s := sanitizeMatchStatus(matchStr); s != "" {
			matches = append(matches, s)
		} else if infoRaw := decodeJSONStringOrObject(d.DeviceInfo); infoRaw != "" {
			var info struct {
				MatchStatus string `json:"receiverIdentityMatchStatus"`
			}
			if json.Unmarshal([]byte(infoRaw), &info) == nil {
				if s := sanitizeMatchStatus(info.MatchStatus); s != "" {
					matches = append(matches, s)
				}
			}
		}
		if uiFlag == "" {
			uiFlag = sanitizeConnUI(decodeJSONStringOrObject(d.ConnDetails))
		}
	}
	return remoteCount, strings.Join(matches, ","), uiFlag
}

// remotes is how many phones a loungeStatus lists: its devices, a JSON list in a string, those that are
// remote controls (the screen is listed too). -1 when the list could not be read.
func remotes(devices string) int {
	n, _, _ := inspectLoungeDevices(devices)
	return n
}
