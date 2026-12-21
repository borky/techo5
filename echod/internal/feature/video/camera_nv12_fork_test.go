//go:build !dot && !spot && !panel

package video

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// signalReader wraps an io.Reader and signals entered on the first Read call, giving tests
// deterministic synchronization that readNextFrom has acquired the target slot's write lock and
// entered io.ReadFull.
type signalReader struct {
	r       io.Reader
	once    sync.Once
	entered chan struct{}
}

func (s *signalReader) Read(p []byte) (int, error) {
	s.once.Do(func() { close(s.entered) })
	return s.r.Read(p)
}

func TestCameraNV12DimsAndFilter(t *testing.T) {
	for _, tc := range []struct {
		dispW, dispH, align int
	}{
		{1280, 800, 64},
		{1280, 720, 64},
		{960, 480, 16},
		{640, 480, 64},
		{1920, 1080, 64},
		{854, 480, 2},
	} {
		bw, bh, cw, ch := cameraNV12Dims(tc.dispW, tc.dispH, tc.align)
		if bw <= 0 || bh <= 0 || cw <= 0 || ch <= 0 {
			t.Fatalf("dims(%+v) returned invalid (%d,%d,%d,%d)", tc, bw, bh, cw, ch)
		}
		if cw > cameraNV12MaxW || ch > cameraNV12MaxH {
			t.Errorf("dims(%+v) crop %dx%d exceeds cap %dx%d", tc, cw, ch, cameraNV12MaxW, cameraNV12MaxH)
		}
		if cw&1 != 0 || ch&1 != 0 || bw&1 != 0 || bh&1 != 0 {
			t.Errorf("dims(%+v) odd output (%d,%d,%d,%d)", tc, bw, bh, cw, ch)
		}
		if bw < cw || bh != ch {
			t.Errorf("dims(%+v) buffer %dx%d inconsistent with crop %dx%d", tc, bw, bh, cw, ch)
		}
		if tc.align > 2 && bw%tc.align != 0 {
			t.Errorf("dims(%+v) bufW=%d not aligned to %d", tc, bw, tc.align)
		}
		fit := cameraNV12Filter(bw, bh, cw, ch, false)
		if !strings.Contains(fit, "out_color_matrix=bt709:out_range=limited") || !strings.HasSuffix(fit, ",format=nv12") {
			t.Errorf("fit filter missing bt709/limited/nv12 contract: %s", fit)
		}
		cov := cameraNV12Filter(bw, bh, cw, ch, true)
		if !strings.Contains(cov, "force_original_aspect_ratio=increase") || !strings.HasSuffix(cov, ",format=nv12") {
			t.Errorf("cover filter missing cover/nv12 contract: %s", cov)
		}
	}
	// Show 8 native 1280x720 must stay full 1280x720 (no 896x504 downscale blur), while small
	// sub-streams cap at cameraNV12SDMaxW x cameraNV12SDMaxH and high-res downscales use area.
	bw, bh, cw, ch := cameraNV12Dims(1280, 720, 64)
	if bw != 1280 || bh != 720 || cw != 1280 || ch != 720 {
		t.Errorf("Show 8 native 1280x720 dims = (%d,%d,%d,%d), want (1280,720,1280,720)", bw, bh, cw, ch)
	}
	if !strings.Contains(cameraNV12Filter(1280, 720, 1280, 720, false), "flags=bilinear") {
		t.Errorf("default NV12 filter should use flags=bilinear")
	}
	if !strings.Contains(cameraNV12FilterWithFlags(1280, 720, 1280, 720, false, "area"), "flags=area") {
		t.Errorf("downscale NV12 filter should honor flags=area")
	}
	_, _, sdW, sdH := cameraNV12DimsCapped(1280, 720, 64, cameraNV12SDMaxW, cameraNV12SDMaxH)
	if sdW != 896 || sdH != 504 {
		t.Errorf("SD capped dims = %dx%d, want 896x504", sdW, sdH)
	}
	fast4k := cameraNV12FilterSpec(1280, 720, 1280, 720, false, "fast_bilinear", false, true)
	if fast4k != "scale=1280:720:flags=fast_bilinear,format=nv12" {
		t.Errorf("exact-fit no-color-convert 4K filter = %q, want %q", fast4k, "scale=1280:720:flags=fast_bilinear,format=nv12")
	}
	// All three HLS ffmpeg builders must include bounded fast-probe flags before -i so HLS
	// live streams do not stall for ffmpeg's default 5-second analyzeduration.
	checkHLSArgs := func(name string, args []string) {
		t.Helper()
		joined := strings.Join(args, " ")
		inputIdx := strings.Index(joined, " -i ")
		if inputIdx < 0 {
			t.Fatalf("%s missing -i: %s", name, joined)
		}
		beforeInput := joined[:inputIdx]
		for _, want := range []string{"-fflags nobuffer", "-flags low_delay", "-probesize 500000", "-analyzeduration 500000"} {
			if !strings.Contains(beforeInput, want) {
				t.Errorf("%s missing %q before -i: %s", name, want, beforeInput)
			}
		}
	}
	checkHLSArgs("cameraNV12Args", cameraNV12Args("http://127.0.0.1/playlist.m3u8", 504, false, "", "scale=896:504"))
	checkHLSArgs("cameraArgs", cameraArgs("http://127.0.0.1/playlist.m3u8", 896, 504, false, "", "scale=896:504"))
	checkHLSArgs("cameraSoundArgs", cameraSoundArgs("http://127.0.0.1/playlist.m3u8", false, ""))
}

func TestNV12ToRGBAConversionAndLeasedRingWrap(t *testing.T) {
	// Synthesize a 16x8 BT.709 limited-range NV12 frame: left half neutral white (Y=235,U=128,V=128),
	// right half saturated red (Y=63, U=102, V=240).
	bw, bh := 16, 8
	pix := make([]byte, bw*bh*3/2)
	for y := 0; y < bh; y++ {
		for x := 0; x < bw; x++ {
			if x < bw/2 {
				pix[y*bw+x] = 235
			} else {
				pix[y*bw+x] = 63
			}
		}
	}
	uvBase := bw * bh
	for y := 0; y < bh/2; y++ {
		for x := 0; x < bw; x += 2 {
			if x < bw/2 {
				pix[uvBase+y*bw+x] = 128
				pix[uvBase+y*bw+x+1] = 128
			} else {
				pix[uvBase+y*bw+x] = 102
				pix[uvBase+y*bw+x+1] = 240
			}
		}
	}
	rgba := NV12ToRGBA(pix, bw, bh, bw, bh, true, false, 32, 16)
	if rgba == nil || rgba.Rect.Dx() != 32 || rgba.Rect.Dy() != 16 {
		t.Fatalf("NV12ToRGBA returned %v, want 32x16", rgba)
	}
	wPx := rgba.RGBAAt(4, 4)
	if wPx.R < 245 || wPx.G < 245 || wPx.B < 245 || wPx.A != 255 {
		t.Errorf("white NV12 decoded to %+v, want near-white opaque", wPx)
	}
	rPx := rgba.RGBAAt(24, 4)
	if rPx.R < 220 || rPx.G > 30 || rPx.B > 30 || rPx.A != 255 {
		t.Errorf("red NV12 decoded to %+v, want red opaque", rPx)
	}

	// Verify 4-slot leased ring:
	// 1. A pinned reader prevents Next() from overwriting that slot while reading (ring routes
	//    around the pinned buffer with zero tearing).
	// 2. Once released and wrapped, the old descriptor's generation mismatches so ReadPix and
	//    WithSlot both return false instead of serving overwritten bytes.
	// 3. Close() drains active readers cleanly and makes all descriptors return false.
	cam := newCameraNV12(nil, bw, bh, bw, bh, 32, 16, nil)
	makeBuf := func(v byte) []byte {
		b := make([]byte, bw*bh*3/2)
		for i := range b {
			b[i] = v
		}
		return b
	}
	fr0, err := cam.readNextFrom(bytes.NewReader(makeBuf(100)), time.Second, false)
	if err != nil {
		t.Fatalf("readNextFrom(0): %v", err)
	}
	pinned := make(chan struct{})
	releasePin := make(chan struct{})
	pinDone := make(chan byte, 1)
	go func() {
		var after byte
		ok := fr0.ReadPix(func(p []byte) {
			close(pinned)
			<-releasePin
			after = p[0]
		})
		if !ok {
			pinDone <- 0
			return
		}
		pinDone <- after
	}()
	<-pinned

	// Advance 4 frames while fr0's slot is pinned: ring must avoid fr0's slot completely.
	for i := 1; i <= 4; i++ {
		if _, err := cam.readNextFrom(bytes.NewReader(makeBuf(byte(100+i*10))), time.Second, false); err != nil {
			t.Fatalf("readNextFrom(%d) while pinned: %v", i, err)
		}
	}
	close(releasePin)
	if got := <-pinDone; got != 100 {
		t.Fatalf("pinned fr0 buffer was overwritten while reader held lease: got %d, want 100", got)
	}

	// Now wrap the ring past fr0's slot: fr0's generation must be invalidated.
	var latest *CameraNV12Frame
	for i := 5; i <= 10; i++ {
		fr, err := cam.readNextFrom(bytes.NewReader(makeBuf(byte(150+i))), time.Second, false)
		if err != nil {
			t.Fatalf("readNextFrom(%d) wrap: %v", i, err)
		}
		latest = fr
	}
	if fr0.ReadPix(func([]byte) { t.Fatal("stale fr0 ReadPix invoked callback after wrap") }) {
		t.Fatal("stale fr0 ReadPix returned true after ring wrap")
	}
	if ok, _ := fr0.WithSlot(func(uint32, uint32, int, func() (int, bool)) error {
		t.Fatal("stale fr0 WithSlot invoked callback after wrap")
		return nil
	}); ok {
		t.Fatal("stale fr0 WithSlot returned true after ring wrap")
	}
	var latestByte byte
	if !latest.ReadPix(func(p []byte) { latestByte = p[0] }) || latestByte != 160 {
		t.Fatalf("latest ReadPix = %d, want 160", latestByte)
	}

	// Verify TryRLock returns false immediately (no stall!) when a stale slot is write-locked by
	// a blocked decoder read, and that concurrent Close() drains an active reader before returning.
	pr, pw := io.Pipe()
	blockCam := newCameraNV12(nil, bw, bh, bw, bh, 32, 16, nil)
	bfr0, err := blockCam.readNextFrom(bytes.NewReader(makeBuf(42)), time.Second, false)
	if err != nil {
		t.Fatalf("blockCam frame 0: %v", err)
	}
	if !bfr0.HasSlot() {
		t.Fatal("blockCam frame 0 did not allocate a memfd video slot")
	}
	// Advance 3 frames so the next call targets slot 0 (bfr0's slot) and blocks in io.ReadFull.
	for i := 1; i <= 3; i++ {
		if _, err := blockCam.readNextFrom(bytes.NewReader(makeBuf(byte(50+i))), time.Second, false); err != nil {
			t.Fatalf("blockCam frame %d: %v", i, err)
		}
	}
	sr := &signalReader{r: pr, entered: make(chan struct{})}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = blockCam.readNextFrom(sr, time.Second, false)
	}()
	defer func() {
		_ = pw.Close()
		<-readDone
		blockCam.Close()
	}()
	select {
	case <-sr.entered:
	case <-time.After(time.Second):
		t.Fatal("blocked readNextFrom did not enter io.ReadFull within 1s")
	}
	probeErr := make(chan string, 1)
	go func() {
		if bfr0.HasSlot() {
			probeErr <- "TryRLock HasSlot returned true on write-locked slot"
			return
		}
		if bfr0.ReadPix(func([]byte) {}) {
			probeErr <- "TryRLock ReadPix returned true on write-locked slot"
			return
		}
		if ok, _ := bfr0.WithSlot(func(uint32, uint32, int, func() (int, bool)) error {
			return nil
		}); ok {
			probeErr <- "TryRLock WithSlot returned true on write-locked slot"
			return
		}
		probeErr <- ""
	}()
	select {
	case msg := <-probeErr:
		if msg != "" {
			t.Fatal(msg)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("stale NV12 reader stalled >100ms behind blocked decoder read")
	}

	// Concurrent Close() drainage: Close() must wait until an active ReadPix lease exits.
	drainEntered := make(chan struct{})
	drainRelease := make(chan struct{})
	closeDone := make(chan struct{})
	go func() {
		latest.ReadPix(func([]byte) {
			close(drainEntered)
			<-drainRelease
		})
	}()
	<-drainEntered
	go func() {
		cam.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
		t.Fatal("Close() returned while an active ReadPix lease was still held")
	case <-time.After(25 * time.Millisecond):
	}
	close(drainRelease)
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("Close() did not complete after active ReadPix lease exited")
	}
	if latest.ReadPix(func([]byte) { t.Fatal("closed ReadPix invoked callback") }) {
		t.Fatal("closed ReadPix returned true")
	}
	if ok, _ := latest.WithSlot(func(uint32, uint32, int, func() (int, bool)) error {
		t.Fatal("closed WithSlot invoked callback")
		return nil
	}); ok {
		t.Fatal("closed WithSlot returned true")
	}
}

func TestHideTokensRedactsBeforeClipping(t *testing.T) {
	// 1. Line > 220 chars so clipping before redaction would truncate and leave partial secrets behind.
	prefix := strings.Repeat("ffmpeg_diag_padding ", 9)
	raw := prefix + "Error opening rtsp://camadmin:SuperS3cretPass@192.168.1.99:554/h264Preview_01_sub?token=QuerySecret987&user=bob and /api/hls/HlsSecretTokenXYZ123/playlist.m3u8"
	var tl tail
	_, _ = tl.Write([]byte(raw + "\n"))
	got := hideTokens(tl.lastRaw())
	for _, secret := range []string{"camadmin", "SuperS3cretPass", "QuerySecret987", "bob", "HlsSecretTokenXYZ123"} {
		if strings.Contains(got, secret) {
			t.Errorf("hideTokens leaked %q in %q", secret, got)
		}
	}
	if len(got) > 205 {
		t.Errorf("hideTokens output length = %d, want clipped <= 205", len(got))
	}

	// 2. URL split across multiple stderr Write() chunks (mid-password & mid-query) must still redact whole,
	//    with zero secret fragments left behind and the sanitized host/reason preserved.
	var frag tail
	_, _ = frag.Write([]byte("Error opening rtsp://splituser:Split"))
	_, _ = frag.Write([]byte("SecretPW@10.0.0.8:554/live?auth=Split"))
	_, _ = frag.Write([]byte("QueryToken999: Connection refused\n"))
	gotFrag := hideTokens(frag.lastRaw())
	for _, secret := range []string{"splituser", "Split", "SecretPW", "QueryToken999", "auth="} {
		if strings.Contains(gotFrag, secret) {
			t.Errorf("fragmented Write leaked %q in %q", secret, gotFrag)
		}
	}
	if gotFrag != "Error opening rtsp://10.0.0.8:554/live: Connection refused" {
		t.Errorf("fragmented Write sanitized = %q, want %q", gotFrag, "Error opening rtsp://10.0.0.8:554/live: Connection refused")
	}

	// 3. Unterminated live writes (before newline) must NEVER be exposed by lastRaw() (used by live
	//    cameraSound.Reason()), and hideTokens must conservatively redact incomplete terminal credentials
	//    even if a process dies mid-line (lastRawFinal()).
	var live tail
	_, _ = live.Write([]byte("earlier safe error\n"))
	_, _ = live.Write([]byte("open rtsp://admin:123456"))
	if gotLive := live.lastRaw(); gotLive != "earlier safe error" {
		t.Fatalf("live lastRaw() exposed unterminated line: got %q", gotLive)
	}
	if gotFinal := hideTokens(live.lastRawFinal()); strings.Contains(gotFinal, "admin") || strings.Contains(gotFinal, "123456") || gotFinal != "open rtsp://…" {
		t.Fatalf("incomplete RTSP authority leaked in %q", gotFinal)
	}
	var liveHLS tail
	_, _ = liveHLS.Write([]byte("GET /api/hls/SecretTokenNoSlash"))
	if gotLiveHLS := liveHLS.lastRaw(); gotLiveHLS != "" {
		t.Fatalf("live lastRaw() exposed unterminated HLS line: got %q", gotLiveHLS)
	}
	if gotFinalHLS := hideTokens(liveHLS.lastRawFinal()); strings.Contains(gotFinalHLS, "SecretTokenNoSlash") || gotFinalHLS != "GET /api/hls/…" {
		t.Fatalf("incomplete HLS token leaked in %q", gotFinalHLS)
	}

	// 4. Oversized line (> tailRawMost) must be discarded rather than truncated mid-secret.
	var big tail
	_, _ = big.Write([]byte("safe first line\n"))
	_, _ = big.Write([]byte(strings.Repeat("x", tailRawMost+64) + "rtsp://u:OversizeSecret@10.0.0.9/s\n"))
	gotBig := hideTokens(big.lastRaw())
	if strings.Contains(gotBig, "OversizeSecret") {
		t.Errorf("oversized line leaked secret in %q", gotBig)
	}
	if gotBig != "safe first line" {
		t.Errorf("oversized line corrupted previous safe line: got %q", gotBig)
	}
}
