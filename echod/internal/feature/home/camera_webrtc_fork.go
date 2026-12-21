//go:build !dot && !panel

package home

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"image"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/interceptor/pkg/report"
	"github.com/pion/logging"
	"github.com/pion/opus"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/zaf/g711"

	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
	"github.com/HuskerMinion/techo5/echod/internal/lib/netguard"
)

const (
	// webrtcStart is the single end-to-end startup budget from opening WebRTC signaling through
	// the first decoded video frame before automatically falling back to HLS.
	webrtcStart = 6 * time.Second
	// webrtcFailedFor cools down a camera whose WebRTC attempt failed without tainting HLS cooldown.
	webrtcFailedFor = 5 * time.Minute
	// webrtcAudioWait bounds waiting for a committed WebRTC audio hub before camera_sound falls back.
	// Note that audioSlot.fail() wakes waitHub immediately on any WebRTC failure or audio-less answer,
	// so this ceiling only applies while WebRTC video is actively connecting/retrying over ICE-TCP.
	webrtcAudioWait = 10 * time.Second
	// webrtcDecodeStart is the minimum budget granted to ffmpeg after a valid H.264 IDR has already
	// arrived on WebRTC, so 4-thread 2K/4K decoding is never cut off mid-Frame-#1.
	webrtcDecodeStart = 4 * time.Second
	// webrtcAUQueueCap bounds completed Annex-B access units buffered ahead of the MPEG-TS writer.
	webrtcAUQueueCap       = 24
	webrtcStartupAUCap     = 60
	webrtcAUByteCap        = 10 << 20
	webrtcCandBufCap       = 32
	webrtcCandByteCap      = 32 << 10
	webrtcCandMaxMetaBytes = 256
	webrtcHostGatherWait   = 50 * time.Millisecond
	webrtcInitialPLI       = 700 * time.Millisecond
	webrtcLossPLIGap       = time.Second
	webrtcAudioCommitLag   = 1500 * time.Millisecond
	webrtcAudioStall       = 8 * time.Second
	webrtcAudioRingSz      = 61440 // ~320 ms at 48 kHz stereo 16-bit LE (multiple of 4 bytes)
	webrtcUDPLossWait      = 900 * time.Millisecond
	webrtcUDPLossMinGaps   = 3
	webrtcTCPRetryBudget   = 6 * time.Second
	webrtcPreferTCPFor     = 30 * time.Minute
)

// webrtcFailedStreams tracks per-entity WebRTC cooldowns independently of HLS failedStreams.
var webrtcFailedStreams = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

// webrtcTCPPreferred remembers entities whose high-bitrate UDP IDR bursts suffered unrecovered
// Wi-Fi AP/link drops while the remote WebRTC gateway advertised passive ICE-TCP, so subsequent
// opens connect directly via ICE-TCP without waiting through UDP loss first.
var webrtcTCPPreferred = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

func webrtcMarkPreferTCP(entity string) {
	webrtcTCPPreferred.Lock()
	webrtcTCPPreferred.at[entity] = time.Now()
	webrtcTCPPreferred.Unlock()
}

func webrtcClearPreferTCP(entity string) {
	webrtcTCPPreferred.Lock()
	delete(webrtcTCPPreferred.at, entity)
	webrtcTCPPreferred.Unlock()
}

func webrtcPrefersTCP(entity string) bool {
	webrtcTCPPreferred.Lock()
	defer webrtcTCPPreferred.Unlock()
	at, ok := webrtcTCPPreferred.at[entity]
	return ok && time.Since(at) < webrtcPreferTCPFor
}

func webrtcFailed(ctx context.Context, entity string) {
	if ctx.Err() != nil {
		return
	}
	webrtcFailedStreams.Lock()
	webrtcFailedStreams.at[entity] = time.Now()
	webrtcFailedStreams.Unlock()
}

func webrtcFailedLately(entity string) bool {
	webrtcFailedStreams.Lock()
	defer webrtcFailedStreams.Unlock()
	at, ok := webrtcFailedStreams.at[entity]
	return ok && time.Since(at) < webrtcFailedFor
}

// webrtcSupported reports whether this build includes native Home Assistant WebRTC camera support.
const webrtcSupported = true

// openCameraWebRTC is the signaling opener hook (variable for deterministic unit tests).
var openCameraWebRTC = func(ctx context.Context, entity string) (webrtcSignaler, hass.WebRTCClientConfig, error) {
	return hass.Get().OpenCameraWebRTC(ctx, entity)
}

type webrtcSignaler interface {
	SendOffer(ctx context.Context, offerSDP string) error
	SendCandidate(ctx context.Context, sessionID string, cand hass.WebRTCCandidateInit) error
	Events() <-chan hass.WebRTCEvent
	Close()
}

// sanitizeWebRTCReason maps errors to a fixed allowlist of controlled categories/codes so
// arbitrary server-controlled text, tokens, SDP, or ICE details can never reach daemon logs.
func sanitizeWebRTCReason(err error) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ce *hass.CommandError
	if errors.As(err, &ce) {
		return "ha:" + allowlistedWebRTCCode(ce.Code)
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.EINVAL:
			return "errno:einval"
		case syscall.EPERM:
			return "errno:eperm"
		case syscall.EACCES:
			return "errno:eacces"
		case syscall.ENOENT:
			return "errno:enoent"
		case syscall.ENOSYS:
			return "errno:enosys"
		default:
			return "errno:other"
		}
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no access configured"):
		return "no_ha_access"
	case msg == "webrtc: create_offer":
		return "create_offer"
	case msg == "webrtc: local_sdp":
		return "local_sdp"
	default:
		return "unavailable"
	}
}

func allowlistedWebRTCCode(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "unknown_command", "not_found", "not_supported", "webrtc_not_supported",
		"start_stream_failed", "webrtc_offer_rejected", "sdp_too_large", "timeout",
		"stream_ended", "unauthorized", "invalid_format", "home_assistant_error", "failed":
		return strings.ToLower(strings.TrimSpace(code))
	default:
		return "remote_error"
	}
}

func webrtcCandSize(cand string, mid, ufrag *string) (int, bool) {
	if cand == "" || len(cand) > 2048 {
		return 0, false
	}
	total := len(cand) + 64
	if mid != nil {
		if len(*mid) > webrtcCandMaxMetaBytes {
			return 0, false
		}
		total += len(*mid)
	}
	if ufrag != nil {
		if len(*ufrag) > webrtcCandMaxMetaBytes {
			return 0, false
		}
		total += len(*ufrag)
	}
	return total, true
}

// ---- Silent Pion logger (prevents ICE/DTLS/SDP/IP leaks into daemon logs) ----

type noopPionLogger struct{}

func (noopPionLogger) Trace(string)          {}
func (noopPionLogger) Tracef(string, ...any) {}
func (noopPionLogger) Debug(string)          {}
func (noopPionLogger) Debugf(string, ...any) {}
func (noopPionLogger) Info(string)           {}
func (noopPionLogger) Infof(string, ...any)  {}
func (noopPionLogger) Warn(string)           {}
func (noopPionLogger) Warnf(string, ...any)  {}
func (noopPionLogger) Error(string)          {}
func (noopPionLogger) Errorf(string, ...any) {}

type noopPionLoggerFactory struct{}

func (noopPionLoggerFactory) NewLogger(string) logging.LeveledLogger { return noopPionLogger{} }

// ---- LAN-first ICE server filtering (blocks unconfigured public STUN/TURN outbound traffic) ----

func filterLANICEServers(in []hass.WebRTCICEServer) []webrtc.ICEServer {
	var out []webrtc.ICEServer
	for _, srv := range in {
		var keep []string
		for _, raw := range srv.URLs {
			if isAllowedLANICEURL(raw) {
				keep = append(keep, raw)
			}
		}
		if len(keep) == 0 {
			continue
		}
		out = append(out, webrtc.ICEServer{
			URLs:           keep,
			Username:       srv.Username,
			Credential:     srv.Credential,
			CredentialType: webrtc.ICECredentialTypePassword,
		})
	}
	return out
}

// isAllowedLANICEURL permits only STUN/TURN URLs pointing directly at a private LAN IP that is
// allowed by netguard (rejecting public third-party STUN/TURN servers and device-local addresses).
func isAllowedLANICEURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	var rest string
	switch {
	case strings.HasPrefix(lower, "stun:"):
		rest = s[5:]
	case strings.HasPrefix(lower, "stuns:"):
		rest = s[6:]
	case strings.HasPrefix(lower, "turn:"):
		rest = s[5:]
	case strings.HasPrefix(lower, "turns:"):
		rest = s[6:]
	default:
		return false
	}
	rest = strings.TrimPrefix(rest, "//")
	if i := strings.IndexAny(rest, "?/"); i >= 0 {
		rest = rest[:i]
	}
	host := rest
	if h, _, err := net.SplitHostPort(rest); err == nil {
		host = h
	} else if u, err := url.Parse("stun://" + rest); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	if ip == nil || netguard.Refused(ip) {
		return false
	}
	return ip.IsPrivate()
}

// ---- Bounded live-edge PCM audio hub (independently closable per-request readers) ----

type webrtcAudioSlot struct {
	entity string
	gen    uint64

	mu     sync.Mutex
	hub    *webrtcAudioHub
	failed bool
	done   chan struct{}

	// Guarded strictly by Feature.mu to synchronize audio acceptance, hub/session loss, and
	// exactly-once fallback recovery without any race window between OpenReader and Answer.
	token     media.OverToken
	lost      bool
	recovered bool
}

func newWebRTCAudioSlot(entity string, gen uint64) *webrtcAudioSlot {
	return &webrtcAudioSlot{
		entity: entity,
		gen:    gen,
		done:   make(chan struct{}),
	}
}

func (s *webrtcAudioSlot) setHub(h *webrtcAudioHub) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.hub == nil && !s.failed {
		s.hub = h
		close(s.done)
	}
	s.mu.Unlock()
}

func (s *webrtcAudioSlot) fail() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.hub == nil && !s.failed {
		s.failed = true
		close(s.done)
	}
	s.mu.Unlock()
}

func (s *webrtcAudioSlot) waitHub(ctx context.Context, wait time.Duration) *webrtcAudioHub {
	if s == nil {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-s.done:
		s.mu.Lock()
		h := s.hub
		s.mu.Unlock()
		return h
	case <-t.C:
		return nil
	case <-ctx.Done():
		return nil
	}
}

// webrtcAudioHub continuously drains decoded 48 kHz stereo s16le PCM into a bounded live-edge ring
// buffer and fans it out to any active *webrtcAudioReader (at most one speaker consumer at a time,
// though multiple sequential mute/unmute/OverTaken readers attach cleanly at the live edge).
type webrtcAudioHub struct {
	mu      sync.Mutex
	ring    []byte
	writeAt int64 // monotonically increasing total bytes written
	closed  bool
	notify  chan struct{}
}

func newWebRTCAudioHub() *webrtcAudioHub {
	return &webrtcAudioHub{
		ring:   make([]byte, webrtcAudioRingSz),
		notify: make(chan struct{}),
	}
}

func (h *webrtcAudioHub) WritePCM(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	// Keep 4-byte frame alignment (48 kHz stereo 16-bit LE).
	n := len(pcm) &^ 3
	if n == 0 {
		return
	}
	pcm = pcm[:n]
	if n > len(h.ring) {
		pcm = pcm[n-len(h.ring):]
		n = len(pcm)
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	pos := int(h.writeAt % int64(len(h.ring)))
	first := min(n, len(h.ring)-pos)
	copy(h.ring[pos:pos+first], pcm[:first])
	if first < n {
		copy(h.ring[0:n-first], pcm[first:])
	}
	h.writeAt += int64(n)
	close(h.notify)
	h.notify = make(chan struct{})
	h.mu.Unlock()
}

func (h *webrtcAudioHub) Close() {
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		close(h.notify)
	}
	h.mu.Unlock()
}

func (h *webrtcAudioHub) OpenReader() *webrtcAudioReader {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	// Start near the live edge (keep up to 40 ms of already-buffered audio if present so the first
	// Read returns immediately without introducing stale backlog).
	const liveLead = 7680 // 40 ms @ 48 kHz stereo s16le (multiple of 4)
	start := h.writeAt
	if start > liveLead {
		start -= liveLead
	} else {
		start = 0
	}
	h.mu.Unlock()
	return &webrtcAudioReader{hub: h, readAt: start}
}

// webrtcAudioReader is an independently closable, deadline-capable PCM stream reader for
// camera_sound.go. Closing it detaches only this reader and never disrupts the PeerConnection.
type webrtcAudioReader struct {
	hub *webrtcAudioHub

	mu       sync.Mutex
	readAt   int64
	deadline time.Time
	closed   bool
	unblock  chan struct{}
}

func (r *webrtcAudioReader) SetReadDeadline(t time.Time) error {
	r.mu.Lock()
	r.deadline = t
	if r.unblock != nil {
		close(r.unblock)
		r.unblock = nil
	}
	r.mu.Unlock()
	return nil
}

func (r *webrtcAudioReader) Close() error {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		if r.unblock != nil {
			close(r.unblock)
			r.unblock = nil
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *webrtcAudioReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		// Capture deadline, read position, and wake channel atomically under r.mu so a concurrent
		// SetReadDeadline or Close can never slip between reading the deadline and blocking.
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return 0, io.EOF
		}
		dl := r.deadline
		pos := r.readAt
		if r.unblock == nil {
			r.unblock = make(chan struct{})
		}
		ub := r.unblock
		r.mu.Unlock()

		r.hub.mu.Lock()
		avail := r.hub.writeAt - pos
		if avail > int64(len(r.hub.ring)) {
			// Consumer fell behind (muted / preempted): jump straight to live edge.
			pos = r.hub.writeAt - int64(len(r.hub.ring))
			pos &^= 3
			avail = r.hub.writeAt - pos
		}
		if avail > 0 {
			want := min(int64(len(p)&^3), avail)
			if want == 0 {
				want = min(int64(len(p)), avail)
			}
			off := int(pos % int64(len(r.hub.ring)))
			first := min(int(want), len(r.hub.ring)-off)
			copy(p[:first], r.hub.ring[off:off+first])
			if first < int(want) {
				copy(p[first:int(want)], r.hub.ring[0:int(want)-first])
			}
			r.hub.mu.Unlock()

			r.mu.Lock()
			r.readAt = pos + want
			r.mu.Unlock()
			return int(want), nil
		}
		if r.hub.closed {
			r.hub.mu.Unlock()
			return 0, io.EOF
		}
		notify := r.hub.notify
		r.hub.mu.Unlock()

		var timer *time.Timer
		var timeoutCh <-chan time.Time
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(rem)
			timeoutCh = timer.C
		}
		select {
		case <-notify:
			if timer != nil {
				timer.Stop()
			}
		case <-ub:
			if timer != nil {
				timer.Stop()
			}
		case <-timeoutCh:
			return 0, os.ErrDeadlineExceeded
		}
	}
}

// g711To48kStereo upsamples 8 kHz mono 16-bit LE PCM (from g711.DecodeUlaw/DecodeAlaw) by 6x
// using linear interpolation into 48 kHz stereo 16-bit LE PCM.
func g711To48kStereo(mono16 []byte, prev *int16, dst []byte) []byte {
	nSamples := len(mono16) / 2
	need := nSamples * 6 * 4
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	p := int32(*prev)
	out := 0
	for i := 0; i < nSamples; i++ {
		s := int32(int16(binary.LittleEndian.Uint16(mono16[i*2 : i*2+2])))
		diff := s - p
		for k := int32(1); k <= 6; k++ {
			v := uint16(int16(p + (diff*k)/6))
			dst[out] = byte(v)
			dst[out+1] = byte(v >> 8)
			dst[out+2] = byte(v)
			dst[out+3] = byte(v >> 8)
			out += 4
		}
		p = s
	}
	*prev = int16(p)
	return dst
}

// ---- WebRTC Camera Session ----

type webrtcCameraSession struct {
	entity    string
	wantAudio bool
	preferTCP bool
	ctx       context.Context
	cancel    context.CancelFunc

	sig webrtcSignaler
	pc  *webrtc.PeerConnection

	// Video handoff & bounded steady-state queue. Before startTSWriter attaches, startupAUs keeps
	// the freshest IDR and subsequent P-frames within webrtcAUByteCap so shape discovery never
	// overflows a tiny playback queue or stalls recovery.
	bufMu         sync.Mutex
	writerStarted bool
	startupAUs    []h264AccessUnit
	startupBytes  int64
	auCh          chan h264AccessUnit
	bytes         atomic.Int64

	// Audio commitment is synchronized with the first decoded video frame so early WebRTC audio is
	// never accepted for a session whose video fails and falls back to HLS.
	audioSlot      *webrtcAudioSlot
	audioHub       atomic.Pointer[webrtcAudioHub]
	audioStateMu   sync.Mutex
	audioReady     bool
	audioCommitted bool

	pipeMu     sync.Mutex
	tsPipeW    *os.File
	pipeClosed bool

	gotFirstIDR  atomic.Bool
	needRecovery atomic.Bool
	videoReady   chan struct{}
	videoOnce    sync.Once
	fatalReason  atomic.Value // string (sanitized)

	// Non-sensitive millisecond timing, parsed stream dimensions, and packet/assembler counters.
	tStart         time.Time
	openMS         atomic.Int64
	gatherMS       atomic.Int64
	offerMS        atomic.Int64
	answerMS       atomic.Int64
	iceMS          atomic.Int64
	trackMS        atomic.Int64
	idrMS          atomic.Int64
	vidPkts        atomic.Int64
	ansVidOK       atomic.Bool
	nackNegotiated atomic.Bool
	remTCPCands    atomic.Int64
	srcW           atomic.Int32
	srcH           atomic.Int32
	srcBT709       atomic.Bool
	srcFullRange   atomic.Bool
	rxAUs          atomic.Uint64
	auDrops        atomic.Uint64
	statGaps       atomic.Uint64
	statFirstGap   atomic.Uint64
	statFUAborts   atomic.Uint64
	statBadNAL     atomic.Uint64
	statIDRsSeen   atomic.Uint64
	statIDRNoParam atomic.Uint64
	statAUTooBig   atomic.Uint64
	statMaxPending atomic.Uint64

	pliMu   sync.Mutex
	lastPLI time.Time
	vidSSRC atomic.Uint32

	// Lifecycle mutex prevents asynchronous Pion callbacks (OnTrack / OnConnectionStateChange /
	// OnICECandidate) from calling wg.Add(1) concurrently with wg.Wait() during Close().
	lifeMu    sync.Mutex
	closing   bool
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// goRun spawns a session-owned goroutine if Close() has not started, returning false once closing.
func (s *webrtcCameraSession) goRun(fn func()) bool {
	s.lifeMu.Lock()
	if s.closing {
		s.lifeMu.Unlock()
		return false
	}
	s.wg.Add(1)
	s.lifeMu.Unlock()
	go func() {
		defer s.wg.Done()
		fn()
	}()
	return true
}

func newWebRTCMediaEngine(wantAudio bool) (*webrtc.MediaEngine, error) {
	m := &webrtc.MediaEngine{}
	rtcpFB := []webrtc.RTCPFeedback{
		{Type: "nack"},
		{Type: "nack", Parameter: "pli"},
	}
	h264Fmtps := []string{
		"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
		"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f",
		"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f",
		"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f",
		"level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42e01f",
	}
	for i, fmtp := range h264Fmtps {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:     webrtc.MimeTypeH264,
				ClockRate:    90000,
				SDPFmtpLine:  fmtp,
				RTCPFeedback: rtcpFB,
			},
			PayloadType: webrtc.PayloadType(96 + i*2),
		}, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, err
		}
	}
	if wantAudio {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeOpus,
				ClockRate:   48000,
				Channels:    2,
				SDPFmtpLine: "minptime=10;useinbandfec=1",
			},
			PayloadType: 111,
		}, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, err
		}
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:  webrtc.MimeTypePCMU,
				ClockRate: 8000,
				Channels:  1,
			},
			PayloadType: 0,
		}, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, err
		}
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:  webrtc.MimeTypePCMA,
				ClockRate: 8000,
				Channels:  1,
			},
			PayloadType: 8,
		}, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, err
		}
	}
	return m, nil
}

var (
	webrtcCertOnce sync.Once
	webrtcCerts    []webrtc.Certificate
)

// sharedWebRTCCerts pre-generates one reusable ECDSA P-256 DTLS certificate per process so
// ARMv7 devices avoid regenerating keys/X.509 certs on every camera view.
func sharedWebRTCCerts() []webrtc.Certificate {
	webrtcCertOnce.Do(func() {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return
		}
		cert, err := webrtc.GenerateCertificate(key)
		if err != nil {
			return
		}
		webrtcCerts = []webrtc.Certificate{*cert}
	})
	return webrtcCerts
}

func haUsesIPv4Literal() bool {
	addr := strings.TrimSpace(hass.Get().Address())
	if addr == "" {
		return false
	}
	u, err := url.Parse(addr)
	if err != nil || u.Hostname() == "" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.To4() != nil
}

func newHardenedWebRTCAPI(me *webrtc.MediaEngine) (*webrtc.API, error) {
	return newHardenedWebRTCAPIWithMode(me, false)
}

func newHardenedWebRTCAPIWithMode(me *webrtc.MediaEngine, preferTCP bool) (*webrtc.API, error) {
	lf := noopPionLoggerFactory{}
	ir := &interceptor.Registry{}
	if err := webrtc.ConfigureNackWithOptions(
		me, ir,
		[]nack.GeneratorOption{
			nack.WithGeneratorLoggerFactory(lf),
			nack.GeneratorInterval(15 * time.Millisecond),
			nack.GeneratorSize(1024),
			// Generate RTCP NACKs on H.264 video even if the remote RTSP-to-WebRTC gateway omits
			// a=rtcp-fb:<pt> nack from its SDP answer (harmless if ignored, recovers loss if honored).
			nack.GeneratorStreamsFilter(func(info *interceptor.StreamInfo) bool {
				return strings.EqualFold(info.MimeType, webrtc.MimeTypeH264)
			}),
		},
		nack.WithResponderLoggerFactory(lf),
	); err != nil {
		return nil, err
	}
	if err := webrtc.ConfigureRTCPReportsWithOptions(
		ir,
		[]report.ReceiverOption{report.WithReceiverLoggerFactory(lf)},
		report.WithSenderLoggerFactory(lf),
	); err != nil {
		return nil, err
	}

	se := webrtc.SettingEngine{}
	se.LoggerFactory = lf
	if netWrap, err := newUDPRecvBufNet(webrtcUDPRecvBuf); err == nil {
		se.SetNet(netWrap)
	}
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetRemoteIPFilter(func(ip net.IP) bool { return !netguard.Refused(ip) })
	switch {
	case preferTCP && haUsesIPv4Literal():
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4})
	case preferTCP:
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4, webrtc.NetworkTypeTCP6})
	case haUsesIPv4Literal():
		// When Home Assistant is configured on an IPv4 LAN literal, avoid binding and checking
		// multiple IPv6 ULA host interfaces during ICE startup.
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	}
	// Allow legacy RTSP-to-WebRTC answers (e.g. go2rtc) that omit a=ssrc declarations to bind
	// incoming RTP streams unambiguously by our disjoint video/audio payload types.
	se.SetHandleUndeclaredSSRCWithoutAnswer(true)

	return webrtc.NewAPI(
		webrtc.WithMediaEngine(me),
		webrtc.WithInterceptorRegistry(ir),
		webrtc.WithSettingEngine(se),
	), nil
}

// startWebRTCCamera opens HA WebRTC signaling within startupDeadline, creates a hardened LAN-first
// Pion PeerConnection, and begins receiving H.264 video (plus optional audio) into bounded queues.
// onAudioLost (optional) fires when an established WebRTC audio track exits so callers can switch
// audio cleanly to fallback even while WebRTC video continues.
func startWebRTCCamera(parentCtx context.Context, entity string, wantAudio bool, audioSlot *webrtcAudioSlot, startupDeadline time.Time, onAudioLost func()) (*webrtcCameraSession, error) {
	return startWebRTCCameraWithMode(parentCtx, entity, wantAudio, audioSlot, startupDeadline, false, onAudioLost)
}

func startWebRTCCameraWithMode(parentCtx context.Context, entity string, wantAudio bool, audioSlot *webrtcAudioSlot, startupDeadline time.Time, preferTCP bool, onAudioLost func()) (*webrtcCameraSession, error) {
	tStart := time.Now()
	if time.Until(startupDeadline) <= 0 {
		if audioSlot != nil {
			audioSlot.fail()
		}
		return nil, context.DeadlineExceeded
	}
	sigCtx, sigCancel := context.WithDeadline(parentCtx, startupDeadline)
	sig, cfg, err := openCameraWebRTC(sigCtx, entity)
	sigCancel()
	if err != nil {
		if audioSlot != nil {
			audioSlot.fail()
		}
		return nil, err
	}
	openMS := time.Since(tStart).Milliseconds()

	me, err := newWebRTCMediaEngine(wantAudio)
	if err != nil {
		sig.Close()
		if audioSlot != nil {
			audioSlot.fail()
		}
		return nil, err
	}
	api, err := newHardenedWebRTCAPIWithMode(me, preferTCP)
	if err != nil {
		sig.Close()
		if audioSlot != nil {
			audioSlot.fail()
		}
		return nil, err
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{
		ICEServers:   filterLANICEServers(cfg.ICEServers),
		Certificates: sharedWebRTCCerts(),
	})
	if err != nil {
		sig.Close()
		if audioSlot != nil {
			audioSlot.fail()
		}
		return nil, err
	}

	if cfg.DataChannel != "" {
		if _, err := pc.CreateDataChannel(cfg.DataChannel, nil); err != nil {
			_ = pc.Close()
			sig.Close()
			if audioSlot != nil {
				audioSlot.fail()
			}
			return nil, err
		}
	}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		_ = pc.Close()
		sig.Close()
		if audioSlot != nil {
			audioSlot.fail()
		}
		return nil, err
	}
	if wantAudio {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			_ = pc.Close()
			sig.Close()
			if audioSlot != nil {
				audioSlot.fail()
			}
			return nil, err
		}
	}

	ctx, cancel := context.WithCancel(parentCtx)
	s := &webrtcCameraSession{
		entity:     entity,
		wantAudio:  wantAudio,
		preferTCP:  preferTCP,
		ctx:        ctx,
		cancel:     cancel,
		sig:        sig,
		pc:         pc,
		auCh:       make(chan h264AccessUnit, webrtcAUQueueCap),
		audioSlot:  audioSlot,
		videoReady: make(chan struct{}),
		tStart:     tStart,
	}
	s.openMS.Store(openMS)
	s.needRecovery.Store(true)

	// Local candidate queue until HA's "session" event supplies session_id.
	var (
		candMu            sync.Mutex
		sessionID         string
		pendingLocal      []hass.WebRTCCandidateInit
		pendingLocalBytes int
		answerSDP         string
		answerSDPMu       sync.Mutex
		videoStarted      atomic.Bool
		audioStarted      atomic.Bool
	)
	sendLocalCand := func(c hass.WebRTCCandidateInit, sz int) {
		candMu.Lock()
		sid := sessionID
		if sid == "" {
			if len(pendingLocal) < webrtcCandBufCap && pendingLocalBytes+sz <= webrtcCandByteCap {
				pendingLocal = append(pendingLocal, c)
				pendingLocalBytes += sz
			}
			candMu.Unlock()
			return
		}
		candMu.Unlock()
		_ = sig.SendCandidate(ctx, sid, c)
	}

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return // skip end-of-candidates nil notification
		}
		init := c.ToJSON()
		if strings.TrimSpace(init.Candidate) == "" {
			return
		}
		sz, ok := webrtcCandSize(init.Candidate, init.SDPMid, init.UsernameFragment)
		if !ok {
			return
		}
		hc := hass.WebRTCCandidateInit{
			Candidate:        init.Candidate,
			SDPMid:           init.SDPMid,
			SDPMLineIndex:    init.SDPMLineIndex,
			UsernameFragment: init.UsernameFragment,
		}
		s.goRun(func() { sendLocalCand(hc, sz) })
	})

	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateConnected:
			s.iceMS.CompareAndSwap(0, time.Since(s.tStart).Milliseconds())
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			s.setFatal("peer_" + strings.ToLower(st.String()))
		}
	})

	pc.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		// Drain receiver RTCP under session ownership so the report interceptor can process
		// incoming Sender Reports.
		if receiver != nil {
			s.goRun(func() {
				for {
					if _, _, err := receiver.ReadRTCP(); err != nil {
						return
					}
				}
			})
		}
		switch track.Kind() {
		case webrtc.RTPCodecTypeVideo:
			if !strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypeH264) {
				s.setFatal("unsupported_video_codec")
				return
			}
			if !videoStarted.CompareAndSwap(false, true) {
				return
			}
			s.trackMS.CompareAndSwap(0, time.Since(s.tStart).Milliseconds())
			for _, fb := range track.Codec().RTCPFeedback {
				if strings.EqualFold(fb.Type, "nack") && fb.Parameter == "" {
					s.nackNegotiated.Store(true)
					break
				}
			}
			ssrc := uint32(track.SSRC())
			s.vidSSRC.Store(ssrc)
			fmtp := track.Codec().SDPFmtpLine
			if !strings.Contains(strings.ToLower(fmtp), "sprop-parameter-sets=") {
				answerSDPMu.Lock()
				sdp := answerSDP
				answerSDPMu.Unlock()
				if sprop := extractH264SpropFromSDP(sdp, uint8(track.PayloadType())); sprop != "" {
					fmtp = sprop
				}
			}
			s.goRun(func() { s.readVideoTrack(track, fmtp) })
			s.goRun(func() { s.recoveryPLILoop(ssrc) })
		case webrtc.RTPCodecTypeAudio:
			if !wantAudio || s.slot() == nil {
				return
			}
			if !audioStarted.CompareAndSwap(false, true) {
				return
			}
			hub := newWebRTCAudioHub()
			s.audioHub.Store(hub)
			if !s.goRun(func() {
				defer func() {
					hub.Close()
					if sl := s.slot(); sl != nil {
						sl.fail()
						if onAudioLost != nil {
							onAudioLost()
						}
					}
				}()
				s.readAudioTrack(track, hub)
			}) {
				hub.Close()
			}
		}
	})

	// Start signaling event consumer BEFORE SendOffer so early events cannot fill the queue ahead
	// of the offer result ACK.
	s.goRun(func() {
		var (
			remoteSet          bool
			pendingRemote      []webrtc.ICECandidateInit
			pendingRemoteBytes int
		)
		applyRemote := func(c webrtc.ICECandidateInit) {
			if strings.TrimSpace(c.Candidate) == "" {
				return
			}
			_ = pc.AddICECandidate(c)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-sig.Events():
				if !ok {
					s.setFatal("signaling_closed")
					return
				}
				switch ev.Type {
				case "session":
					if ev.SessionID == "" {
						continue
					}
					candMu.Lock()
					sessionID = ev.SessionID
					queued := pendingLocal
					pendingLocal = nil
					pendingLocalBytes = 0
					candMu.Unlock()
					for _, c := range queued {
						_ = sig.SendCandidate(ctx, ev.SessionID, c)
					}
				case "answer":
					if ev.Answer == "" {
						s.setFatal("empty_answer")
						return
					}
					s.answerMS.CompareAndSwap(0, time.Since(s.tStart).Milliseconds())
					if n := countPassiveTCPCandidatesInSDP(ev.Answer); n > 0 {
						s.remTCPCands.Add(int64(n))
					}
					answerSDPMu.Lock()
					answerSDP = ev.Answer
					answerSDPMu.Unlock()
					if err := pc.SetRemoteDescription(webrtc.SessionDescription{
						Type: webrtc.SDPTypeAnswer,
						SDP:  ev.Answer,
					}); err != nil {
						s.setFatal("remote_sdp_rejected")
						return
					}
					vidActive := sdpHasActiveRemoteMedia(ev.Answer, "video")
					s.ansVidOK.Store(vidActive)
					if !vidActive {
						// Remote declined H.264 video (for example an H.265-only camera stream):
						// fail fast instead of waiting out the full startup timeout.
						s.setFatal("no_remote_video")
						return
					}
					// If the answer declined audio (no m=audio, port 0, or inactive/recvonly),
					// release camera_sound immediately so it falls back without waiting.
					if wantAudio && !sdpHasActiveRemoteAudio(ev.Answer) {
						if sl := s.slot(); sl != nil {
							sl.fail()
						}
					}
					remoteSet = true
					for _, c := range pendingRemote {
						applyRemote(c)
					}
					pendingRemote = nil
					pendingRemoteBytes = 0
				case "candidate":
					if ev.Candidate == nil || strings.TrimSpace(ev.Candidate.Candidate) == "" {
						continue
					}
					if isPassiveTCPCandidate(ev.Candidate.Candidate) {
						s.remTCPCands.Add(1)
					}
					sz, ok := webrtcCandSize(ev.Candidate.Candidate, ev.Candidate.SDPMid, ev.Candidate.UsernameFragment)
					if !ok {
						continue
					}
					ci := webrtc.ICECandidateInit{
						Candidate:        ev.Candidate.Candidate,
						SDPMid:           ev.Candidate.SDPMid,
						SDPMLineIndex:    ev.Candidate.SDPMLineIndex,
						UsernameFragment: ev.Candidate.UsernameFragment,
					}
					if !remoteSet {
						if len(pendingRemote) < webrtcCandBufCap && pendingRemoteBytes+sz <= webrtcCandByteCap {
							pendingRemote = append(pendingRemote, ci)
							pendingRemoteBytes += sz
						}
					} else {
						applyRemote(ci)
					}
				case "error":
					s.setFatal("remote:" + allowlistedWebRTCCode(ev.Code))
					return
				}
			}
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		s.Close()
		return nil, errors.New("webrtc: create_offer")
	}
	gatherDone := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		s.Close()
		return nil, errors.New("webrtc: local_sdp")
	}
	// Briefly wait (up to 50 ms) for LAN host UDP candidate gathering so local host candidates
	// are embedded directly inside the offer SDP, avoiding an extra trickle round-trip before ICE.
	if remGather := min(webrtcHostGatherWait, time.Until(startupDeadline)); remGather > 0 {
		gt := time.NewTimer(remGather)
		select {
		case <-gatherDone:
			gt.Stop()
		case <-gt.C:
		case <-ctx.Done():
			gt.Stop()
			s.Close()
			return nil, ctx.Err()
		}
	}
	s.gatherMS.Store(time.Since(tStart).Milliseconds())
	offerSDP := offer.SDP
	if ld := pc.LocalDescription(); ld != nil && ld.SDP != "" {
		offerSDP = ld.SDP
	}
	if time.Until(startupDeadline) <= 0 {
		s.Close()
		return nil, context.DeadlineExceeded
	}
	offerCtx, offerCancel := context.WithDeadline(ctx, startupDeadline)
	err = sig.SendOffer(offerCtx, offerSDP)
	offerCancel()
	if err != nil {
		s.Close()
		return nil, err
	}
	s.offerMS.Store(time.Since(tStart).Milliseconds())

	return s, nil
}

func (s *webrtcCameraSession) slot() *webrtcAudioSlot {
	s.audioStateMu.Lock()
	sl := s.audioSlot
	s.audioStateMu.Unlock()
	return sl
}

// detachAudioSlot releases ownership of audioSlot before Close() when retrying WebRTC over
// ICE-TCP so Pass 1 teardown does not prematurely fail the shared camera_sound audio slot.
func (s *webrtcCameraSession) detachAudioSlot() {
	s.audioStateMu.Lock()
	if !s.audioCommitted {
		s.audioSlot = nil
	}
	s.audioStateMu.Unlock()
}

func (s *webrtcCameraSession) setFatal(reason string) {
	s.fatalReason.CompareAndSwap(nil, reason)
	if sl := s.slot(); sl != nil {
		sl.fail()
	}
	s.cancel()
}

func (s *webrtcCameraSession) reason() string {
	if v, ok := s.fatalReason.Load().(string); ok && v != "" {
		return v
	}
	return "ended"
}

// commitAudio publishes the WebRTC audio hub to camera_sound once the first decoded video frame
// succeeds, preventing early WebRTC audio from being accepted for a session that falls back to HLS.
func (s *webrtcCameraSession) commitAudio() {
	if !s.wantAudio {
		return
	}
	s.audioStateMu.Lock()
	sl := s.audioSlot
	if sl == nil || s.audioCommitted {
		s.audioStateMu.Unlock()
		return
	}
	s.audioCommitted = true
	ready := s.audioReady
	s.audioStateMu.Unlock()

	if ready {
		if hub := s.audioHub.Load(); hub != nil {
			sl.setHub(hub)
		}
		return
	}
	// Video is live; if audio has not delivered a decodable packet within webrtcAudioCommitLag,
	// fail the audio slot promptly so camera_sound falls back without hanging.
	s.goRun(func() {
		t := time.NewTimer(webrtcAudioCommitLag)
		defer t.Stop()
		select {
		case <-t.C:
			s.audioStateMu.Lock()
			stillNotReady := !s.audioReady
			s.audioStateMu.Unlock()
			if stillNotReady {
				sl.fail()
			}
		case <-s.ctx.Done():
		}
	})
}

func (s *webrtcCameraSession) sendPLI(ssrc uint32, minGap time.Duration) {
	if ssrc == 0 || s.ctx.Err() != nil {
		return
	}
	s.pliMu.Lock()
	now := time.Now()
	if minGap > 0 && !s.lastPLI.IsZero() && now.Sub(s.lastPLI) < minGap {
		s.pliMu.Unlock()
		return
	}
	s.lastPLI = now
	s.pliMu.Unlock()
	_ = s.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
}

// recoveryPLILoop periodically sends rate-limited PLIs whenever the video path is waiting for an
// initial or recovery IDR, ensuring rate-limit collisions during bursts can never strand playback.
func (s *webrtcCameraSession) recoveryPLILoop(ssrc uint32) {
	s.sendPLI(ssrc, 0)
	t := time.NewTicker(webrtcInitialPLI)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			if !s.needRecovery.Load() {
				continue
			}
			gap := webrtcLossPLIGap
			if !s.gotFirstIDR.Load() {
				gap = 0
			}
			s.sendPLI(ssrc, gap)
		}
	}
}

func (s *webrtcCameraSession) readVideoTrack(track *webrtc.TrackRemote, fmtp string) {
	asm := newH264Assembler(func() {
		s.needRecovery.Store(true)
		s.sendPLI(s.vidSSRC.Load(), webrtcLossPLIGap)
	})
	if fmtp != "" {
		asm.SeedFromFMTP(fmtp)
	}
	trackStart := time.Now()
	deliver := func(aus []h264AccessUnit) {
		s.deliverAUBatch(aus, asm)
		if !s.gotFirstIDR.Load() || len(aus) > 0 {
			st := asm.Stats()
			s.storeAsmStats(st)
			if !s.preferTCP && !s.gotFirstIDR.Load() &&
				s.remTCPCands.Load() > 0 &&
				st.Gaps >= webrtcUDPLossMinGaps &&
				st.IDRsSeen == 0 &&
				time.Since(trackStart) >= webrtcUDPLossWait {
				// High-bitrate UDP IDR bursts are losing packets in transit (e.g. 2.4 GHz Wi-Fi AP
				// TX queue drops) while the remote gateway advertised passive ICE-TCP. Abort UDP
				// early (keeping audioSlot intact) so tryWebRTCStream retries immediately over TCP.
				s.detachAudioSlot()
				s.setFatal("udp_loss_retry_tcp")
			}
		}
	}
	for {
		if exp, ok := asm.NextExpiry(); ok {
			_ = track.SetReadDeadline(exp)
		} else {
			_ = track.SetReadDeadline(time.Time{})
		}
		pkt, _, err := track.ReadRTP()
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				deliver(asm.FlushExpired(time.Now()))
				continue
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				deliver(asm.FlushExpired(time.Now()))
				continue
			}
			s.storeAsmStats(asm.Stats())
			s.setFatal("video_track_ended")
			return
		}
		s.vidPkts.Add(1)
		deliver(asm.Push(pkt, time.Now()))
	}
}

func (s *webrtcCameraSession) storeAsmStats(st h264AssemblerStats) {
	s.statGaps.Store(st.Gaps)
	s.statFirstGap.Store(st.FirstGap)
	s.statFUAborts.Store(st.FUAborts)
	s.statBadNAL.Store(st.BadNAL)
	s.statIDRsSeen.Store(st.IDRsSeen)
	s.statIDRNoParam.Store(st.IDRNoParam)
	s.statAUTooBig.Store(st.AUTooBig)
	s.statMaxPending.Store(uint64(st.MaxPending))
}

func (s *webrtcCameraSession) logTiming(stage string) {
	proto := "udp"
	if s.preferTCP {
		proto = "tcp"
	}
	args := []any{
		"entity", s.entity,
		"stage", stage,
		"proto", proto,
		"open_ms", s.openMS.Load(),
		"gather_ms", s.gatherMS.Load(),
		"offer_ms", s.offerMS.Load(),
		"answer_ms", s.answerMS.Load(),
		"ans_vid", s.ansVidOK.Load(),
		"nack_fb", s.nackNegotiated.Load(),
		"rem_tcp", s.remTCPCands.Load(),
		"ice_ms", s.iceMS.Load(),
		"track_ms", s.trackMS.Load(),
		"idr_ms", s.idrMS.Load(),
		"pkts", s.vidPkts.Load(),
	}
	if sw, sh := s.srcW.Load(), s.srcH.Load(); sw > 0 && sh > 0 {
		args = append(args,
			"src", strconv.Itoa(int(sw))+"x"+strconv.Itoa(int(sh)),
			"bt709", s.srcBT709.Load(),
			"full", s.srcFullRange.Load(),
		)
	}
	if stage != "ready" {
		args = append(args,
			"gaps", s.statGaps.Load(),
			"first_gap", s.statFirstGap.Load(),
			"fu_abort", s.statFUAborts.Load(),
			"bad_nal", s.statBadNAL.Load(),
			"idr_seen", s.statIDRsSeen.Load(),
			"idr_noparam", s.statIDRNoParam.Load(),
			"au_big", s.statAUTooBig.Load(),
			"max_pend", s.statMaxPending.Load(),
		)
	}
	slog.Info("camera: webrtc timing", args...)
}

// deliverAUBatch preserves exact loss ordering across assembly and delivery:
//   - If a mid-batch overflow occurs, subsequent dependent P-frames in the same batch are skipped.
//   - If the assembler already observed a later packet loss after emitting an earlier IDR in the
//     same batch (e.g. FlushExpired crossing two gaps with an intervening IDR), both assembler and
//     session remain in recovery after delivering that IDR so subsequent P-frames stay gated.
func (s *webrtcCameraSession) deliverAUBatch(aus []h264AccessUnit, asm *h264Assembler) {
	asmNeedAfter := asm.NeedIDR()
	batchLost := s.needRecovery.Load()
	for _, au := range aus {
		if batchLost && !au.keyframe {
			continue
		}
		retained := s.handleAssembledAU(au, asm)
		if !retained {
			batchLost = true
		} else if au.keyframe {
			batchLost = false
		}
	}
	if asmNeedAfter || batchLost {
		asm.ForceRecovery()
		s.needRecovery.Store(true)
	} else {
		asm.ClearRecovery()
		s.needRecovery.Store(false)
	}
}

// handleAssembledAU buffers the freshest startup GOP while ffmpeg is being prepared, then switches
// atomically to enqueueAU once startTSWriter attaches. Returns true if au was retained.
func (s *webrtcCameraSession) handleAssembledAU(au h264AccessUnit, asm *h264Assembler) bool {
	s.rxAUs.Add(1)
	if s.needRecovery.Load() && !au.keyframe {
		return false
	}
	sz := int64(len(au.annexB))
	s.bufMu.Lock()
	if !s.writerStarted {
		var retained bool
		if au.keyframe {
			if sz <= webrtcAUByteCap {
				if au.srcW > 0 && au.srcH > 0 {
					s.srcW.Store(int32(au.srcW))
					s.srcH.Store(int32(au.srcH))
					s.srcBT709.Store(au.bt709)
					s.srcFullRange.Store(au.fullRange)
				}
				s.startupAUs = []h264AccessUnit{au}
				s.startupBytes = sz
				s.gotFirstIDR.Store(true)
				s.needRecovery.Store(false)
				s.idrMS.CompareAndSwap(0, time.Since(s.tStart).Milliseconds())
				s.videoOnce.Do(func() { close(s.videoReady) })
				retained = true
			} else {
				s.startupAUs = nil
				s.startupBytes = 0
				asm.ForceRecovery()
				s.needRecovery.Store(true)
			}
		} else if len(s.startupAUs) > 0 && len(s.startupAUs) < webrtcStartupAUCap && s.startupBytes+sz <= webrtcAUByteCap {
			s.startupAUs = append(s.startupAUs, au)
			s.startupBytes += sz
			retained = true
		} else if len(s.startupAUs) > 0 {
			// Startup GOP exceeded budget before decoder attached: discard cleanly and request IDR.
			s.startupAUs = nil
			s.startupBytes = 0
			asm.ForceRecovery()
			s.needRecovery.Store(true)
			s.sendPLI(s.vidSSRC.Load(), webrtcLossPLIGap)
		}
		s.bufMu.Unlock()
		return retained
	}
	s.bufMu.Unlock()

	if au.keyframe {
		if au.srcW > 0 && au.srcH > 0 {
			s.srcW.Store(int32(au.srcW))
			s.srcH.Store(int32(au.srcH))
			s.srcBT709.Store(au.bt709)
			s.srcFullRange.Store(au.fullRange)
		}
		s.gotFirstIDR.Store(true)
		s.videoOnce.Do(func() { close(s.videoReady) })
	}
	return s.enqueueAU(au, asm)
}

func (s *webrtcCameraSession) drainAUQueue() {
	for {
		select {
		case dropped := <-s.auCh:
			s.bytes.Add(-int64(len(dropped.annexB)))
		default:
			return
		}
	}
}

// enqueueAU pushes an assembled AU into the bounded writer queue without ever blocking RTP reads.
// Whenever a reference frame is shed due to backpressure, all dependent queued frames are dropped
// cleanly and incoming non-IDR frames are rejected until a clean recovery IDR arrives.
func (s *webrtcCameraSession) enqueueAU(au h264AccessUnit, asm *h264Assembler) bool {
	if s.needRecovery.Load() && !au.keyframe {
		return false
	}
	sz := int64(len(au.annexB))
	if sz > webrtcAUByteCap {
		s.drainAUQueue()
		asm.ForceRecovery()
		s.needRecovery.Store(true)
		s.sendPLI(s.vidSSRC.Load(), webrtcLossPLIGap)
		return false
	}
	if au.keyframe {
		if s.bytes.Load()+sz > webrtcAUByteCap || len(s.auCh) >= cap(s.auCh) {
			s.drainAUQueue()
		}
		select {
		case s.auCh <- au:
			s.bytes.Add(sz)
			s.needRecovery.Store(false)
			return true
		default:
			s.drainAUQueue()
			select {
			case s.auCh <- au:
				s.bytes.Add(sz)
				s.needRecovery.Store(false)
				return true
			default:
			}
		}
		asm.ForceRecovery()
		s.needRecovery.Store(true)
		s.sendPLI(s.vidSSRC.Load(), webrtcLossPLIGap)
		return false
	}

	// Non-keyframe (P-slice): never enqueue after dropping any earlier reference frame.
	if s.bytes.Load()+sz > webrtcAUByteCap {
		s.auDrops.Add(1)
		s.drainAUQueue()
		asm.ForceRecovery()
		s.needRecovery.Store(true)
		s.sendPLI(s.vidSSRC.Load(), webrtcLossPLIGap)
		return false
	}
	select {
	case s.auCh <- au:
		s.bytes.Add(sz)
		return true
	default:
		s.auDrops.Add(1)
		s.drainAUQueue()
		asm.ForceRecovery()
		s.needRecovery.Store(true)
		s.sendPLI(s.vidSSRC.Load(), webrtcLossPLIGap)
		return false
	}
}

// startTSWriter hands off any buffered startup GOP and bridges queued H.264 access units into the
// MPEG-TS stdin pipe of ffmpeg on a dedicated session-owned goroutine.
func (s *webrtcCameraSession) startTSWriter(pw *os.File) {
	s.pipeMu.Lock()
	if s.pipeClosed {
		s.pipeMu.Unlock()
		_ = pw.Close()
		return
	}
	s.tsPipeW = pw
	s.pipeMu.Unlock()

	s.bufMu.Lock()
	s.writerStarted = true
	initial := s.startupAUs
	s.startupAUs = nil
	s.startupBytes = 0
	s.bufMu.Unlock()

	if !s.goRun(func() {
		defer func() {
			s.pipeMu.Lock()
			if s.tsPipeW == pw {
				s.tsPipeW = nil
			}
			s.pipeMu.Unlock()
			_ = pw.Close()
		}()
		mux := newMPEGTSMuxer(pw)
		for _, au := range initial {
			if s.ctx.Err() != nil {
				return
			}
			if err := mux.WriteAccessUnit(au.annexB, au.pts90, au.keyframe); err != nil {
				s.setFatal("decoder_pipe_closed")
				return
			}
		}
		for {
			select {
			case <-s.ctx.Done():
				return
			case au := <-s.auCh:
				s.bytes.Add(-int64(len(au.annexB)))
				if err := mux.WriteAccessUnit(au.annexB, au.pts90, au.keyframe); err != nil {
					s.setFatal("decoder_pipe_closed")
					return
				}
			}
		}
	}) {
		s.pipeMu.Lock()
		if s.tsPipeW == pw {
			s.tsPipeW = nil
		}
		s.pipeMu.Unlock()
		_ = pw.Close()
	}
}

func (s *webrtcCameraSession) readAudioTrack(track *webrtc.TrackRemote, hub *webrtcAudioHub) {
	mime := strings.ToLower(track.Codec().MimeType)
	markedReady := false
	lastDecoded := time.Now()
	publish := func(pcm []byte) {
		if len(pcm) == 0 {
			return
		}
		lastDecoded = time.Now()
		hub.WritePCM(pcm)
		if !markedReady {
			markedReady = true
			s.audioStateMu.Lock()
			s.audioReady = true
			committed := s.audioCommitted
			sl := s.audioSlot
			s.audioStateMu.Unlock()
			if committed && sl != nil {
				sl.setHub(hub)
			}
		}
	}
	readPacket := func() (*rtp.Packet, bool) {
		deadline := lastDecoded.Add(webrtcAudioStall)
		if time.Now().After(deadline) {
			return nil, false
		}
		_ = track.SetReadDeadline(deadline)
		pkt, _, err := track.ReadRTP()
		if err != nil {
			return nil, false
		}
		return pkt, true
	}
	switch mime {
	case strings.ToLower(webrtc.MimeTypeOpus):
		dec, err := opus.NewDecoderWithOutput(48000, 2)
		if err != nil {
			return
		}
		pcm16 := make([]int16, 5760*2)
		pcmBytes := make([]byte, len(pcm16)*2)
		for {
			pkt, ok := readPacket()
			if !ok {
				return
			}
			if len(pkt.Payload) == 0 {
				continue
			}
			n, err := dec.DecodeToInt16(pkt.Payload, pcm16)
			if err != nil || n <= 0 {
				continue
			}
			samples := n * 2
			for i := 0; i < samples; i++ {
				u := uint16(pcm16[i])
				pcmBytes[i*2] = byte(u)
				pcmBytes[i*2+1] = byte(u >> 8)
			}
			publish(pcmBytes[:samples*2])
		}
	case strings.ToLower(webrtc.MimeTypePCMU), strings.ToLower(webrtc.MimeTypePCMA):
		isUlaw := mime == strings.ToLower(webrtc.MimeTypePCMU)
		var prev int16
		var out []byte
		for {
			pkt, ok := readPacket()
			if !ok {
				return
			}
			pay := pkt.Payload
			if len(pay) == 0 || len(pay) > 1600 {
				continue
			}
			var mono []byte
			if isUlaw {
				mono = g711.DecodeUlaw(pay)
			} else {
				mono = g711.DecodeAlaw(pay)
			}
			out = g711To48kStereo(mono, &prev, out)
			publish(out)
		}
	}
}

func (s *webrtcCameraSession) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		// Prevent any late asynchronous Pion callback from calling wg.Add(1) while we wait.
		s.lifeMu.Lock()
		s.closing = true
		s.lifeMu.Unlock()

		s.cancel()
		if sl := s.slot(); sl != nil {
			sl.fail()
		}
		s.pipeMu.Lock()
		s.pipeClosed = true
		pw := s.tsPipeW
		s.tsPipeW = nil
		s.pipeMu.Unlock()
		if pw != nil {
			_ = pw.Close()
		}
		if s.sig != nil {
			s.sig.Close()
		}
		if hub := s.audioHub.Load(); hub != nil {
			hub.Close()
		}
		if s.pc != nil {
			_ = s.pc.GracefulClose()
		}
		s.wg.Wait()
	})
}

// isPassiveTCPCandidate reports whether an ICE candidate string advertises a passive TCP host
// endpoint (RFC 6544: "... tcp ... tcptype passive") that Pion active ICE-TCP can dial directly.
func isPassiveTCPCandidate(cand string) bool {
	fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(cand), "a="))
	if len(fields) < 8 || !strings.EqualFold(fields[2], "tcp") {
		return false
	}
	for i := 6; i+1 < len(fields); i++ {
		if strings.EqualFold(fields[i], "tcptype") && strings.EqualFold(fields[i+1], "passive") {
			return true
		}
	}
	return false
}

func countPassiveTCPCandidatesInSDP(sdp string) int {
	n := 0
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "a=candidate:") && isPassiveTCPCandidate(line) {
			n++
		}
	}
	return n
}

// extractH264SpropFromSDP finds the a=fmtp line containing sprop-parameter-sets strictly matching
// the negotiated RTP payload type pt (never borrowing parameter sets from another payload type).
func extractH264SpropFromSDP(sdp string, pt uint8) string {
	wantPrefix := "a=fmtp:" + strconv.Itoa(int(pt)) + " "
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, wantPrefix) {
			continue
		}
		if !strings.Contains(strings.ToLower(line), "sprop-parameter-sets=") {
			continue
		}
		return strings.TrimPrefix(line, wantPrefix)
	}
	return ""
}

// sdpHasActiveRemoteAudio reports whether an SDP answer advertises an active audio media section
// capable of sending RTP (port != 0 and direction not inactive/recvonly).
func sdpHasActiveRemoteAudio(sdp string) bool {
	return sdpHasActiveRemoteMedia(sdp, "audio")
}

// sdpHasActiveRemoteMedia reports whether an SDP answer advertises an active media section of the
// given kind ("video" or "audio") capable of sending RTP (port != 0 and not inactive/recvonly).
func sdpHasActiveRemoteMedia(sdp, kind string) bool {
	prefix := "m=" + kind + " "
	inKind := false
	portOK := false
	dirOK := true
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "m=") {
			if inKind && portOK && dirOK {
				return true
			}
			inKind = strings.HasPrefix(line, prefix)
			portOK = false
			dirOK = true
			if inKind {
				fields := strings.Fields(line)
				if len(fields) >= 2 && fields[1] != "0" {
					portOK = true
				}
			}
			continue
		}
		if !inKind {
			continue
		}
		switch line {
		case "a=inactive", "a=recvonly":
			dirOK = false
		case "a=sendonly", "a=sendrecv":
			dirOK = true
		}
	}
	return inKind && portOK && dirOK
}

// ---- Integration with Feature.streamFrames & Feature.askCameraSound ----

func canPrepareWebRTCAudio(entity string, live, wantAudio bool) bool {
	if !live || !wantAudio || !cameraStreamHere || !videoInstalled() ||
		entity == LocalCamera || isReolink(entity) || isGo2RTC(entity) ||
		webrtcFailedLately(entity) {
		return false
	}
	if _, _, _, hasRTSP := pictureAddress(entity); hasRTSP {
		return false
	}
	return true
}

// registerWebRTCAudioSlotLocked binds a fresh audio slot for the newly opened camera view.
// The caller holds f.mu.
func (f *Feature) registerWebRTCAudioSlotLocked(entity string, gen uint64) *webrtcAudioSlot {
	f.failWebRTCAudioSlotLocked()
	slot := newWebRTCAudioSlot(entity, gen)
	f.camWebRTCAudio = slot
	return slot
}

// failWebRTCAudioSlotLocked marks any active audio slot failed and clears it. Caller holds f.mu.
func (f *Feature) failWebRTCAudioSlotLocked() {
	if f.camWebRTCAudio != nil {
		f.camWebRTCAudio.fail()
		f.camWebRTCAudio = nil
	}
}

func (f *Feature) clearWebRTCAudioSlot(slot *webrtcAudioSlot) {
	if slot == nil {
		return
	}
	slot.fail()
	f.mu.Lock()
	if f.camWebRTCAudio == slot {
		f.camWebRTCAudio = nil
	}
	f.mu.Unlock()
}

// webrtcSoundOpener returns an optional way #0 audio opener bound strictly to the current active
// camera view's WebRTC session (along with its audio slot), or (nil, nil) if none is active.
func (f *Feature) webrtcSoundOpener(entity string) (func(context.Context) (io.ReadCloser, error), *webrtcAudioSlot) {
	f.mu.Lock()
	slot := f.camWebRTCAudio
	curEntity, curGen := f.cam.Entity, f.cam.gen
	f.mu.Unlock()
	if slot == nil || slot.entity != entity || curEntity != entity || slot.gen != curGen {
		return nil, nil
	}
	return func(ctx context.Context) (io.ReadCloser, error) {
		hub := slot.waitHub(ctx, webrtcAudioWait)
		if hub == nil {
			return nil, errors.New("webrtc: no audio track")
		}
		r := hub.OpenReader()
		if r == nil {
			return nil, errors.New("webrtc: audio track closed")
		}
		return r, nil
	}, slot
}

// markWebRTCAudioLost atomically records that slot's WebRTC audio hub/session ended, clears
// f.camWebRTCAudio, and triggers exactly-once fallback recovery if the slot was already accepted
// by camera_sound while its camera view is still active.
func (f *Feature) markWebRTCAudioLost(slot *webrtcAudioSlot) {
	if slot == nil {
		return
	}
	slot.fail()
	needRecover := false
	f.mu.Lock()
	if f.camWebRTCAudio == slot {
		f.camWebRTCAudio = nil
	}
	slot.lost = true
	if slot.token != 0 && !slot.recovered &&
		f.camSound == slot.entity && f.cam.gen == slot.gen &&
		f.camOver == slot.token && f.viewIsUp(slot.entity) {
		needRecover = true
	}
	f.mu.Unlock()
	if needRecover {
		f.recoverWebRTCSoundSlot(slot)
	}
}

// acceptWebRTCSound records that Answer accepted slot under token, triggering immediate fallback
// recovery if the WebRTC audio hub or session already terminated while startSound/Answer raced.
func (f *Feature) acceptWebRTCSound(entity string, token media.OverToken, slot *webrtcAudioSlot) {
	if slot == nil {
		return
	}
	needRecover := false
	f.mu.Lock()
	if f.camSound == entity && f.camOver == token && f.cam.gen == slot.gen {
		f.camWebRTCOver = token
		slot.token = token
		if slot.lost && !slot.recovered && f.viewIsUp(entity) {
			needRecover = true
		}
	}
	f.mu.Unlock()
	if needRecover {
		f.recoverWebRTCSoundSlot(slot)
	}
}

// tryWebRTCStream attempts native Home Assistant WebRTC streaming for an eligible HA camera entity,
// feeding the existing zero-copy GPU NV12 4-slot ring (or RGBA fallback on Spot/non-NV12).
// Returns (viewDone, everShown, gotShape, learnedShape):
//   - (true, _, _, _): camera view ended normally; caller should return immediately.
//   - (false, true, _, _): WebRTC established and showed video before stalling/failing; WebRTC
//     cooldown is recorded (HLS cooldown untouched), accepted WebRTC audio is recovered cleanly,
//     and caller falls back to snapshots.
//   - (false, false, gotShape, shapePt): WebRTC unavailable or failed before first frame; WebRTC
//     cooldown is recorded (HLS cooldown untouched) and caller proceeds straight to HLS using
//     shapePt if gotShape is true.
func (f *Feature) tryWebRTCStream(ctx context.Context, entity string, gen uint64, shape <-chan image.Point, wantAudio bool, audioSlot *webrtcAudioSlot, streaming *atomic.Bool) (done, shown, gotShape bool, learnedShape image.Point) {
	if webrtcFailedLately(entity) {
		f.clearWebRTCAudioSlot(audioSlot)
		return false, false, false, image.Point{}
	}

	onAudioLost := func() {
		f.markWebRTCAudioLost(audioSlot)
	}

	preferTCP := webrtcPrefersTCP(entity)
	retriedTCP := false
	w, h := cameraFrameSize()

startAttempt:
	began := time.Now()
	budget := webrtcStart
	if retriedTCP {
		budget = webrtcTCPRetryBudget
	}
	startupDeadline := began.Add(budget)

	sess, err := startWebRTCCameraWithMode(ctx, entity, wantAudio, audioSlot, startupDeadline, preferTCP, onAudioLost)
	if err != nil {
		if preferTCP {
			webrtcClearPreferTCP(entity)
		}
		f.clearWebRTCAudioSlot(audioSlot)
		slog.Info("camera: webrtc unavailable, using HLS", "entity", entity, "reason", sanitizeWebRTCReason(err))
		webrtcFailed(ctx, entity)
		return false, false, gotShape, learnedShape
	}

	teardown := func(recoverAudio bool) {
		sess.Close()
		if recoverAudio {
			f.markWebRTCAudioLost(audioSlot)
		} else {
			f.clearWebRTCAudioSlot(audioSlot)
		}
	}

	// Wait for the first complete H.264 IDR within the single end-to-end startup deadline while
	// capturing snapshot shape opportunistically in parallel (never stalling WebRTC for 1.2 s).
	rem := time.Until(startupDeadline)
	if rem <= 0 {
		if preferTCP {
			webrtcClearPreferTCP(entity)
		}
		teardown(false)
		webrtcFailed(ctx, entity)
		return false, false, gotShape, learnedShape
	}
	idrTimer := time.NewTimer(rem)
	for {
		var shapeCh <-chan image.Point
		if !gotShape {
			shapeCh = shape
		}
		select {
		case p := <-shapeCh:
			w, h = p.X, p.Y
			gotShape, learnedShape = true, p
		case <-sess.videoReady:
			idrTimer.Stop()
			sess.logTiming("ready")
			goto videoReadyDone
		case <-idrTimer.C:
			sess.logTiming("timeout")
			retryTCP := !preferTCP && !retriedTCP && sess.remTCPCands.Load() > 0 && sess.statGaps.Load() >= webrtcUDPLossMinGaps
			if retryTCP {
				sess.detachAudioSlot()
				sess.Close()
				webrtcMarkPreferTCP(entity)
				preferTCP, retriedTCP = true, true
				slog.Info("camera: webrtc udp burst loss, retrying over ICE-TCP", "entity", entity)
				goto startAttempt
			}
			if preferTCP {
				webrtcClearPreferTCP(entity)
			}
			teardown(false)
			slog.Info("camera: webrtc timed out waiting for keyframe, using HLS", "entity", entity)
			webrtcFailed(ctx, entity)
			return false, false, gotShape, learnedShape
		case <-sess.ctx.Done():
			idrTimer.Stop()
			sess.logTiming("ended")
			if ctx.Err() != nil || !f.viewUp(ctx, entity, gen) {
				teardown(false)
				return true, false, gotShape, learnedShape
			}
			if !preferTCP && !retriedTCP && sess.reason() == "udp_loss_retry_tcp" {
				sess.detachAudioSlot()
				sess.Close()
				webrtcMarkPreferTCP(entity)
				preferTCP, retriedTCP = true, true
				slog.Info("camera: webrtc udp burst loss, retrying over ICE-TCP", "entity", entity)
				goto startAttempt
			}
			if preferTCP {
				webrtcClearPreferTCP(entity)
			}
			teardown(false)
			slog.Info("camera: webrtc ended before keyframe, using HLS", "entity", entity, "reason", sess.reason())
			webrtcFailed(ctx, entity)
			return false, false, gotShape, learnedShape
		case <-ctx.Done():
			idrTimer.Stop()
			teardown(false)
			return true, false, gotShape, learnedShape
		}
	}
videoReadyDone:
	if !f.viewUp(ctx, entity, gen) {
		teardown(false)
		return true, false, gotShape, learnedShape
	}
	// Consume snapshot shape only if already available; never stall WebRTC startup after keyframe
	// arrival because cameraNV12Filter/fitFilter already preserve exact video aspect ratio.
	if !gotShape {
		select {
		case p := <-shape:
			w, h = p.X, p.Y
			gotShape, learnedShape = true, p
		default:
		}
	}
	if !f.viewUp(ctx, entity, gen) {
		teardown(false)
		return true, false, gotShape, learnedShape
	}
	covering := CameraFit() == "fill"
	srcW, srcH := int(sess.srcW.Load()), int(sess.srcH.Load())
	srcBT709, srcFull := sess.srcBT709.Load(), sess.srcFullRange.Load()
	if !gotShape && !covering && srcW > 0 && srcH > 0 {
		// WebRTC beat the snapshot: fit display bounds to the exact SPS aspect ratio so ffmpeg
		// outputs exact 16:9 (e.g. 1280x720) with zero letterboxing/pad copy overhead.
		if int64(srcW)*int64(h) > int64(srcH)*int64(w) {
			h = int(int64(w) * int64(srcH) / int64(srcW))
		} else {
			w = int(int64(h) * int64(srcW) / int64(srcH))
		}
	}
	w, h = max(w&^1, 2), max(h&^1, 2)
	decodeWait := max(time.Until(startupDeadline), webrtcDecodeStart)
	pr, pw, err := os.Pipe()
	if err != nil {
		teardown(false)
		webrtcFailed(ctx, entity)
		return false, false, gotShape, learnedShape
	}
	logWebRTCClose := func() {
		proto := "udp"
		if sess.preferTCP {
			proto = "tcp"
		}
		slog.Info("camera: webrtc session stats",
			"entity", entity,
			"proto", proto,
			"rx_aus", sess.rxAUs.Load(),
			"au_drops", sess.auDrops.Load(),
			"gaps", sess.statGaps.Load(),
		)
	}
	// Try NV12 zero-copy GPU pipe first on Show devices; fall back to RGBA pipe on Spot or if NV12 fails.
	if cameraNV12() {
		camNV, err := video.OpenCameraPipeNV12(sess.ctx, pr, w, h, srcW, srcH, srcBT709, srcFull, covering)
		_ = pr.Close() // child owns its inherited read end (or failed cleanly)
		if err == nil {
			sess.startTSWriter(pw)
			done, shown = f.showStreamNV12WithStart(ctx, entity, gen, camNV, "webrtc", streaming, decodeWait, sess.commitAudio)
			if !done {
				webrtcFailed(ctx, entity)
			}
			logWebRTCClose()
			teardown(!done && shown)
			return done, shown, gotShape, learnedShape
		}
		_ = pw.Close()
		slog.Info("camera: webrtc nv12 pipe unavailable, trying rgba pipe", "entity", entity, "reason", sanitizeWebRTCReason(err))
		pr, pw, err = os.Pipe()
		if err != nil {
			teardown(false)
			webrtcFailed(ctx, entity)
			return false, false, gotShape, learnedShape
		}
	}

	cam, err := video.OpenCameraPipe(sess.ctx, pr, w, h, srcW, srcH, covering)
	_ = pr.Close()
	if err != nil {
		_ = pw.Close()
		teardown(false)
		slog.Info("camera: webrtc decoder unavailable, using HLS", "entity", entity, "reason", sanitizeWebRTCReason(err))
		webrtcFailed(ctx, entity)
		return false, false, gotShape, learnedShape
	}
	sess.startTSWriter(pw)
	done, shown = f.showStreamWithStart(ctx, entity, gen, cam, w, h, "webrtc", streaming, decodeWait, sess.commitAudio)
	if !done {
		webrtcFailed(ctx, entity)
	}
	logWebRTCClose()
	teardown(!done && shown)
	return done, shown, gotShape, learnedShape
}
