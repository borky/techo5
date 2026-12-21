//go:build !dot && !panel

package home

import (
	"encoding/base64"
	"encoding/binary"
	"strings"
	"time"

	"github.com/pion/rtp"
)

const (
	h264ReorderMaxPkts   = 512
	h264ReorderMaxWindow = 1024
	h264ReorderMaxDelay  = 150 * time.Millisecond
	h264FarResyncStreak  = 4
	h264MaxAUSize        = 2 << 20 // 2 MiB cap per assembled access unit
	h264MaxParamSetSize  = 4 << 10
	h264MaxParamSets     = 8
)

var (
	annexBStartCode = []byte{0x00, 0x00, 0x00, 0x01}
	h264DefaultAUD  = []byte{0x00, 0x00, 0x00, 0x01, 0x09, 0xF0}
)

// h264AccessUnit is one complete, validated Annex-B H.264 access unit ready for MPEG-TS muxing.
type h264AccessUnit struct {
	annexB    []byte
	pts90     int64
	keyframe  bool
	srcW      int
	srcH      int
	bt709     bool
	fullRange bool
}

type h264SPSInfo struct {
	w         int
	h         int
	bt709     bool
	fullRange bool
}

// h264AssemblerStats records non-sensitive drop/recovery counters for diagnosing WebRTC startup.
type h264AssemblerStats struct {
	Gaps       uint64
	FirstGap   uint64
	FUAborts   uint64
	BadNAL     uint64
	IDRsSeen   uint64
	IDRNoParam uint64
	AUTooBig   uint64
	MaxPending int
}

type queuedRTP struct {
	pkt *rtp.Packet
	at  time.Time
}

type ppsEntry struct {
	spsID uint32
	raw   []byte
}

// h264Assembler performs bounded RTP sequence reordering, strict RFC 6184 depacketization
// (single-NAL, STAP-A, FU-A with explicit S/E, R-bit, NRI/type, and sequence-contiguity
// validation), strict SPS/PPS ID chain caching (with optional SDP sprop-parameter-sets seeding),
// extended 90 kHz timestamp unwrapping, and IDR recovery gating.
type h264Assembler struct {
	// Reorder state
	inited  bool
	nextSeq uint16
	ssrc    uint32
	pt      uint8
	pending map[uint16]queuedRTP

	// Sustained large-discontinuity resync tracker (ignores single outlier packets while allowing
	// recovery if a real stream jumps > h264ReorderMaxWindow sequences without changing SSRC).
	farStreak  int
	farLastSeq uint16

	// FU-A reassembly state
	inFU       bool
	fuSeq      uint16
	fuTS       uint32
	fuNRI      byte
	fuOrigType byte
	fuBuf      []byte

	// Current access unit state
	hasCur    bool
	curTS     uint32
	curNALs   [][]byte
	curSize   int
	curBroken bool
	curIDR    bool
	curAUD    bool

	// Parameter set cache
	spsByID map[uint32][]byte
	ppsByID map[uint32]ppsEntry

	// IDR gate & 90 kHz timestamp unwrapping
	needIDR    bool
	hasEmitTS  bool
	lastEmitTS uint32
	extTS      int64

	stats  h264AssemblerStats
	onLoss func()
}

func newH264Assembler(onLoss func()) *h264Assembler {
	return &h264Assembler{
		pending: make(map[uint16]queuedRTP, 32),
		spsByID: make(map[uint32][]byte, 4),
		ppsByID: make(map[uint32]ppsEntry, 4),
		needIDR: true,
		onLoss:  onLoss,
	}
}

// HasPending reports whether packets are currently waiting in the reorder buffer behind a gap.
func (a *h264Assembler) HasPending() bool { return len(a.pending) > 0 }

// NextExpiry returns the deadline at which the oldest buffered packet will exceed h264ReorderMaxDelay.
func (a *h264Assembler) NextExpiry() (time.Time, bool) {
	if len(a.pending) == 0 {
		return time.Time{}, false
	}
	_, oldestAt, ok := a.oldestPending()
	if !ok {
		return time.Time{}, false
	}
	return oldestAt.Add(h264ReorderMaxDelay), true
}

// Stats returns a snapshot of non-sensitive assembler drop and recovery counters.
func (a *h264Assembler) Stats() h264AssemblerStats { return a.stats }

// SeedFromFMTP defensively parses RFC 6184 sprop-parameter-sets from an SDP fmtp line into the
// parameter-set cache as a compatibility fallback for streams that omit in-band SPS/PPS.
func (a *h264Assembler) SeedFromFMTP(fmtp string) {
	for _, part := range strings.Split(fmtp, ";") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "sprop-parameter-sets") {
			continue
		}
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" || len(tok) > h264MaxParamSetSize*2 {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(tok)
			if err != nil {
				raw, err = base64.RawStdEncoding.DecodeString(tok)
			}
			if err != nil || len(raw) == 0 || len(raw) > h264MaxParamSetSize {
				continue
			}
			if raw[0]&0x80 != 0 {
				continue
			}
			a.cacheParamSet(raw)
		}
	}
}

// Push accepts one RTP packet (ownership of pkt transfers to the assembler; caller must not mutate
// pkt afterward) and returns zero or more complete, decodable Annex-B access units.
func (a *h264Assembler) Push(pkt *rtp.Packet, now time.Time) []h264AccessUnit {
	if pkt == nil {
		return nil
	}
	if !a.inited {
		a.inited = true
		a.nextSeq = pkt.SequenceNumber
		a.ssrc = pkt.SSRC
		a.pt = pkt.PayloadType
	} else if pkt.SSRC != a.ssrc || pkt.PayloadType != a.pt {
		// Stream source or payload type switched mid-session: drop pending/in-progress state and
		// isolate parameter-set caches so old SPS/PPS cannot bleed into the new source/PT.
		clear(a.pending)
		clear(a.spsByID)
		clear(a.ppsByID)
		a.farStreak = 0
		a.resetInFlight()
		a.needIDR = true
		a.inited = true
		a.nextSeq = pkt.SequenceNumber
		a.ssrc = pkt.SSRC
		a.pt = pkt.PayloadType
		a.notifyLoss()
	}

	var out []h264AccessUnit
	seq := pkt.SequenceNumber
	if seq == a.nextSeq {
		a.farStreak = 0
		out = a.consumePacket(pkt, out)
		a.nextSeq++
		out = a.drainContiguous(out)
	} else if seqLess(seq, a.nextSeq) {
		// Duplicate or late packet behind the playout frontier: track sustained wrap/reset jumps,
		// otherwise discard isolated late packets safely.
		if uint16(a.nextSeq-seq) > h264ReorderMaxWindow {
			return a.handleFarPacket(pkt, out)
		}
		return nil
	} else if uint16(seq-a.nextSeq) > h264ReorderMaxWindow {
		// Isolated far-ahead outlier is discarded; sustained contiguous packets resynchronize cleanly.
		return a.handleFarPacket(pkt, out)
	} else {
		a.farStreak = 0
		if _, dup := a.pending[seq]; !dup {
			a.pending[seq] = queuedRTP{pkt: pkt, at: now}
			if len(a.pending) > a.stats.MaxPending {
				a.stats.MaxPending = len(a.pending)
			}
		}
	}

	// Enforce bounded reorder delay and packet cap by skipping unrecovered gaps.
	for len(a.pending) > 0 {
		oldestSeq, oldestAt, ok := a.oldestPending()
		if !ok {
			break
		}
		if len(a.pending) <= h264ReorderMaxPkts && now.Sub(oldestAt) < h264ReorderMaxDelay {
			break
		}
		// Unrecoverable gap between a.nextSeq and oldestSeq.
		if a.stats.FirstGap == 0 {
			a.stats.FirstGap = uint64(uint16(oldestSeq - a.nextSeq))
		}
		a.handleGap()
		a.nextSeq = oldestSeq
		out = a.drainContiguous(out)
	}
	return out
}

// handleFarPacket ignores isolated sequence outliers while allowing controlled resynchronization
// if h264FarResyncStreak consecutive packets arrive in a genuinely new sequence regime.
func (a *h264Assembler) handleFarPacket(pkt *rtp.Packet, out []h264AccessUnit) []h264AccessUnit {
	seq := pkt.SequenceNumber
	if a.farStreak > 0 && seq == a.farLastSeq+1 {
		a.farStreak++
	} else {
		a.farStreak = 1
	}
	a.farLastSeq = seq
	if a.farStreak < h264FarResyncStreak {
		return nil
	}
	clear(a.pending)
	a.farStreak = 0
	a.handleGap()
	a.nextSeq = seq
	out = a.consumePacket(pkt, out)
	a.nextSeq++
	return out
}

// FlushExpired advances past any reorder gap whose oldest buffered packet has exceeded the max
// reorder delay, allowing streams to recover even if RTP stops briefly right after a loss.
func (a *h264Assembler) FlushExpired(now time.Time) []h264AccessUnit {
	var out []h264AccessUnit
	for len(a.pending) > 0 {
		oldestSeq, oldestAt, ok := a.oldestPending()
		if !ok || now.Sub(oldestAt) < h264ReorderMaxDelay {
			break
		}
		if a.stats.FirstGap == 0 {
			a.stats.FirstGap = uint64(uint16(oldestSeq - a.nextSeq))
		}
		a.handleGap()
		a.nextSeq = oldestSeq
		out = a.drainContiguous(out)
	}
	return out
}

// NeedIDR reports whether the assembler is currently waiting for a clean recovery IDR.
func (a *h264Assembler) NeedIDR() bool {
	return a.needIDR
}

// ForceRecovery enters IDR-recovery mode (e.g. after downstream backpressure drops a queued AU).
func (a *h264Assembler) ForceRecovery() {
	a.needIDR = true
}

// ClearRecovery clears IDR-recovery mode when a clean keyframe from the current batch has been
// retained downstream and no subsequent loss occurred in the assembler.
func (a *h264Assembler) ClearRecovery() {
	a.needIDR = false
}

func seqLess(a, b uint16) bool { return int16(a-b) < 0 }

func (a *h264Assembler) oldestPending() (uint16, time.Time, bool) {
	var (
		bestSeq uint16
		bestAt  time.Time
		found   bool
	)
	for seq, q := range a.pending {
		if !found || seqLess(seq, bestSeq) {
			bestSeq, bestAt, found = seq, q.at, true
		}
	}
	return bestSeq, bestAt, found
}

func (a *h264Assembler) drainContiguous(out []h264AccessUnit) []h264AccessUnit {
	for {
		q, ok := a.pending[a.nextSeq]
		if !ok {
			break
		}
		delete(a.pending, a.nextSeq)
		out = a.consumePacket(q.pkt, out)
		a.nextSeq++
	}
	return out
}

func (a *h264Assembler) handleGap() {
	a.stats.Gaps++
	a.resetInFlight()
	a.needIDR = true
	a.notifyLoss()
}

func (a *h264Assembler) resetInFlight() {
	a.inFU = false
	a.fuBuf = a.fuBuf[:0]
	a.resetCurAU()
}

func (a *h264Assembler) resetCurAU() {
	a.hasCur = false
	a.curNALs = a.curNALs[:0]
	a.curSize = 0
	a.curBroken = false
	a.curIDR = false
	a.curAUD = false
}

func (a *h264Assembler) notifyLoss() {
	if a.onLoss != nil {
		a.onLoss()
	}
}

func validRawNAL(nal []byte) bool {
	if len(nal) == 0 || nal[0]&0x80 != 0 {
		return false
	}
	nt := nal[0] & 0x1F
	if nt == 0 || nt >= 24 {
		return false
	}
	// VCL slice NALs (types 1..5) must carry at least 1 byte of slice header after the NAL byte.
	if nt >= 1 && nt <= 5 && len(nal) < 2 {
		return false
	}
	return true
}

func (a *h264Assembler) consumePacket(pkt *rtp.Packet, out []h264AccessUnit) []h264AccessUnit {
	if len(pkt.Payload) == 0 {
		// Padding-only / keepalive RTP packet: sequence number already accounted for.
		return out
	}
	if a.hasCur && pkt.Timestamp != a.curTS {
		if a.inFU {
			// Timestamp changed while a fragmented NAL was still open: previous AU is truncated.
			a.curBroken = true
			a.inFU = false
			a.fuBuf = a.fuBuf[:0]
			a.needIDR = true
			a.notifyLoss()
		}
		out = a.flushCurAU(out)
	}
	if !a.hasCur {
		a.hasCur = true
		a.curTS = pkt.Timestamp
	}

	payload := pkt.Payload
	if payload[0]&0x80 != 0 {
		// Forbidden zero bit set on RTP H.264 NAL/indicator header.
		a.stats.BadNAL++
		a.abortFU()
		return out
	}
	nalType := payload[0] & 0x1F
	switch {
	case nalType >= 1 && nalType <= 23:
		if a.inFU {
			a.abortFU()
		}
		if !validRawNAL(payload) {
			a.stats.BadNAL++
			a.markBroken()
			break
		}
		a.addNAL(payload)
	case nalType == 24: // STAP-A
		if a.inFU {
			a.abortFU()
		}
		// Two-pass validation so a malformed trailing entry never commits earlier parameter sets.
		off := 1
		if off >= len(payload) {
			a.stats.BadNAL++
			a.markBroken()
			break
		}
		var nals [][]byte
		valid := true
		for off < len(payload) {
			if off+2 > len(payload) {
				valid = false
				break
			}
			n := int(binary.BigEndian.Uint16(payload[off : off+2]))
			off += 2
			if n <= 0 || off+n > len(payload) {
				valid = false
				break
			}
			inner := payload[off : off+n]
			if !validRawNAL(inner) {
				valid = false
				break
			}
			nals = append(nals, inner)
			off += n
		}
		if !valid || len(nals) == 0 {
			a.stats.BadNAL++
			a.markBroken()
			break
		}
		for _, inner := range nals {
			a.addNAL(inner)
		}
	case nalType == 28: // FU-A
		if len(payload) < 2 {
			a.abortFU()
			break
		}
		fuInd := payload[0]
		fuHdr := payload[1]
		isStart := fuHdr&0x80 != 0
		isEnd := fuHdr&0x40 != 0
		reserved := fuHdr&0x20 != 0
		origType := fuHdr & 0x1F
		nri := fuInd & 0xE0
		// RFC 6184 §5.8: S and E MUST NOT both be 1, R MUST be 0, and inner type must be 1..23.
		if (isStart && isEnd) || reserved || origType == 0 || origType >= 24 {
			a.abortFU()
			break
		}
		frag := payload[2:]
		if isStart {
			if a.inFU {
				a.abortFU()
			}
			rebuiltHdr := nri | origType
			if 1+len(frag) > h264MaxAUSize {
				a.stats.AUTooBig++
				a.markBroken()
				break
			}
			a.fuBuf = append(a.fuBuf[:0], rebuiltHdr)
			a.fuBuf = append(a.fuBuf, frag...)
			a.inFU = true
			a.fuSeq = pkt.SequenceNumber
			a.fuTS = pkt.Timestamp
			a.fuNRI = nri
			a.fuOrigType = origType
		} else {
			if !a.inFU || pkt.SequenceNumber != a.fuSeq+1 || pkt.Timestamp != a.fuTS ||
				nri != a.fuNRI || origType != a.fuOrigType {
				a.abortFU()
				break
			}
			if len(a.fuBuf)+len(frag) > h264MaxAUSize {
				a.stats.AUTooBig++
				a.abortFU()
				break
			}
			a.fuBuf = append(a.fuBuf, frag...)
			a.fuSeq = pkt.SequenceNumber
			if isEnd {
				a.inFU = false
				if !validRawNAL(a.fuBuf) {
					a.fuBuf = a.fuBuf[:0]
					a.stats.BadNAL++
					a.markBroken()
					break
				}
				a.addNAL(a.fuBuf)
				a.fuBuf = a.fuBuf[:0]
			}
		}
	default:
		// Unsupported packetization (e.g. STAP-B / MTAP / FU-B / reserved type 0/30/31).
		a.stats.BadNAL++
		a.abortFU()
	}

	if pkt.Marker && !a.inFU {
		out = a.flushCurAU(out)
	}
	return out
}

func (a *h264Assembler) abortFU() {
	a.stats.FUAborts++
	a.inFU = false
	a.fuBuf = a.fuBuf[:0]
	a.markBroken()
}

func (a *h264Assembler) markBroken() {
	a.curBroken = true
	a.needIDR = true
	a.notifyLoss()
}

func (a *h264Assembler) addNAL(nal []byte) {
	if !validRawNAL(nal) || a.curBroken {
		return
	}
	if a.curSize+len(nal)+len(annexBStartCode) > h264MaxAUSize {
		a.stats.AUTooBig++
		a.markBroken()
		return
	}
	cp := make([]byte, len(nal))
	copy(cp, nal)
	nt := cp[0] & 0x1F
	switch nt {
	case 5:
		a.curIDR = true
	case 7:
		a.cacheParamSet(cp)
	case 8:
		a.cacheParamSet(cp)
	case 9:
		a.curAUD = true
	}
	a.curNALs = append(a.curNALs, cp)
	a.curSize += len(cp) + len(annexBStartCode)
}

func (a *h264Assembler) flushCurAU(out []h264AccessUnit) []h264AccessUnit {
	if !a.hasCur {
		return out
	}
	defer a.resetCurAU()
	if a.curBroken || len(a.curNALs) == 0 {
		return out
	}
	// Check whether this AU contains any VCL slice (types 1..5). Standalone SPS/PPS packets are
	// already cached above and do not constitute a frame on their own.
	hasVCL := false
	var slicePPSIDs []uint32
	seenSlicePPS := map[uint32]bool{}
	allSlicesValid := true
	for _, nal := range a.curNALs {
		nt := nal[0] & 0x1F
		if nt >= 1 && nt <= 5 {
			hasVCL = true
			id, ok := parseSlicePPSID(nal)
			if !ok {
				allSlicesValid = false
				continue
			}
			if !seenSlicePPS[id] {
				seenSlicePPS[id] = true
				slicePPSIDs = append(slicePPSIDs, id)
			}
		}
	}
	if !hasVCL {
		return out
	}
	if a.needIDR && !a.curIDR {
		return out
	}

	// For keyframes, strictly verify the slice -> PPS -> SPS chain for EVERY VCL slice in the AU
	// and guarantee AUD -> SPS(s) -> PPS(s) -> remaining NALs ordering so an incomplete or
	// misordered parameter set never clears needIDR.
	var (
		injectSPSList [][]byte
		injectPPSList [][]byte
		dedupSPS      map[uint32]bool
		dedupPPS      map[uint32]bool
		spsInfo       h264SPSInfo
	)
	if a.curIDR {
		a.stats.IDRsSeen++
		if !allSlicesValid || len(slicePPSIDs) == 0 {
			a.stats.IDRNoParam++
			a.needIDR = true
			a.notifyLoss()
			return out
		}
		var (
			needSPSIDs []uint32
			needSPSMap = map[uint32][]byte{}
			needPPSMap = map[uint32]ppsEntry{}
		)
		for _, ppsID := range slicePPSIDs {
			pe, ok := a.ppsByID[ppsID]
			if !ok || len(pe.raw) == 0 {
				a.stats.IDRNoParam++
				a.needIDR = true
				a.notifyLoss()
				return out
			}
			sps, ok := a.spsByID[pe.spsID]
			if !ok || len(sps) == 0 {
				a.stats.IDRNoParam++
				a.needIDR = true
				a.notifyLoss()
				return out
			}
			if _, seen := needSPSMap[pe.spsID]; !seen {
				needSPSIDs = append(needSPSIDs, pe.spsID)
				needSPSMap[pe.spsID] = sps
			}
			needPPSMap[ppsID] = pe
		}
		if len(needSPSIDs) > 0 {
			if info, ok := parseSPSInfo(needSPSMap[needSPSIDs[0]]); ok {
				spsInfo = info
			}
		}
		// Verify whether every needed SPS and PPS is already present in-band before the first VCL
		// slice with each SPS preceding its referencing PPS.
		spsIdx := map[uint32]int{}
		ppsIdx := map[uint32]int{}
		firstVCL := -1
		for i, nal := range a.curNALs {
			nt := nal[0] & 0x1F
			switch nt {
			case 7:
				if id, ok := parseSPSID(nal); ok {
					if _, exists := spsIdx[id]; !exists {
						spsIdx[id] = i
					}
				}
			case 8:
				if id, _, ok := parsePPSIDs(nal); ok {
					if _, exists := ppsIdx[id]; !exists {
						ppsIdx[id] = i
					}
				}
			default:
				if nt >= 1 && nt <= 5 && firstVCL < 0 {
					firstVCL = i
				}
			}
		}
		inOrderInBand := true
		for _, ppsID := range slicePPSIDs {
			pe := needPPSMap[ppsID]
			si, sok := spsIdx[pe.spsID]
			pi, pok := ppsIdx[ppsID]
			if !sok || !pok || si >= pi || (firstVCL >= 0 && pi >= firstVCL) {
				inOrderInBand = false
				break
			}
		}
		if !inOrderInBand {
			dedupSPS = make(map[uint32]bool, len(needSPSIDs))
			dedupPPS = make(map[uint32]bool, len(slicePPSIDs))
			for _, sid := range needSPSIDs {
				dedupSPS[sid] = true
				injectSPSList = append(injectSPSList, needSPSMap[sid])
			}
			for _, pid := range slicePPSIDs {
				dedupPPS[pid] = true
				injectPPSList = append(injectPPSList, needPPSMap[pid].raw)
			}
		}
	}

	needLen := a.curSize + len(h264DefaultAUD)
	for _, s := range injectSPSList {
		needLen += len(annexBStartCode) + len(s)
	}
	for _, p := range injectPPSList {
		needLen += len(annexBStartCode) + len(p)
	}
	buf := make([]byte, 0, needLen)
	startIdx := 0
	if !a.curAUD {
		buf = append(buf, h264DefaultAUD...)
	} else if len(a.curNALs) > 0 && a.curNALs[0][0]&0x1F == 9 {
		// Keep an existing leading AUD first in the access unit per H.264 7.4.1.2.3 so injected
		// SPS/PPS stay inside this access unit rather than preceding the AUD.
		buf = append(buf, annexBStartCode...)
		buf = append(buf, a.curNALs[0]...)
		startIdx = 1
	}
	for _, s := range injectSPSList {
		buf = append(buf, annexBStartCode...)
		buf = append(buf, s...)
	}
	for _, p := range injectPPSList {
		buf = append(buf, annexBStartCode...)
		buf = append(buf, p...)
	}
	for _, nal := range a.curNALs[startIdx:] {
		if len(dedupSPS) > 0 || len(dedupPPS) > 0 {
			nt := nal[0] & 0x1F
			if nt == 7 {
				if id, ok := parseSPSID(nal); ok && dedupSPS[id] {
					continue
				}
			} else if nt == 8 {
				if id, _, ok := parsePPSIDs(nal); ok && dedupPPS[id] {
					continue
				}
			}
		}
		buf = append(buf, annexBStartCode...)
		buf = append(buf, nal...)
	}

	if !a.hasEmitTS {
		a.hasEmitTS = true
		a.lastEmitTS = a.curTS
		a.extTS = 0
	} else {
		delta := int64(int32(a.curTS - a.lastEmitTS))
		a.lastEmitTS = a.curTS
		a.extTS += delta
		if a.extTS < 0 {
			a.extTS = 0
		}
	}
	if a.curIDR {
		a.needIDR = false
	}
	return append(out, h264AccessUnit{
		annexB:    buf,
		pts90:     a.extTS,
		keyframe:  a.curIDR,
		srcW:      spsInfo.w,
		srcH:      spsInfo.h,
		bt709:     spsInfo.bt709,
		fullRange: spsInfo.fullRange,
	})
}

func (a *h264Assembler) cacheParamSet(nal []byte) {
	if len(nal) == 0 || len(nal) > h264MaxParamSetSize || nal[0]&0x80 != 0 {
		return
	}
	cp := make([]byte, len(nal))
	copy(cp, nal)
	switch cp[0] & 0x1F {
	case 7:
		if id, ok := parseSPSID(cp); ok {
			if len(a.spsByID) >= h264MaxParamSets {
				clear(a.spsByID)
			}
			a.spsByID[id] = cp
		}
	case 8:
		if ppsID, spsID, ok := parsePPSIDs(cp); ok {
			if len(a.ppsByID) >= h264MaxParamSets {
				clear(a.ppsByID)
			}
			a.ppsByID[ppsID] = ppsEntry{spsID: spsID, raw: cp}
		}
	}
}

// rbspHeader strips H.264 emulation-prevention bytes (00 00 03 -> 00 00) from the start of a NAL
// payload (after the 1-byte NAL header) into a small buffer for Exp-Golomb ID parsing.
func rbspHeader(nal []byte, maxBytes int) []byte {
	if len(nal) <= 1 {
		return nil
	}
	src := nal[1:]
	out := make([]byte, 0, min(len(src), maxBytes))
	zeros := 0
	for i := 0; i < len(src) && len(out) < maxBytes; i++ {
		b := src[i]
		if zeros == 2 && b == 0x03 {
			zeros = 0
			continue
		}
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, b)
	}
	return out
}

type bitReader struct {
	b   []byte
	pos int
}

func (r *bitReader) readBit() (uint32, bool) {
	if r.pos >= len(r.b)*8 {
		return 0, false
	}
	v := (r.b[r.pos>>3] >> uint(7-(r.pos&7))) & 1
	r.pos++
	return uint32(v), true
}

func (r *bitReader) readUE() (uint32, bool) {
	zeros := 0
	for {
		b, ok := r.readBit()
		if !ok {
			return 0, false
		}
		if b == 1 {
			break
		}
		zeros++
		if zeros > 24 {
			return 0, false
		}
	}
	var suffix uint32
	for i := 0; i < zeros; i++ {
		b, ok := r.readBit()
		if !ok {
			return 0, false
		}
		suffix = (suffix << 1) | b
	}
	return (uint32(1) << uint(zeros)) - 1 + suffix, true
}

func (r *bitReader) readBits(n int) (uint32, bool) {
	if n < 0 || n > 32 {
		return 0, false
	}
	var v uint32
	for i := 0; i < n; i++ {
		b, ok := r.readBit()
		if !ok {
			return 0, false
		}
		v = (v << 1) | b
	}
	return v, true
}

func (r *bitReader) readSE() (int32, bool) {
	u, ok := r.readUE()
	if !ok {
		return 0, false
	}
	if u&1 == 1 {
		return int32((u + 1) >> 1), true
	}
	return -int32(u >> 1), true
}

func isH264HighProfile(profileIDC byte) bool {
	switch profileIDC {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		return true
	default:
		return false
	}
}

// parseSPSDimensions decodes cropped display width and height from an H.264 SPS NAL unit per
// ISO/IEC 14496-10 §7.3.2.1.1 so the WebRTC decoder pipe can pick optimal threading before start.
func parseSPSDimensions(nal []byte) (int, int, bool) {
	info, ok := parseSPSInfo(nal)
	if !ok {
		return 0, 0, false
	}
	return info.w, info.h, true
}

// parseSPSInfo decodes cropped display dimensions plus VUI color matrix (BT.709 vs BT.601) and
// range (full vs limited) from an H.264 SPS NAL unit (ISO/IEC 14496-10 §7.3.2.1.1 & Annex E.1.1).
// Passing exact color flags to the GPU NV12 shader lets ffmpeg skip expensive CPU YUV range/matrix
// conversion on full-range IP cameras (yuvj420p), nearly doubling 4K decode throughput.
func parseSPSInfo(nal []byte) (h264SPSInfo, bool) {
	if len(nal) < 5 || nal[0]&0x80 != 0 || nal[0]&0x1F != 7 || len(nal) > h264MaxParamSetSize {
		return h264SPSInfo{}, false
	}
	rbsp := rbspHeader(nal, len(nal))
	if len(rbsp) < 4 {
		return h264SPSInfo{}, false
	}
	profileIDC := rbsp[0]
	br := bitReader{b: rbsp[3:]}
	if spsID, ok := br.readUE(); !ok || spsID > 31 {
		return h264SPSInfo{}, false
	}
	chromaFormatIDC := uint32(1)
	separateColourPlane := uint32(0)
	if isH264HighProfile(profileIDC) {
		var ok bool
		if chromaFormatIDC, ok = br.readUE(); !ok || chromaFormatIDC > 3 {
			return h264SPSInfo{}, false
		}
		if chromaFormatIDC == 3 {
			if separateColourPlane, ok = br.readBit(); !ok {
				return h264SPSInfo{}, false
			}
		}
		if _, ok = br.readUE(); !ok { // bit_depth_luma_minus8
			return h264SPSInfo{}, false
		}
		if _, ok = br.readUE(); !ok { // bit_depth_chroma_minus8
			return h264SPSInfo{}, false
		}
		if _, ok = br.readBit(); !ok { // qpprime_y_zero_transform_bypass_flag
			return h264SPSInfo{}, false
		}
		scalingPresent, ok := br.readBit()
		if !ok {
			return h264SPSInfo{}, false
		}
		if scalingPresent == 1 {
			nLists := 8
			if chromaFormatIDC == 3 {
				nLists = 12
			}
			for i := 0; i < nLists; i++ {
				present, ok := br.readBit()
				if !ok {
					return h264SPSInfo{}, false
				}
				if present == 1 {
					listSize := 16
					if i >= 6 {
						listSize = 64
					}
					lastScale, nextScale := int32(8), int32(8)
					for j := 0; j < listSize; j++ {
						if nextScale != 0 {
							delta, ok := br.readSE()
							if !ok {
								return h264SPSInfo{}, false
							}
							nextScale = (lastScale + delta + 256) % 256
						}
						if nextScale != 0 {
							lastScale = nextScale
						}
					}
				}
			}
		}
	}
	if _, ok := br.readUE(); !ok { // log2_max_frame_num_minus4
		return h264SPSInfo{}, false
	}
	pocType, ok := br.readUE()
	if !ok {
		return h264SPSInfo{}, false
	}
	switch pocType {
	case 0:
		if _, ok = br.readUE(); !ok { // log2_max_pic_order_cnt_lsb_minus4
			return h264SPSInfo{}, false
		}
	case 1:
		if _, ok = br.readBit(); !ok { // delta_pic_order_always_zero_flag
			return h264SPSInfo{}, false
		}
		if _, ok = br.readSE(); !ok { // offset_for_non_ref_pic
			return h264SPSInfo{}, false
		}
		if _, ok = br.readSE(); !ok { // offset_for_top_to_bottom_field
			return h264SPSInfo{}, false
		}
		nCycle, ok := br.readUE()
		if !ok || nCycle > 255 {
			return h264SPSInfo{}, false
		}
		for i := uint32(0); i < nCycle; i++ {
			if _, ok = br.readSE(); !ok {
				return h264SPSInfo{}, false
			}
		}
	case 2:
	default:
		return h264SPSInfo{}, false
	}
	if _, ok = br.readUE(); !ok { // max_num_ref_frames
		return h264SPSInfo{}, false
	}
	if _, ok = br.readBit(); !ok { // gaps_in_frame_num_value_allowed_flag
		return h264SPSInfo{}, false
	}
	wMbsMinus1, ok := br.readUE()
	if !ok || wMbsMinus1 > 1023 {
		return h264SPSInfo{}, false
	}
	hMapMinus1, ok := br.readUE()
	if !ok || hMapMinus1 > 1023 {
		return h264SPSInfo{}, false
	}
	frameMbsOnly, ok := br.readBit()
	if !ok {
		return h264SPSInfo{}, false
	}
	if frameMbsOnly == 0 {
		if _, ok = br.readBit(); !ok { // mb_adaptive_frame_field_flag
			return h264SPSInfo{}, false
		}
	}
	if _, ok = br.readBit(); !ok { // direct_8x8_inference_flag
		return h264SPSInfo{}, false
	}
	cropping, ok := br.readBit()
	if !ok {
		return h264SPSInfo{}, false
	}
	var cropL, cropR, cropT, cropB uint32
	if cropping == 1 {
		if cropL, ok = br.readUE(); !ok {
			return h264SPSInfo{}, false
		}
		if cropR, ok = br.readUE(); !ok {
			return h264SPSInfo{}, false
		}
		if cropT, ok = br.readUE(); !ok {
			return h264SPSInfo{}, false
		}
		if cropB, ok = br.readUE(); !ok {
			return h264SPSInfo{}, false
		}
	}
	w := int(wMbsMinus1+1) * 16
	h := int(hMapMinus1+1) * 16 * int(2-frameMbsOnly)
	if cropping == 1 {
		chromaArrayType := chromaFormatIDC
		if separateColourPlane == 1 {
			chromaArrayType = 0
		}
		var unitX, unitY int
		switch chromaArrayType {
		case 0:
			unitX, unitY = 1, int(2-frameMbsOnly)
		case 1:
			unitX, unitY = 2, 2*int(2-frameMbsOnly)
		case 2:
			unitX, unitY = 2, int(2-frameMbsOnly)
		case 3:
			unitX, unitY = 1, int(2-frameMbsOnly)
		}
		w -= int(cropL+cropR) * unitX
		h -= int(cropT+cropB) * unitY
	}
	if w <= 0 || h <= 0 || w > 16384 || h > 16384 {
		return h264SPSInfo{}, false
	}

	// Best-effort Annex E.1.1 VUI color signaling; default BT.709 for HD (>=720p) and limited range.
	info := h264SPSInfo{w: w, h: h, bt709: h >= 720, fullRange: false}
	if vuiPresent, ok := br.readBit(); ok && vuiPresent == 1 {
		if arPresent, ok := br.readBit(); ok {
			if arPresent == 1 {
				if arIDC, ok := br.readBits(8); ok && arIDC == 255 {
					_, _ = br.readBits(16) // sar_width
					_, _ = br.readBits(16) // sar_height
				}
			}
			if ovPresent, ok := br.readBit(); ok {
				if ovPresent == 1 {
					_, _ = br.readBit() // overscan_appropriate_flag
				}
				if vstPresent, ok := br.readBit(); ok && vstPresent == 1 {
					if _, ok := br.readBits(3); ok { // video_format
						if vfr, ok := br.readBit(); ok {
							info.fullRange = vfr == 1
							if cdPresent, ok := br.readBit(); ok && cdPresent == 1 {
								_, ok1 := br.readBits(8) // colour_primaries
								_, ok2 := br.readBits(8) // transfer_characteristics
								mat, ok3 := br.readBits(8)
								if ok1 && ok2 && ok3 {
									switch mat {
									case 1: // BT.709
										info.bt709 = true
									case 5, 6: // BT.470BG / SMPTE 170M (BT.601)
										info.bt709 = false
									}
								}
							}
						}
					}
				}
			}
		}
	}
	return info, true
}

func parseSPSID(nal []byte) (uint32, bool) {
	rbsp := rbspHeader(nal, 16)
	if len(rbsp) < 4 {
		return 0, false
	}
	// Bytes 0..2: profile_idc, constraint_set flags, level_idc. Next field is ue(v) seq_parameter_set_id.
	br := bitReader{b: rbsp[3:]}
	return br.readUE()
}

func parsePPSIDs(nal []byte) (ppsID, spsID uint32, ok bool) {
	rbsp := rbspHeader(nal, 16)
	if len(rbsp) == 0 {
		return 0, 0, false
	}
	br := bitReader{b: rbsp}
	ppsID, ok = br.readUE()
	if !ok {
		return 0, 0, false
	}
	spsID, ok = br.readUE()
	return ppsID, spsID, ok
}

func parseSlicePPSID(nal []byte) (uint32, bool) {
	rbsp := rbspHeader(nal, 16)
	if len(rbsp) == 0 {
		return 0, false
	}
	br := bitReader{b: rbsp}
	if _, ok := br.readUE(); !ok { // first_mb_in_slice
		return 0, false
	}
	if _, ok := br.readUE(); !ok { // slice_type
		return 0, false
	}
	return br.readUE() // pic_parameter_set_id
}
