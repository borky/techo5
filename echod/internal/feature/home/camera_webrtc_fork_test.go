//go:build !dot && !panel

package home

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
	"github.com/HuskerMinion/techo5/echod/internal/lib/netguard"
)

func TestMPEGTSCRC32AndMuxerStructure(t *testing.T) {
	sec := []byte{0x00, 0xB0, 0x0D, 0x00, 0x01, 0xC1, 0x00, 0x00, 0x00, 0x01, 0xF0, 0x00}
	got := mpegtsCRC32(sec)
	ieee := crc32.ChecksumIEEE(sec)
	if got == ieee {
		t.Fatalf("mpegtsCRC32 unexpectedly matched IEEE CRC32 (%#x)", got)
	}
	withCRC := append(append([]byte(nil), sec...), byte(got>>24), byte(got>>16), byte(got>>8), byte(got))
	if rem := mpegtsCRC32(withCRC); rem != 0 {
		t.Fatalf("mpegtsCRC32 residue = %#x, want 0", rem)
	}

	var buf bytes.Buffer
	mux := newMPEGTSMuxer(&buf)

	ptsWrap := int64((1 << 33) - 1)
	if err := mux.WriteAccessUnit(bytes.Repeat([]byte{0xAB}, 357), ptsWrap, true); err != nil {
		t.Fatalf("WriteAccessUnit IDR: %v", err)
	}
	if err := mux.WriteAccessUnit([]byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9A}, 1<<33, false); err != nil {
		t.Fatalf("WriteAccessUnit P-frame: %v", err)
	}
	// Exact 1-byte stuffing case: rem = 183 bytes -> total = 14 (PES) + 169 (payload) = 183.
	if err := mux.WriteAccessUnit(bytes.Repeat([]byte{0xCD}, 169), 3000, false); err != nil {
		t.Fatalf("WriteAccessUnit 1-byte stuffing: %v", err)
	}

	raw := buf.Bytes()
	if len(raw)%tsPacketSize != 0 {
		t.Fatalf("TS output length %d not a multiple of 188", len(raw))
	}
	nPkts := len(raw) / tsPacketSize
	var patCount, pmtCount, vidCount int
	var lastVidCC byte
	haveVidCC := false
	sawRAI := false
	sawOneByteStuff := false

	for i := 0; i < nPkts; i++ {
		p := raw[i*tsPacketSize : (i+1)*tsPacketSize]
		if p[0] != tsSyncByte {
			t.Fatalf("pkt %d bad sync byte %#x", i, p[0])
		}
		pid := (uint16(p[1]&0x1F) << 8) | uint16(p[2])
		cc := p[3] & 0x0F
		afc := (p[3] >> 4) & 0x03
		switch pid {
		case tsPIDPAT:
			patCount++
			if rem := mpegtsCRC32(p[5:21]); rem != 0 {
				t.Fatalf("PAT CRC residue = %#x, want 0", rem)
			}
		case tsPIDPMT:
			pmtCount++
			if rem := mpegtsCRC32(p[5:26]); rem != 0 {
				t.Fatalf("PMT CRC residue = %#x, want 0", rem)
			}
		case tsPIDVideo:
			vidCount++
			if haveVidCC && cc != (lastVidCC+1)&0x0F {
				t.Fatalf("pkt %d video CC jumped %d -> %d", i, lastVidCC, cc)
			}
			lastVidCC = cc
			haveVidCC = true
			if afc == 3 {
				if p[4] == 0 {
					sawOneByteStuff = true
				} else if p[5]&0x40 != 0 {
					sawRAI = true
				}
			}
		default:
			t.Fatalf("unexpected PID %#x", pid)
		}
	}
	if patCount != 1 || pmtCount != 1 || vidCount < 4 {
		t.Fatalf("unexpected packet counts: pat=%d pmt=%d vid=%d", patCount, pmtCount, vidCount)
	}
	if !sawRAI {
		t.Fatal("expected random_access_indicator on IDR video TS packet")
	}
	if !sawOneByteStuff {
		t.Fatal("expected 1-byte adaptation-field stuffing packet (af_len=0)")
	}
}

func buildSyntheticSPS(id uint32) []byte {
	ue := byte(0x80)
	if id == 1 {
		ue = 0x40
	}
	return []byte{0x67, 0x42, 0xE0, 0x1F, ue, 0xAA}
}

func buildSyntheticPPS(ppsID, spsID uint32) []byte {
	var bits []uint8
	appendUE := func(v uint32) {
		if v == 0 {
			bits = append(bits, 1)
			return
		}
		bits = append(bits, 0, 1, uint8(v-1))
	}
	appendUE(ppsID)
	appendUE(spsID)
	var b byte
	for i, bit := range bits {
		b |= bit << (7 - i)
	}
	return []byte{0x68, b, 0xBB}
}

func buildSyntheticSlice(idr bool, ppsID uint32, body byte) []byte {
	hdr := byte(0x41)
	if idr {
		hdr = 0x65
	}
	ue := byte(0xE0)
	if ppsID == 1 {
		ue = 0xD0
	}
	return []byte{hdr, ue, body}
}

func makeSTAPA(nals ...[]byte) []byte {
	out := []byte{0x78}
	for _, n := range nals {
		var sz [2]byte
		binary.BigEndian.PutUint16(sz[:], uint16(len(n)))
		out = append(out, sz[:]...)
		out = append(out, n...)
	}
	return out
}

func TestH264AssemblerReorderSTAPAFUAAndWraps(t *testing.T) {
	var losses atomic.Int32
	asm := newH264Assembler(func() { losses.Add(1) })
	now := time.Now()

	sps := buildSyntheticSPS(0)
	pps := buildSyntheticPPS(0, 0)
	idr := buildSyntheticSlice(true, 0, 0x11)
	pSlice := append(buildSyntheticSlice(false, 0, 0x22), 0x33, 0x44, 0x55, 0x66)

	pktIDR := &rtp.Packet{
		Header: rtp.Header{
			SequenceNumber: 0xFFFE,
			Timestamp:      0xFFFFFF00,
			SSRC:           0x1234,
			PayloadType:    96,
			Marker:         true,
		},
		Payload: makeSTAPA(sps, pps, idr),
	}
	fuInd := (pSlice[0] & 0xE0) | 28
	origType := pSlice[0] & 0x1F
	pktFU1 := &rtp.Packet{
		Header: rtp.Header{
			SequenceNumber: 0xFFFF,
			Timestamp:      0x00000B00,
			SSRC:           0x1234,
			PayloadType:    96,
			Marker:         false,
		},
		Payload: append([]byte{fuInd, 0x80 | origType}, pSlice[1:4]...),
	}
	pktFU2 := &rtp.Packet{
		Header: rtp.Header{
			SequenceNumber: 0x0000,
			Timestamp:      0x00000B00,
			SSRC:           0x1234,
			PayloadType:    96,
			Marker:         true,
		},
		Payload: append([]byte{fuInd, 0x40 | origType}, pSlice[4:]...),
	}
	pktOutlier := &rtp.Packet{
		Header: rtp.Header{
			SequenceNumber: 0x2000,
			Timestamp:      0x00000B00,
			SSRC:           0x1234,
			PayloadType:    96,
		},
		Payload: idr,
	}

	aus1 := asm.Push(pktIDR, now)
	if len(aus1) != 1 || !aus1[0].keyframe || aus1[0].pts90 != 0 {
		t.Fatalf("unexpected IDR AU: %+v", aus1)
	}
	if !bytes.HasPrefix(aus1[0].annexB, h264DefaultAUD) {
		t.Fatal("expected AUD prepended to IDR AU")
	}
	if got := asm.Push(pktIDR, now); len(got) != 0 {
		t.Fatalf("expected nil on duplicate packet, got %d", len(got))
	}
	if got := asm.Push(pktOutlier, now); len(got) != 0 {
		t.Fatalf("expected nil on isolated far-ahead outlier, got %d", len(got))
	}
	if got := asm.Push(pktFU2, now); len(got) != 0 {
		t.Fatalf("expected FU2 buffered until FU1 arrives, got %d", len(got))
	}
	if !asm.HasPending() {
		t.Fatal("expected HasPending() == true while FU2 is buffered")
	}
	aus2 := asm.Push(pktFU1, now.Add(5*time.Millisecond))
	if len(aus2) != 1 || aus2[0].keyframe {
		t.Fatalf("expected 1 non-keyframe P AU after FU reassembly, got %+v", aus2)
	}
	if aus2[0].pts90 != 3072 {
		t.Fatalf("unwrapped pts90 = %d, want 3072 across uint32 wrap", aus2[0].pts90)
	}
	if !bytes.Contains(aus2[0].annexB, pSlice) {
		t.Fatal("reassembled FU-A payload does not contain original P-slice bytes")
	}
	if losses.Load() != 0 {
		t.Fatalf("unexpected loss callbacks: %d", losses.Load())
	}
}

func TestH264AssemblerStrictRFC6184AndParamSetChain(t *testing.T) {
	var losses atomic.Int32
	asm := newH264Assembler(func() { losses.Add(1) })
	sps0, pps0 := buildSyntheticSPS(0), buildSyntheticPPS(0, 0)
	sps1, pps1 := buildSyntheticSPS(1), buildSyntheticPPS(1, 1)

	fmtp := "profile-level-id=42e01f; sprop-parameter-sets=" +
		base64.StdEncoding.EncodeToString(sps0) + "," +
		base64.StdEncoding.EncodeToString(pps0)
	asm.SeedFromFMTP(fmtp)

	now := time.Now()
	// 1. IDR referencing missing PPS ID 1 MUST be rejected (must NOT fall back to sps0/pps0!).
	idr1 := buildSyntheticSlice(true, 1, 0x77)
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 1, Timestamp: 100, SSRC: 1, PayloadType: 96, Marker: true},
		Payload: idr1,
	}, now); len(got) != 0 {
		t.Fatalf("expected IDR with unknown PPS ID 1 rejected, got %d", len(got))
	}

	// 2. Malformed STAP-A containing valid sps1 followed by nested STAP-A (type 24) MUST NOT cache sps1.
	badSTAP := makeSTAPA(sps1, []byte{0x78, 0x00, 0x01, 0x65})
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 2, Timestamp: 200, SSRC: 1, PayloadType: 96, Marker: true},
		Payload: badSTAP,
	}, now); len(got) != 0 {
		t.Fatalf("expected malformed STAP-A rejected, got %d", len(got))
	}
	if _, ok := asm.spsByID[1]; ok {
		t.Fatal("malformed STAP-A prematurely cached sps1 before validating all entries")
	}

	// 3b. Multi-slice IDR where slice 1 references known PPS 0 and slice 2 references unknown PPS 1 MUST be rejected.
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 3, Timestamp: 250, SSRC: 1, PayloadType: 96, Marker: true},
		Payload: makeSTAPA(buildSyntheticSlice(true, 0, 0x01), buildSyntheticSlice(true, 1, 0x02)),
	}, now); len(got) != 0 {
		t.Fatalf("expected multi-slice IDR with unknown second slice PPS rejected, got %d", len(got))
	}

	// 3c. Seed pps1 (referencing sps1) + send in-band sps1 with AUD + idr1 -> strict AUD, SPS1, PPS1, IDR1 order!
	asm.cacheParamSet(pps1)
	aud := []byte{0x09, 0x10}
	aus := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 4, Timestamp: 300, SSRC: 1, PayloadType: 96, Marker: true},
		Payload: makeSTAPA(aud, sps1, idr1),
	}, now)
	if len(aus) != 1 || !aus[0].keyframe {
		t.Fatalf("expected 1 valid IDR AU, got %+v", aus)
	}
	want := append(append([]byte(nil), annexBStartCode...), bytes.Join([][]byte{aud, sps1, pps1, idr1}, annexBStartCode)...)
	if !bytes.Equal(aus[0].annexB, want) {
		t.Fatalf("AU ordering mismatch:\n got: %x\nwant: %x", aus[0].annexB, want)
	}

	// 4. Reject RFC 6184 violations: FU-A with S&&E=1, R=1, header-only VCL, NRI mismatch on continuation.
	// S&&E=1
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 5, Timestamp: 400, SSRC: 1, PayloadType: 96, Marker: true},
		Payload: []byte{0x7C, 0xC5, 0xE0, 0x11},
	}, now); len(got) != 0 {
		t.Fatal("accepted illegal FU-A with both S and E bits set")
	}
	// R=1
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 6, Timestamp: 500, SSRC: 1, PayloadType: 96, Marker: false},
		Payload: []byte{0x7C, 0xA5, 0xE0, 0x11},
	}, now); len(got) != 0 {
		t.Fatal("accepted illegal FU-A with reserved R bit set")
	}
	// Header-only IDR (1 byte)
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 7, Timestamp: 600, SSRC: 1, PayloadType: 96, Marker: true},
		Payload: []byte{0x65},
	}, now); len(got) != 0 {
		t.Fatal("accepted header-only 1-byte IDR NAL")
	}
	// FU-A start followed by continuation with mismatched NRI
	_ = asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 8, Timestamp: 700, SSRC: 1, PayloadType: 96, Marker: false},
		Payload: []byte{0x7C, 0x85, 0xE0},
	}, now)
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 9, Timestamp: 700, SSRC: 1, PayloadType: 96, Marker: true},
		Payload: []byte{0x5C, 0x45, 0x11}, // NRI changed 0x60 -> 0x40
	}, now); len(got) != 0 {
		t.Fatal("accepted FU-A continuation with mismatched NRI")
	}

	// 5. Sustained large discontinuity (> 1024 ahead) resynchronizes after h264FarResyncStreak contiguous packets.
	baseSeq := uint16(5000)
	for i := 0; i < h264FarResyncStreak-1; i++ {
		_ = asm.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: baseSeq + uint16(i), Timestamp: 9000 + uint32(i*3000), SSRC: 1, PayloadType: 96, Marker: true},
			Payload: buildSyntheticSlice(false, 0, byte(i)),
		}, now)
	}
	resyncAUs := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: baseSeq + h264FarResyncStreak - 1, Timestamp: 30000, SSRC: 1, PayloadType: 96, Marker: true},
		Payload: makeSTAPA(sps0, pps0, buildSyntheticSlice(true, 0, 0x99)),
	}, now)
	if len(resyncAUs) != 1 || !resyncAUs[0].keyframe {
		t.Fatalf("expected resynchronized IDR after sustained seq discontinuity, got %+v", resyncAUs)
	}

	// 6. SSRC switch MUST clear cached SPS/PPS so an IDR without in-band parameter sets is rejected.
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 1, Timestamp: 100, SSRC: 999, PayloadType: 96, Marker: true},
		Payload: buildSyntheticSlice(true, 0, 0x55),
	}, now); len(got) != 0 {
		t.Fatalf("SSRC switch reused stale SPS/PPS from prior SSRC: got %d AUs", len(got))
	}
}

func TestH264AssemblerLossRecoveryAndFlushExpired(t *testing.T) {
	var losses atomic.Int32
	asm := newH264Assembler(func() { losses.Add(1) })
	t0 := time.Now()
	sps, pps := buildSyntheticSPS(0), buildSyntheticPPS(0, 0)
	idr := buildSyntheticSlice(true, 0, 0x01)
	pSlice := buildSyntheticSlice(false, 0, 0x02)

	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 1, Timestamp: 100, SSRC: 7, PayloadType: 96, Marker: true},
		Payload: pSlice,
	}, t0); len(got) != 0 {
		t.Fatalf("expected P-slice suppressed before first IDR, got %d", len(got))
	}
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 2, Timestamp: 200, SSRC: 7, PayloadType: 96, Marker: true},
		Payload: makeSTAPA(sps, pps, idr),
	}, t0); len(got) != 1 {
		t.Fatalf("expected initial IDR emitted, got %d", len(got))
	}
	// Missing seq 3, seq 4 is recovery IDR buffered behind the gap.
	if got := asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 4, Timestamp: 400, SSRC: 7, PayloadType: 96, Marker: true},
		Payload: idr,
	}, t0); len(got) != 0 {
		t.Fatalf("expected seq 4 buffered waiting for seq 3, got %d", len(got))
	}
	aus := asm.FlushExpired(t0.Add(h264ReorderMaxDelay + time.Millisecond))
	if len(aus) != 1 || !aus[0].keyframe {
		t.Fatalf("expected recovery IDR flushed after reorder expiry, got %+v", aus)
	}
	if losses.Load() == 0 {
		t.Fatal("expected onLoss fired when FlushExpired skipped gap")
	}
}

func generateSingleIDRH264AUs(t *testing.T, ffPath string) []h264AccessUnit {
	t.Helper()
	cmd := exec.Command(ffPath,
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=15:duration=2",
		"-c:v", "libx264", "-threads", "1", "-preset", "ultrafast",
		"-g", "150", "-keyint_min", "150", "-sc_threshold", "0", "-bf", "0",
		"-x264-params", "sliced-threads=0:slices=1",
		"-f", "h264", "pipe:1",
	)
	h264Bytes, err := cmd.Output()
	if err != nil || len(h264Bytes) < 128 {
		t.Skipf("host ffmpeg could not generate libx264 stream: %v", err)
	}
	aus := splitAnnexBToAUs(h264Bytes)
	if len(aus) < 5 || !aus[0].keyframe {
		t.Fatalf("expected >=5 AUs starting with 1 IDR, got %d", len(aus))
	}
	for i := 1; i < len(aus); i++ {
		if aus[i].keyframe {
			t.Fatalf("test setup expected only 1 IDR, found another at AU %d", i)
		}
	}
	return aus
}

// TestWebRTCMPEGTSPipeDecodesSingleIDRRGBA verifies on all screen builds (including Spot) that our
// MPEG-TS muxer + video.OpenCameraPipe decodes Frame #1 promptly from a live OPEN pipe containing
// a single initial IDR followed by P-frames (without waiting for pipe EOF).
func TestWebRTCMPEGTSPipeDecodesSingleIDRRGBA(t *testing.T) {
	ffPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("system ffmpeg not installed on test host")
	}
	aus := generateSingleIDRH264AUs(t, ffPath)
	t.Cleanup(video.UseDecoderForTests(ffPath, []string{"PATH=/usr/bin:/bin"}))

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cam, err := video.OpenCameraPipe(ctx, pr, 160, 120, 160, 120, false)
	_ = pr.Close()
	if err != nil {
		_ = pw.Close()
		t.Fatalf("OpenCameraPipe failed: %v", err)
	}
	defer cam.Close()

	// Hold pw OPEN until Frame #1 arrives so pipe EOF can never mask probing delays.
	gotFrame1 := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer pw.Close()
		mux := newMPEGTSMuxer(pw)
		for i, au := range aus {
			if err := mux.WriteAccessUnit(au.annexB, int64(i)*6000, au.keyframe); err != nil {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		select {
		case <-gotFrame1:
		case <-ctx.Done():
		}
	}()

	start := time.Now()
	fr, err := cam.Next(4 * time.Second)
	close(gotFrame1)
	if err != nil {
		t.Fatalf("failed to decode RGBA frame #1 from open single-IDR MPEG-TS pipe: %v", err)
	}
	if fr.Bounds().Dx() != 160 || fr.Bounds().Dy() != 120 {
		t.Fatalf("decoded frame bounds = %v, want 160x120", fr.Bounds())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("RGBA frame #1 took too long (%v) on open pipe", elapsed)
	}
	for i := 0; i < 3; i++ {
		if _, err := cam.Next(2 * time.Second); err != nil {
			t.Fatalf("RGBA P-frame %d decode failed: %v", i+1, err)
		}
	}
	cancel()
	<-writerDone
}

func splitAnnexBNALs(raw []byte) [][]byte {
	var nals [][]byte
	for i := 0; i < len(raw); {
		scLen := 0
		if i+4 <= len(raw) && raw[i] == 0 && raw[i+1] == 0 && raw[i+2] == 0 && raw[i+3] == 1 {
			scLen = 4
		} else if i+3 <= len(raw) && raw[i] == 0 && raw[i+1] == 0 && raw[i+2] == 1 {
			scLen = 3
		}
		if scLen == 0 {
			i++
			continue
		}
		start := i + scLen
		next := len(raw)
		for j := start; j+2 < len(raw); j++ {
			if raw[j] == 0 && raw[j+1] == 0 && (raw[j+2] == 1 || (j+3 < len(raw) && raw[j+2] == 0 && raw[j+3] == 1)) {
				next = j
				break
			}
		}
		if next > start {
			nals = append(nals, raw[start:next])
		}
		i = next
	}
	return nals
}

func splitAnnexBToAUs(raw []byte) []h264AccessUnit {
	nals := splitAnnexBNALs(raw)
	var out []h264AccessUnit
	var cur []byte
	curKey := false
	curHasVCL := false
	flush := func() {
		if !curHasVCL {
			return
		}
		au := append(append([]byte(nil), h264DefaultAUD...), cur...)
		out = append(out, h264AccessUnit{annexB: au, keyframe: curKey})
		cur = cur[:0]
		curKey = false
		curHasVCL = false
	}
	for _, nal := range nals {
		nt := nal[0] & 0x1F
		if (nt == 7 || nt == 8 || nt == 6 || nt == 5 || nt == 1) && curHasVCL {
			flush()
		}
		cur = append(cur, annexBStartCode...)
		cur = append(cur, nal...)
		if nt == 5 {
			curKey = true
			curHasVCL = true
		} else if nt >= 1 && nt <= 4 {
			curHasVCL = true
		}
	}
	flush()
	return out
}

// TestWebRTCUndeclaredSSRCRealPeerConnection proves that our hardened Pion API accepts incoming
// H.264 RTP and fires OnTrack even when the remote SDP answer omits all a=ssrc declarations
// (common with RTSP-to-WebRTC gateways such as go2rtc).
func TestWebRTCUndeclaredSSRCRealPeerConnection(t *testing.T) {
	// Allow the in-process sender peer on the same host's LAN interface while keeping netguard's
	// loopback/link-local/multicast checks active.
	savedOwnIP := netguard.OwnIP
	netguard.OwnIP = func(net.IP) bool { return false }
	t.Cleanup(func() { netguard.OwnIP = savedOwnIP })

	recvME, err := newWebRTCMediaEngine(false)
	if err != nil {
		t.Fatal(err)
	}
	recvAPI, err := newHardenedWebRTCAPI(recvME)
	if err != nil {
		t.Fatal(err)
	}
	recvPC, err := recvAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer recvPC.GracefulClose()

	if _, err := recvPC.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatal(err)
	}

	gotRTP := make(chan struct{}, 1)
	recvPC.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if _, _, err := track.ReadRTP(); err == nil {
			select {
			case gotRTP <- struct{}{}:
			default:
			}
		}
	})

	sendPC, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer sendPC.GracefulClose()
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeH264,
		ClockRate: 90000,
	}, "video", "cam")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sendPC.AddTrack(track); err != nil {
		t.Fatal(err)
	}

	offer, err := recvPC.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gatherRecv := webrtc.GatheringCompletePromise(recvPC)
	if err := recvPC.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gatherRecv
	if err := sendPC.SetRemoteDescription(*recvPC.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	answer, err := sendPC.CreateAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gatherSend := webrtc.GatheringCompletePromise(sendPC)
	if err := sendPC.SetLocalDescription(answer); err != nil {
		t.Fatal(err)
	}
	<-gatherSend

	// Strip every a=ssrc line from the answer SDP to simulate a gateway omitting SSRC attributes.
	var stripped []string
	for _, line := range strings.Split(sendPC.LocalDescription().SDP, "\r\n") {
		if strings.HasPrefix(line, "a=ssrc:") || strings.HasPrefix(line, "a=ssrc-group:") {
			continue
		}
		stripped = append(stripped, line)
	}
	ansNoSSRC := webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  strings.Join(stripped, "\r\n"),
	}
	if err := recvPC.SetRemoteDescription(ansNoSSRC); err != nil {
		t.Fatalf("SetRemoteDescription without a=ssrc failed: %v", err)
	}

	// Send H.264 RTP packets until recvPC receives one via OnTrack.
	stopSend := make(chan struct{})
	defer close(stopSend)
	go func() {
		seq := uint16(1)
		tkr := time.NewTicker(20 * time.Millisecond)
		defer tkr.Stop()
		for {
			select {
			case <-stopSend:
				return
			case <-tkr.C:
				_ = track.WriteRTP(&rtp.Packet{
					Header: rtp.Header{
						Version:        2,
						PayloadType:    96,
						SequenceNumber: seq,
						Timestamp:      uint32(seq) * 3000,
						SSRC:           0xCAFEBABE,
						Marker:         true,
					},
					Payload: buildSyntheticSlice(true, 0, 0x55),
				})
				seq++
			}
		}
	}()

	select {
	case <-gotRTP:
	case <-time.After(3 * time.Second):
		t.Fatalf("OnTrack never received RTP when answer SDP omitted a=ssrc declarations (recv=%s send=%s)\nanswer:\n%s",
			recvPC.ConnectionState(), sendPC.ConnectionState(), ansNoSSRC.SDP)
	}
}

func TestWebRTCEarlyAudioCommitAndStartupBackpressure(t *testing.T) {
	// 1. Early audio must stay buffered in hub without publishing to audioSlot until commitAudio().
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newWebRTCAudioSlot("camera.doorbell", 1)
	hub := newWebRTCAudioHub()
	s := &webrtcCameraSession{
		entity:     "camera.doorbell",
		wantAudio:  true,
		ctx:        ctx,
		cancel:     cancel,
		auCh:       make(chan h264AccessUnit, webrtcAUQueueCap),
		audioSlot:  slot,
		videoReady: make(chan struct{}),
	}
	s.audioHub.Store(hub)

	// Simulate early decoded audio before video Frame #1 succeeds.
	hub.WritePCM(bytes.Repeat([]byte{0x10, 0x20, 0x30, 0x40}, 64))
	s.audioStateMu.Lock()
	s.audioReady = true
	s.audioStateMu.Unlock()
	if got := slot.waitHub(context.Background(), 30*time.Millisecond); got != nil {
		t.Fatal("early audio was published to audioSlot before video Frame #1 committed")
	}

	// Once video Frame #1 calls commitAudio(), audioSlot publishes hub immediately.
	s.commitAudio()
	if got := slot.waitHub(context.Background(), time.Second); got != hub {
		t.Fatal("commitAudio() did not publish buffered audio hub immediately")
	}
	hub.Close()

	// 2. Startup buffer keeps freshest IDR + P-frames without overflowing tiny auCh during shape wait,
	//    and steady-state enqueueAU backpressure drops dependent P-frames & enters recovery.
	asm := newH264Assembler(nil)
	s.needRecovery.Store(true)
	idr := h264AccessUnit{annexB: []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0xE0, 0x01}, pts90: 0, keyframe: true}
	p1 := h264AccessUnit{annexB: []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0xE0, 0x02}, pts90: 3000, keyframe: false}
	s.handleAssembledAU(idr, asm)
	for i := 0; i < 10; i++ {
		s.handleAssembledAU(p1, asm)
	}
	if s.needRecovery.Load() {
		t.Fatal("startup GOP of 11 small frames wrongly triggered recovery before writer started")
	}
	s.bufMu.Lock()
	s.writerStarted = true
	s.startupAUs = nil
	s.bufMu.Unlock()

	// Fill steady-state auCh completely, then deliver a multi-AU batch [P1, P2]:
	// P1 overflows and drains auCh, AND P2 MUST also be skipped instead of entering the emptied queue.
	for i := 0; i < cap(s.auCh); i++ {
		s.enqueueAU(p1, asm)
	}
	asm.needIDR = false
	s.deliverAUBatch([]h264AccessUnit{p1, p1}, asm)
	if !s.needRecovery.Load() || !asm.needIDR || len(s.auCh) != 0 {
		t.Fatalf("multi-AU [P1,P2] backpressure failed: needRec=%v asmNeedIDR=%v len=%d", s.needRecovery.Load(), asm.needIDR, len(s.auCh))
	}

	// Refill auCh, then deliver a multi-AU batch [P1, IDR2]:
	// P1 triggers recovery, IDR2 is retained cleanly, AND BOTH s.needRecovery and asm.needIDR clear in sync!
	s.needRecovery.Store(false)
	asm.needIDR = false
	for i := 0; i < cap(s.auCh); i++ {
		s.enqueueAU(p1, asm)
	}
	s.deliverAUBatch([]h264AccessUnit{p1, idr}, asm)
	if s.needRecovery.Load() || asm.needIDR || len(s.auCh) != 1 {
		t.Fatalf("multi-AU [P1,IDR2] recovery desynced: needRec=%v asmNeedIDR=%v len=%d", s.needRecovery.Load(), asm.needIDR, len(s.auCh))
	}

	// Real Push + FlushExpired two-gap interleaving:
	// seq 1 = initial IDR, seq 2 missing, seq 3 = IDR buffered, seq 4 missing, seq 5 = P-frame buffered.
	// FlushExpired emits IDR 3, then sees gap 4 and ends with asm.NeedIDR() == true.
	// deliverAUBatch MUST deliver IDR 3 AND preserve recovery on BOTH asm and s so P6 stays gated!
	s.drainAUQueue()
	s.needRecovery.Store(false)
	asm2 := newH264Assembler(nil)
	t0 := time.Now()
	sps, pps := buildSyntheticSPS(0), buildSyntheticPPS(0, 0)
	idrSlice := buildSyntheticSlice(true, 0, 0x10)
	pSlice := buildSyntheticSlice(false, 0, 0x20)

	// Unlock stream at seq 1.
	ausInit := asm2.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 1, Timestamp: 100, SSRC: 55, PayloadType: 96, Marker: true},
		Payload: makeSTAPA(sps, pps, idrSlice),
	}, t0)
	s.deliverAUBatch(ausInit, asm2)
	s.drainAUQueue()

	// Skip seq 2, buffer seq 3 (IDR), skip seq 4, buffer seq 5 (P-frame).
	_ = asm2.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 3, Timestamp: 300, SSRC: 55, PayloadType: 96, Marker: true},
		Payload: idrSlice,
	}, t0)
	_ = asm2.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 5, Timestamp: 500, SSRC: 55, PayloadType: 96, Marker: true},
		Payload: pSlice,
	}, t0)
	flushed := asm2.FlushExpired(t0.Add(h264ReorderMaxDelay + time.Millisecond))
	if len(flushed) != 1 || !flushed[0].keyframe || !asm2.NeedIDR() {
		t.Fatalf("expected FlushExpired to emit IDR 3 and finish in recovery: len=%d needIDR=%v", len(flushed), asm2.NeedIDR())
	}
	s.deliverAUBatch(flushed, asm2)
	if len(s.auCh) != 1 {
		t.Fatalf("expected IDR 3 queued, got len=%d", len(s.auCh))
	}
	if !asm2.NeedIDR() || !s.needRecovery.Load() {
		t.Fatalf("earlier IDR erased later gap loss: asmNeedIDR=%v sessNeedRec=%v", asm2.NeedIDR(), s.needRecovery.Load())
	}
	// Dependent P6 after gap 4 MUST be suppressed until a fresh recovery IDR arrives.
	p6 := asm2.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 6, Timestamp: 600, SSRC: 55, PayloadType: 96, Marker: true},
		Payload: pSlice,
	}, t0.Add(h264ReorderMaxDelay+2*time.Millisecond))
	if len(p6) != 0 {
		t.Fatalf("dependent P6 slipped past post-IDR gap recovery: got %d AUs", len(p6))
	}
}

func TestWebRTCAudioHubLiveEdgeReattachAndG711(t *testing.T) {
	hub := newWebRTCAudioHub()
	r1 := hub.OpenReader()
	if r1 == nil {
		t.Fatal("OpenReader returned nil on open hub")
	}

	_ = r1.SetReadDeadline(time.Now().Add(25 * time.Millisecond))
	buf := make([]byte, 64)
	if _, err := r1.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected ErrDeadlineExceeded, got %v", err)
	}
	_ = r1.SetReadDeadline(time.Time{})

	chunk := bytes.Repeat([]byte{0x12, 0x34, 0x56, 0x78}, 1024)
	for i := 0; i < 20; i++ {
		hub.WritePCM(chunk)
	}
	n, err := r1.Read(buf)
	if err != nil || n != len(buf) {
		t.Fatalf("r1 Read after overflow: n=%d err=%v", n, err)
	}

	if err := r1.Close(); err != nil {
		t.Fatalf("r1 Close: %v", err)
	}
	r2 := hub.OpenReader()
	if r2 == nil {
		t.Fatal("r2 OpenReader failed after r1 Close")
	}
	marker := []byte{0xAA, 0xBB, 0xCC, 0xDD}
	hub.WritePCM(marker)
	got := make([]byte, webrtcAudioRingSz)
	_ = r2.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	var acc []byte
	for {
		m, err := r2.Read(got)
		if m > 0 {
			acc = append(acc, got[:m]...)
		}
		if bytes.HasSuffix(acc, marker) {
			break
		}
		if err != nil {
			t.Fatalf("did not receive live marker on r2: err=%v len=%d", err, len(acc))
		}
	}

	hub.Close()
	_ = r2.SetReadDeadline(time.Time{})
	if _, err := r2.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after hub.Close, got %v", err)
	}
	if hub.OpenReader() != nil {
		t.Fatal("expected nil OpenReader on closed hub")
	}

	var prev int16 = 0
	mono := make([]byte, 4)
	binary.LittleEndian.PutUint16(mono[0:2], 600)
	binary.LittleEndian.PutUint16(mono[2:4], 1200)
	stereo := g711To48kStereo(mono, &prev, nil)
	if len(stereo) != 2*6*4 || prev != 1200 {
		t.Fatalf("g711To48kStereo len=%d prev=%d", len(stereo), prev)
	}
	l0 := int16(binary.LittleEndian.Uint16(stereo[0:2]))
	r0 := int16(binary.LittleEndian.Uint16(stereo[2:4]))
	if l0 != 100 || r0 != 100 {
		t.Fatalf("first stereo sample = (%d,%d), want (100,100)", l0, r0)
	}
}

func TestFilterLANICEServersAndSDPHelpers(t *testing.T) {
	in := []hass.WebRTCICEServer{
		{URLs: []string{
			"stun:stun.l.google.com:19302",
			"turn:1.1.1.1:3478",
			"stun:127.0.0.1:3478",
			"stun:169.254.1.10:3478",
			"stun:192.168.1.50:3478",
		}},
		{URLs: []string{"turn:10.0.0.5:3478?transport=tcp"}, Username: "u", Credential: "p"},
	}
	out := filterLANICEServers(in)
	if len(out) != 2 {
		t.Fatalf("filtered ICE servers = %d, want 2 (%+v)", len(out), out)
	}
	if len(out[0].URLs) != 1 || out[0].URLs[0] != "stun:192.168.1.50:3478" {
		t.Fatalf("unexpected first filtered server: %+v", out[0])
	}
	if len(out[1].URLs) != 1 || out[1].URLs[0] != "turn:10.0.0.5:3478?transport=tcp" {
		t.Fatalf("unexpected second filtered server: %+v", out[1])
	}

	sdp := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96 98\r\n" +
		"a=fmtp:96 packetization-mode=1;sprop-parameter-sets=AAAA,BBBB\r\n" +
		"a=fmtp:98 packetization-mode=1;sprop-parameter-sets=CCCC,DDDD\r\n"
	if got := extractH264SpropFromSDP(sdp, 98); got != "packetization-mode=1;sprop-parameter-sets=CCCC,DDDD" {
		t.Fatalf("extractH264SpropFromSDP(98) = %q", got)
	}
	// Must NOT borrow parameter sets from another PT when requested PT is absent.
	if got := extractH264SpropFromSDP(sdp, 100); got != "" {
		t.Fatalf("extractH264SpropFromSDP(100) borrowed cross-PT fmtp: %q", got)
	}

	if !sdpHasActiveRemoteAudio("v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendonly\r\n") {
		t.Fatal("expected active sendonly audio detected")
	}
	if sdpHasActiveRemoteAudio("v=0\r\nm=audio 0 UDP/TLS/RTP/SAVPF 111\r\na=sendonly\r\n") {
		t.Fatal("expected port-0 audio rejected")
	}
	if sdpHasActiveRemoteAudio("v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=inactive\r\n") {
		t.Fatal("expected inactive audio rejected")
	}
	if sdpHasActiveRemoteAudio("v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=sendonly\r\n") {
		t.Fatal("expected video-only SDP to report no active audio")
	}
	if !sdpHasActiveRemoteMedia("v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=sendonly\r\n", "video") {
		t.Fatal("expected active sendonly video detected")
	}
	if sdpHasActiveRemoteMedia("v=0\r\nm=video 0 UDP/TLS/RTP/SAVPF 96\r\na=inactive\r\n", "video") {
		t.Fatal("expected declined port-0/inactive video rejected")
	}

	// Sanitized failure logging must enforce a strict allowlist (never echoing server-controlled codes/messages).
	rawErr := &hass.CommandError{Command: "camera/webrtc/offer", Code: "Bearer secret123", Message: "secret token=xyz"}
	if got := sanitizeWebRTCReason(rawErr); got != "ha:remote_error" || strings.Contains(got, "Bearer") || strings.Contains(got, "secret") {
		t.Fatalf("sanitizeWebRTCReason leaked server code/message: %q", got)
	}
	knownErr := &hass.CommandError{Command: "camera/webrtc/offer", Code: "webrtc_not_supported", Message: "details"}
	if got := sanitizeWebRTCReason(knownErr); got != "ha:webrtc_not_supported" {
		t.Fatalf("sanitizeWebRTCReason rejected allowlisted code: %q", got)
	}

	// Candidate metadata size cap must reject oversized SDPMid / UsernameFragment and account for metadata bytes.
	bigMid := strings.Repeat("m", webrtcCandMaxMetaBytes+1)
	if _, ok := webrtcCandSize("candidate:1 1 UDP 1 192.168.1.2 5000 typ host", &bigMid, nil); ok {
		t.Fatal("webrtcCandSize accepted oversized SDPMid")
	}
	okMid, okUfrag := "video0", "ufrag1234"
	sz, ok := webrtcCandSize("candidate:1", &okMid, &okUfrag)
	if !ok || sz < len("candidate:1")+len(okMid)+len(okUfrag) {
		t.Fatalf("webrtcCandSize undercounted candidate metadata: sz=%d ok=%v", sz, ok)
	}
}

func TestWebRTCRoutingFallbackCooldownDecouplingAndLazySound(t *testing.T) {
	if !cameraStreamHere {
		t.Skip("camera streams disabled on this build tag")
	}
	prevOpen, prevURL, prevCan, prevInst, prevShape, prevSnap, prevSound :=
		openCameraWebRTC, cameraStreamURL, canStream, videoInstalled, shapeWait, cameraSnapshot, soundSources
	t.Cleanup(func() {
		openCameraWebRTC, cameraStreamURL, canStream, videoInstalled, shapeWait, cameraSnapshot, soundSources =
			prevOpen, prevURL, prevCan, prevInst, prevShape, prevSnap, prevSound
		for _, e := range []string{"camera.webrtc_fallback", "camera.webrtc_cancel", "camera.webrtc_rtsp", "camera.webrtc_decoupled"} {
			webrtcFailedStreams.Lock()
			delete(webrtcFailedStreams.at, e)
			webrtcFailedStreams.Unlock()
			failedStreams.Lock()
			delete(failedStreams.at, e)
			failedStreams.Unlock()
		}
	})
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	canStream = func(string) bool { return true }
	videoInstalled = func() bool { return true }
	shapeWait = 10 * time.Millisecond
	cameraSnapshot = func(_ *Feature, _ string) (*image.RGBA, error) {
		return image.NewRGBA(image.Rect(0, 0, 160, 120)), nil
	}

	// 1. Unsupported WebRTC must fall straight through to HLS WITHOUT tainting failedStreams before HLS runs.
	var webrtcCalls, hlsCalls atomic.Int32
	var hlsSawCleanLegacyCooldown atomic.Bool
	openCameraWebRTC = func(context.Context, string) (webrtcSignaler, hass.WebRTCClientConfig, error) {
		webrtcCalls.Add(1)
		return nil, hass.WebRTCClientConfig{}, errors.New("unknown_command")
	}
	cameraStreamURL = func(_ context.Context, entity string) (string, error) {
		hlsCalls.Add(1)
		hlsSawCleanLegacyCooldown.Store(!streamFailedLately(entity))
		return "", errors.New("stop after reaching HLS fallback")
	}
	f := &Feature{}
	f.cam = CameraView{Entity: "camera.webrtc_fallback", Until: time.Now().Add(time.Minute), span: time.Minute, gen: 1}
	slot := f.registerWebRTCAudioSlotLocked("camera.webrtc_fallback", 1)
	done := f.streamFrames(context.Background(), "camera.webrtc_fallback", 1, true, slot)
	f.loops.Wait()
	if done {
		t.Fatal("expected false after HLS mock returned error")
	}
	if webrtcCalls.Load() != 1 || hlsCalls.Load() != 1 {
		t.Fatalf("calls webrtc=%d hls=%d, want 1 and 1", webrtcCalls.Load(), hlsCalls.Load())
	}
	if !hlsSawCleanLegacyCooldown.Load() {
		t.Fatal("WebRTC failure tainted legacy failedStreams before HLS fallback ran")
	}
	if !webrtcFailedLately("camera.webrtc_fallback") {
		t.Fatal("expected WebRTC cooldown recorded after unsupported error")
	}
	if slot.waitHub(context.Background(), time.Second) != nil {
		t.Fatal("expected audioSlot failed after WebRTC fallback")
	}

	// 2. Legacy HLS cooldown must NOT suppress WebRTC retry once WebRTC's own cooldown is clear.
	failedStreams.Lock()
	failedStreams.at["camera.webrtc_decoupled"] = time.Now()
	failedStreams.Unlock()
	webrtcCalls.Store(0)
	hlsCalls.Store(0)
	fDec := &Feature{}
	fDec.cam = CameraView{Entity: "camera.webrtc_decoupled", Until: time.Now().Add(time.Minute), span: time.Minute, gen: 1}
	_ = fDec.streamFrames(context.Background(), "camera.webrtc_decoupled", 1, false, nil)
	fDec.loops.Wait()
	if webrtcCalls.Load() != 1 || hlsCalls.Load() != 0 {
		t.Fatalf("expected WebRTC attempted despite HLS cooldown and HLS skipped: webrtc=%d hls=%d", webrtcCalls.Load(), hlsCalls.Load())
	}

	// 3. Configured direct RTSP address must skip WebRTC completely.
	if err := config.Set().Security().TalkBack(true); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().TalkBack().SaveWithPictures("u", nil, nil, map[string]string{"camera.webrtc_rtsp": "rtsp://192.0.2.10/sub"}); err != nil {
		t.Fatal(err)
	}
	webrtcCalls.Store(0)
	f2 := &Feature{}
	f2.cam = CameraView{Entity: "camera.webrtc_rtsp", Until: time.Now().Add(time.Minute), span: time.Minute, gen: 1}
	_ = f2.streamFrames(context.Background(), "camera.webrtc_rtsp", 1, false, nil)
	f2.loops.Wait()
	if webrtcCalls.Load() != 0 {
		t.Fatalf("WebRTC was called %d times for a camera with direct RTSP configured", webrtcCalls.Load())
	}

	// 4. Canceling view during WebRTC open leaks zero goroutines and does not taint WebRTC cooldown.
	entered := make(chan struct{})
	var enterOnce sync.Once
	openCameraWebRTC = func(ctx context.Context, _ string) (webrtcSignaler, hass.WebRTCClientConfig, error) {
		enterOnce.Do(func() { close(entered) })
		<-ctx.Done()
		return nil, hass.WebRTCClientConfig{}, ctx.Err()
	}
	f3 := &Feature{}
	f3.cam = CameraView{Entity: "camera.webrtc_cancel", Until: time.Now().Add(time.Minute), span: time.Minute, gen: 1}
	slot3 := f3.registerWebRTCAudioSlotLocked("camera.webrtc_cancel", 1)
	ctx3, cancel3 := context.WithCancel(context.Background())
	resCh := make(chan bool, 1)
	go func() {
		resCh <- f3.streamFrames(ctx3, "camera.webrtc_cancel", 1, true, slot3)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		cancel3()
		t.Fatal("openCameraWebRTC not entered")
	}
	cancel3()
	select {
	case <-resCh:
	case <-time.After(2 * time.Second):
		t.Fatal("streamFrames did not exit after cancel during WebRTC open")
	}
	f3.loops.Wait()
	if webrtcFailedLately("camera.webrtc_cancel") {
		t.Fatal("user-canceled view must not record WebRTC cooldown")
	}
	if slot3.waitHub(context.Background(), time.Second) != nil {
		t.Fatal("expected audioSlot failed after canceled WebRTC open")
	}

	// 5. Lazy soundSources: when WebRTC audio answers askCameraSound, soundSources must NEVER be called.
	fake := fakeOverFor(t)
	fake.player.Answer = func(tk media.OverToken, open func(context.Context) (io.ReadCloser, error)) bool { return true }
	env := fake.env()
	env.call = func(string, string) error { t.Error("unexpected HA play_stream fallback"); return nil }
	var legacySoundCalls atomic.Int32
	soundSources = func(string) []func(context.Context) (io.ReadCloser, error) {
		legacySoundCalls.Add(1)
		return nil
	}
	f4 := &Feature{}
	t.Cleanup(func() { endView(f4) })
	tk := viewWithSound(f4, "camera.lazy_sound", env)
	f4.mu.Lock()
	f4.cam.gen = 7
	f4.camSoundGen = 7
	slot4 := f4.registerWebRTCAudioSlotLocked("camera.lazy_sound", 7)
	f4.mu.Unlock()
	hub4 := newWebRTCAudioHub()
	defer hub4.Close()
	hub4.WritePCM(bytes.Repeat([]byte{0x01, 0x02, 0x03, 0x04}, 32))
	slot4.setHub(hub4)

	f4.askCameraSound("camera.lazy_sound", tk, env)
	if legacySoundCalls.Load() != 0 {
		t.Fatalf("soundSources was evaluated %d times despite ready WebRTC audio", legacySoundCalls.Load())
	}
}

func TestWebRTCConcurrentShutdownAndMidStreamAudioRecovery(t *testing.T) {
	// 1. Concurrent goRun() callbacks racing Close() must never panic or leak goroutines under -race.
	for iter := 0; iter < 16; iter++ {
		ctx, cancel := context.WithCancel(context.Background())
		s := &webrtcCameraSession{
			entity:     "camera.shutdown_race",
			ctx:        ctx,
			cancel:     cancel,
			auCh:       make(chan h264AccessUnit, webrtcAUQueueCap),
			videoReady: make(chan struct{}),
		}
		var cbWG sync.WaitGroup
		for j := 0; j < 8; j++ {
			cbWG.Add(1)
			go func() {
				defer cbWG.Done()
				s.goRun(func() {
					<-s.ctx.Done()
				})
			}()
		}
		s.Close()
		cbWG.Wait()
	}

	// 2a. Mid-stream WebRTC loss AFTER acceptWebRTCSound triggers exactly one fallback ask
	//     preserving muted state (a second markWebRTCAudioLost is a no-op).
	fake := fakeOverFor(t)
	var fallbackCalls atomic.Int32
	fake.player.Answer = func(tk media.OverToken, open func(context.Context) (io.ReadCloser, error)) bool { return false }
	prevOver, prevCall := over, playStream
	over = fake.player
	playStream = func(string, string) error {
		fallbackCalls.Add(1)
		return nil
	}
	t.Cleanup(func() { over, playStream = prevOver, prevCall })

	prevSound := soundSources
	var legacySoundCalls atomic.Int32
	soundSources = func(string) []func(context.Context) (io.ReadCloser, error) {
		legacySoundCalls.Add(1)
		return nil
	}
	t.Cleanup(func() { soundSources = prevSound })

	f := &Feature{}
	t.Cleanup(func() { endView(f) })
	env := thisDevice()
	tk := viewWithSound(f, "camera.door_drop", env)
	f.mu.Lock()
	f.cam.gen = 9
	f.camSoundGen = 9
	f.camMuted = true
	slotA := f.registerWebRTCAudioSlotLocked("camera.door_drop", 9)
	f.mu.Unlock()

	f.acceptWebRTCSound("camera.door_drop", tk, slotA)
	f.markWebRTCAudioLost(slotA)
	f.markWebRTCAudioLost(slotA) // second loss (e.g. video teardown after audio track exit) must NOT double-trigger
	deadline := time.Now().Add(2 * time.Second)
	for fallbackCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fallbackCalls.Load() != 1 {
		t.Fatalf("fallback HA audio calls = %d, want 1", fallbackCalls.Load())
	}
	newTk := soundToken(f)
	if newTk == tk {
		t.Fatal("markWebRTCAudioLost did not allocate a fresh fallback token")
	}
	fake.mu.Lock()
	wasMuted := fake.muted[newTk]
	fake.mu.Unlock()
	if !wasMuted {
		t.Fatal("markWebRTCAudioLost did not preserve muted state on fallback token")
	}

	// 2b. Interleaving where markWebRTCAudioLost fires BEFORE acceptWebRTCSound (race between
	//     OpenReader and Answer) MUST STILL trigger exactly-once fallback recovery!
	fRace := &Feature{}
	t.Cleanup(func() { endView(fRace) })
	tkRace := viewWithSound(fRace, "camera.door_race", env)
	fRace.mu.Lock()
	fRace.cam.gen = 11
	fRace.camSoundGen = 11
	slotRace := fRace.registerWebRTCAudioSlotLocked("camera.door_race", 11)
	fRace.mu.Unlock()

	fRace.markWebRTCAudioLost(slotRace)
	fRace.acceptWebRTCSound("camera.door_race", tkRace, slotRace)
	deadline = time.Now().Add(2 * time.Second)
	for fallbackCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fallbackCalls.Load() != 2 {
		t.Fatalf("loss-before-accept race missed fallback recovery: calls=%d, want 2", fallbackCalls.Load())
	}

	// 2c. Dismissing a view BEFORE watchCameraSound runs must prevent askCameraSound from
	//     launching legacy soundSources or camera.play_stream after slot.fail() wakes it.
	fDismiss := &Feature{}
	t.Cleanup(func() { endView(fDismiss) })
	tkDis := viewWithSound(fDismiss, "camera.dismissed", env)
	fDismiss.mu.Lock()
	fDismiss.cam.gen = 12
	fDismiss.camSoundGen = 12
	slotDis := fDismiss.registerWebRTCAudioSlotLocked("camera.dismissed", 12)
	fDismiss.mu.Unlock()
	legacyBefore := legacySoundCalls.Load()
	callsBefore := fallbackCalls.Load()
	// Dismiss view immediately (setting Until=zero and failing slot), BEFORE watchCameraSound ticks.
	fDismiss.HideCamera()
	_ = slotDis
	fDismiss.askCameraSound("camera.dismissed", tkDis, env)
	if legacySoundCalls.Load() != legacyBefore || fallbackCalls.Load() != callsBefore {
		t.Fatalf("dismissed view launched fallback audio: legacy=%d->%d calls=%d->%d",
			legacyBefore, legacySoundCalls.Load(), callsBefore, fallbackCalls.Load())
	}

	// 2d. Watcher MUST stop active audio when a view is dismissed OR when the same entity reopens
	//     under a newer generation.
	fGen := &Feature{}
	t.Cleanup(func() { endView(fGen) })
	tkGen := viewWithSound(fGen, "camera.reopen", env)
	fGen.mu.Lock()
	fGen.cam.gen = 20
	fGen.camSoundGen = 20
	// Simulate same entity reopened under a newer view generation (gen 21).
	fGen.cam.gen = 21
	fGen.mu.Unlock()
	fGen.watchCameraSound("camera.reopen", tkGen, env)
	if !fake.wasStopped(tkGen) {
		t.Fatal("watcher did not stop prior generation's sound when same entity reopened")
	}
}

func TestParseSPSDimensionsRealFFmpeg(t *testing.T) {
	ffPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("system ffmpeg not installed on test host")
	}
	cases := []struct {
		name      string
		w, h      int
		profile   string
		extra     []string
		wantBT709 bool
		wantFull  bool
	}{
		{"640x360_baseline", 640, 360, "baseline", []string{"-pix_fmt", "yuv420p", "-colorspace", "bt470bg", "-color_range", "tv"}, false, false},
		{"1920x1080_main_cropped", 1920, 1080, "main", []string{"-pix_fmt", "yuv420p", "-colorspace", "bt709", "-color_range", "tv"}, true, false},
		{"2560x1440_high_full", 2560, 1440, "high", []string{"-pix_fmt", "yuvj420p", "-colorspace", "bt470bg", "-color_range", "pc"}, false, true},
		{"3840x2160_high_4k_cropped", 3840, 2160, "high", []string{"-pix_fmt", "yuv420p", "-colorspace", "bt709", "-color_range", "pc"}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{
				"-hide_banner", "-loglevel", "error",
				"-f", "lavfi", "-i", "color=c=black:s=" + strings.Split(tc.name, "_")[0] + ":r=10:d=0.2",
				"-frames:v", "1", "-c:v", "libx264", "-preset", "ultrafast",
				"-profile:v", tc.profile,
			}
			args = append(args, tc.extra...)
			args = append(args, "-f", "h264", "pipe:1")
			cmd := exec.Command(ffPath, args...)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("ffmpeg encode %s failed: %v", tc.name, err)
			}
			var sps []byte
			for _, nal := range splitAnnexBNALs(out) {
				if len(nal) > 0 && nal[0]&0x1F == 7 {
					sps = nal
					break
				}
			}
			if len(sps) == 0 {
				t.Fatalf("no SPS found in ffmpeg output for %s", tc.name)
			}
			info, ok := parseSPSInfo(sps)
			if !ok || info.w != tc.w || info.h != tc.h || info.bt709 != tc.wantBT709 || info.fullRange != tc.wantFull {
				t.Fatalf("parseSPSInfo(%s) = (%+v, %v), want ({w:%d h:%d bt709:%v fullRange:%v}, true)",
					tc.name, info, ok, tc.w, tc.h, tc.wantBT709, tc.wantFull)
			}
		})
	}

	// Malformed or truncated SPS must fail closed without panicking.
	for _, bad := range [][]byte{
		nil,
		{0x67},
		{0x67, 0x64, 0x00, 0x28},
		{0xE7, 0x64, 0x00, 0x28, 0xAC, 0xD9}, // forbidden_zero_bit set
		{0x68, 0xEE, 0x3C, 0x80, 0x00},       // PPS, not SPS
	} {
		if w, h, ok := parseSPSDimensions(bad); ok {
			t.Fatalf("parseSPSDimensions(%x) unexpectedly succeeded: %dx%d", bad, w, h)
		}
	}
}

func TestH264AssemblerHighBitrateIDRBurstReorder(t *testing.T) {
	// Simulate a 260-packet 2K/4K FU-A IDR burst where packet #1 is dropped initially, packets
	// #2..#260 arrive in 5 ms, and packet #1 arrives via NACK retransmission 25 ms later.
	var losses int
	asm := newH264Assembler(func() { losses++ })
	t0 := time.Unix(1700000000, 0)

	// Valid Baseline 1920x1080 SPS (profile=66, level=40, sps_id=0, 120x68 mbs, crop_bottom=4 -> 1080).
	sps := buildSyntheticSPS(0)
	pps := buildSyntheticPPS(0, 0)

	// Send SPS+PPS in seq 1..2.
	asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 1, Timestamp: 9000, SSRC: 77, PayloadType: 96},
		Payload: sps,
	}, t0)
	asm.Push(&rtp.Packet{
		Header:  rtp.Header{SequenceNumber: 2, Timestamp: 9000, SSRC: 77, PayloadType: 96},
		Payload: pps,
	}, t0)

	const totalFrags = 260
	makeFU := func(idx int) *rtp.Packet {
		hdr := byte(5) // IDR
		if idx == 0 {
			hdr |= 0x80 // S
		}
		if idx == totalFrags-1 {
			hdr |= 0x40 // E
		}
		pay := make([]byte, 2+1200)
		pay[0] = 0x60 | 28 // NRI=3, FU-A
		pay[1] = hdr
		if idx == 0 {
			// Valid slice header for pps_id=0: first_mb=0 (1), slice_type=2 (011), pps_id=0 (1) -> 10111000
			pay[2] = 0xB8
		}
		return &rtp.Packet{
			Header: rtp.Header{
				SequenceNumber: uint16(3 + idx),
				Timestamp:      9000,
				SSRC:           77,
				PayloadType:    96,
				Marker:         idx == totalFrags-1,
			},
			Payload: pay,
		}
	}

	// Deliver frags 1..259 first (missing frag 0 = seq 3) over 5 ms.
	for i := 1; i < totalFrags; i++ {
		if aus := asm.Push(makeFU(i), t0.Add(time.Duration(i)*20*time.Microsecond)); len(aus) != 0 {
			t.Fatalf("unexpected AU before missing frag 0 arrived at i=%d", i)
		}
	}
	if losses != 0 {
		t.Fatalf("high-bitrate 260-pkt burst prematurely triggered gap loss (%d)", losses)
	}
	st := asm.Stats()
	if st.MaxPending != totalFrags-1 || st.Gaps != 0 {
		t.Fatalf("unexpected pending stats: maxPending=%d gaps=%d, want %d / 0", st.MaxPending, st.Gaps, totalFrags-1)
	}
	exp, ok := asm.NextExpiry()
	if !ok || exp.Sub(t0) < h264ReorderMaxDelay || exp.Sub(t0) > h264ReorderMaxDelay+time.Millisecond {
		t.Fatalf("NextExpiry() = (%v, %v), want ~%v after t0", exp.Sub(t0), ok, h264ReorderMaxDelay)
	}

	// Retransmitted frag 0 arrives 25 ms later (well within 150 ms reorder delay): complete IDR emits!
	aus := asm.Push(makeFU(0), t0.Add(25*time.Millisecond))
	if len(aus) != 1 || !aus[0].keyframe {
		t.Fatalf("expected 1 assembled keyframe AU after NACK recovery, got %d", len(aus))
	}
	if asm.NeedIDR() || asm.HasPending() {
		t.Fatalf("assembler should be synced after IDR emission: needIDR=%v pending=%v", asm.NeedIDR(), asm.HasPending())
	}
	if asm.Stats().IDRsSeen != 1 {
		t.Fatalf("IDRsSeen = %d, want 1", asm.Stats().IDRsSeen)
	}
}

func TestUDPRecvBufNet(t *testing.T) {
	n, err := newUDPRecvBufNet(webrtcUDPRecvBuf)
	if err != nil {
		t.Fatalf("newUDPRecvBufNet: %v", err)
	}
	uc, err := n.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer uc.Close()

	pc, err := n.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()

	dc, err := n.DialUDP("udp4", nil, uc.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer dc.Close()
}

func TestWebRTCPassiveTCPDetectionAndDetachAudioSlot(t *testing.T) {
	if !isPassiveTCPCandidate("candidate:1 1 tcp 1518280447 192.0.2.10 8555 typ host tcptype passive") {
		t.Fatal("failed to detect trickled passive TCP candidate")
	}
	if !isPassiveTCPCandidate("a=candidate:2 1 TCP 1518280447 192.0.2.10 8555 typ host tcptype passive generation 0") {
		t.Fatal("failed to detect SDP a=candidate passive TCP line")
	}
	if isPassiveTCPCandidate("candidate:3 1 udp 2122260223 192.0.2.10 8555 typ host") {
		t.Fatal("UDP candidate misclassified as passive TCP")
	}
	if isPassiveTCPCandidate("candidate:4 1 tcp 1518280447 192.0.2.10 9 typ host tcptype active") {
		t.Fatal("active TCP candidate misclassified as passive TCP")
	}

	sdp := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n" +
		"a=candidate:1 1 udp 2122260223 192.0.2.10 8555 typ host\r\n" +
		"a=candidate:2 1 tcp 1518280447 192.0.2.10 8555 typ host tcptype passive\r\n"
	if got := countPassiveTCPCandidatesInSDP(sdp); got != 1 {
		t.Fatalf("countPassiveTCPCandidatesInSDP = %d, want 1", got)
	}

	// Detaching an uncommitted audioSlot before Pass 1 Close() must leave audioSlot open so
	// Pass 2 (ICE-TCP retry) can publish its audio hub cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	slot := newWebRTCAudioSlot("camera.clear_tcp", 1)
	s := &webrtcCameraSession{
		entity:     "camera.clear_tcp",
		wantAudio:  true,
		ctx:        ctx,
		cancel:     cancel,
		auCh:       make(chan h264AccessUnit, webrtcAUQueueCap),
		audioSlot:  slot,
		videoReady: make(chan struct{}),
	}
	s.detachAudioSlot()
	s.setFatal("udp_loss_retry_tcp")
	s.Close()

	hub := newWebRTCAudioHub()
	defer hub.Close()
	slot.setHub(hub)
	if got := slot.waitHub(context.Background(), time.Second); got != hub {
		t.Fatalf("detached audioSlot was prematurely failed by Pass 1 teardown (got=%v)", got)
	}

	// Verify FirstGap records the sequence distance of the first unrecovered gap.
	asm := newH264Assembler(nil)
	t0 := time.Unix(1700000000, 0)
	asm.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 10, Timestamp: 100, SSRC: 1, PayloadType: 96}, Payload: []byte{0x41, 0x9A}}, t0)
	asm.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 14, Timestamp: 200, SSRC: 1, PayloadType: 96}, Payload: []byte{0x41, 0x9A}}, t0)
	asm.FlushExpired(t0.Add(h264ReorderMaxDelay + time.Millisecond))
	if st := asm.Stats(); st.Gaps != 1 || st.FirstGap != 3 {
		t.Fatalf("gap stats = {gaps:%d firstGap:%d}, want {1, 3}", st.Gaps, st.FirstGap)
	}
}
