//go:build !dot && !panel

package home

import "io"

// Minimal single-program MPEG-TS muxer for piping depacketized H.264 Annex-B access units into
// the existing sandboxed techo5-ffmpeg binary (-f mpegts -i pipe:0) without rebuilding rootfs.
const (
	tsPacketSize = 188
	tsSyncByte   = 0x47
	tsPIDPAT     = 0x0000
	tsPIDPMT     = 0x1000
	tsPIDVideo   = 0x0100
	tsStreamH264 = 0x1B
	tsPESVideoID = 0xE0
	tsPSIEvery   = 30 // resend PAT/PMT/PCR periodically during long GOPs
)

var mpegtsCRC32Table = func() [256]uint32 {
	const poly uint32 = 0x04C11DB7
	var t [256]uint32
	for i := 0; i < 256; i++ {
		c := uint32(i) << 24
		for j := 0; j < 8; j++ {
			if c&0x80000000 != 0 {
				c = (c << 1) ^ poly
			} else {
				c <<= 1
			}
		}
		t[i] = c
	}
	return t
}()

// mpegtsCRC32 computes the ISO/IEC 13818-1 MPEG-2 PSI CRC-32 (non-reflected poly 0x04C11DB7,
// initial value 0xFFFFFFFF, no final XOR). This differs from hash/crc32.IEEE.
func mpegtsCRC32(b []byte) uint32 {
	c := uint32(0xFFFFFFFF)
	for _, v := range b {
		c = (c << 8) ^ mpegtsCRC32Table[byte(c>>24)^v]
	}
	return c
}

type mpegtsMuxer struct {
	w        io.Writer
	ccPAT    byte
	ccPMT    byte
	ccVideo  byte
	frames   uint64
	sentPSI  bool
	writeBuf []byte
}

func newMPEGTSMuxer(w io.Writer) *mpegtsMuxer {
	return &mpegtsMuxer{w: w, writeBuf: make([]byte, 0, 64*tsPacketSize)}
}

// WriteAccessUnit wraps one complete Annex-B H.264 access unit (with 90 kHz extended pts90) into
// 188-byte MPEG-TS packets and flushes them in a single Write call.
func (m *mpegtsMuxer) WriteAccessUnit(annexB []byte, pts90 int64, keyframe bool) error {
	if len(annexB) == 0 {
		return nil
	}
	m.writeBuf = m.writeBuf[:0]
	needPSI := !m.sentPSI || keyframe || (m.frames%tsPSIEvery == 0)
	if needPSI {
		m.appendPAT()
		m.appendPMT()
		m.sentPSI = true
	}

	pts33 := uint64(pts90) & ((1 << 33) - 1)
	var pes [14]byte
	pes[0], pes[1], pes[2], pes[3] = 0x00, 0x00, 0x01, tsPESVideoID
	if pesLen := (len(pes) - 6) + len(annexB); pesLen <= 0xFFFF {
		pes[4] = byte(pesLen >> 8)
		pes[5] = byte(pesLen)
	} else {
		pes[4], pes[5] = 0x00, 0x00 // ISO/IEC 13818-1 unbounded video PES for >64 KiB AUs
	}
	pes[6] = 0x80 // '10' marker bits
	pes[7] = 0x80 // PTS present, DTS absent
	pes[8] = 0x05 // PES header data length
	pes[9] = byte(0x21 | ((pts33 >> 29) & 0x0E))
	pes[10] = byte((pts33 >> 22) & 0xFF)
	pes[11] = byte(0x01 | ((pts33 >> 14) & 0xFE))
	pes[12] = byte((pts33 >> 7) & 0xFF)
	pes[13] = byte(0x01 | ((pts33 << 1) & 0xFE))

	// Emit the PES header + Annex-B payload across 188-byte TS packets without copying annexB twice.
	total := len(pes) + len(annexB)
	offset := 0
	first := true
	for offset < total {
		var pkt [tsPacketSize]byte
		pkt[0] = tsSyncByte
		pkt[1] = byte((tsPIDVideo >> 8) & 0x1F)
		if first {
			pkt[1] |= 0x40 // payload_unit_start_indicator
		}
		pkt[2] = byte(tsPIDVideo & 0xFF)

		rem := total - offset
		if first && needPSI {
			// Include adaptation field with 6-byte PCR (and random_access_indicator on IDR).
			const minAF = 8 // 1 len + 1 flags + 6 PCR
			maxPay := tsPacketSize - 4 - minAF
			pay := min(rem, maxPay)
			extraStuff := maxPay - pay
			pkt[3] = 0x30 | (m.ccVideo & 0x0F)
			pkt[4] = byte(7 + extraStuff)
			flags := byte(0x10) // PCR_flag
			if keyframe {
				flags |= 0x40 // random_access_indicator
			}
			pkt[5] = flags
			// PCR = pts33 * 300 (base = pts33, ext = 0).
			pkt[6] = byte(pts33 >> 25)
			pkt[7] = byte(pts33 >> 17)
			pkt[8] = byte(pts33 >> 9)
			pkt[9] = byte(pts33 >> 1)
			pkt[10] = byte(((pts33 & 1) << 7) | 0x7E)
			pkt[11] = 0x00
			for i := 0; i < extraStuff; i++ {
				pkt[12+i] = 0xFF
			}
			copyPESPayload(pkt[12+extraStuff:], pes[:], annexB, offset, pay)
			offset += pay
		} else if rem < tsPacketSize-4 {
			stuff := (tsPacketSize - 4) - rem
			pkt[3] = 0x30 | (m.ccVideo & 0x0F)
			if stuff == 1 {
				pkt[4] = 0x00
			} else {
				pkt[4] = byte(stuff - 1)
				pkt[5] = 0x00
				for i := 6; i < 4+stuff; i++ {
					pkt[i] = 0xFF
				}
			}
			copyPESPayload(pkt[4+stuff:], pes[:], annexB, offset, rem)
			offset += rem
		} else {
			pkt[3] = 0x10 | (m.ccVideo & 0x0F)
			copyPESPayload(pkt[4:], pes[:], annexB, offset, tsPacketSize-4)
			offset += tsPacketSize - 4
		}
		m.ccVideo = (m.ccVideo + 1) & 0x0F
		m.writeBuf = append(m.writeBuf, pkt[:]...)
		first = false
	}

	m.frames++
	_, err := m.w.Write(m.writeBuf)
	return err
}

func copyPESPayload(dst, pes, annexB []byte, off, n int) {
	written := 0
	if off < len(pes) {
		take := min(n, len(pes)-off)
		copy(dst[:take], pes[off:off+take])
		written += take
		off += take
	}
	if written < n {
		boff := off - len(pes)
		copy(dst[written:n], annexB[boff:boff+(n-written)])
	}
}

func (m *mpegtsMuxer) appendPAT() {
	var pkt [tsPacketSize]byte
	for i := range pkt {
		pkt[i] = 0xFF
	}
	pkt[0] = tsSyncByte
	pkt[1] = 0x40 | byte((tsPIDPAT>>8)&0x1F)
	pkt[2] = byte(tsPIDPAT & 0xFF)
	pkt[3] = 0x10 | (m.ccPAT & 0x0F)
	m.ccPAT = (m.ccPAT + 1) & 0x0F
	pkt[4] = 0x00 // pointer_field

	sec := pkt[5:17]
	sec[0] = 0x00 // table_id = PAT
	sec[1] = 0xB0 // section_syntax_indicator=1, section_length high=0
	sec[2] = 0x0D // section_length = 13 (9 header+entry + 4 CRC)
	sec[3], sec[4] = 0x00, 0x01
	sec[5] = 0xC1 // version 0, current_next=1
	sec[6] = 0x00
	sec[7] = 0x00
	sec[8], sec[9] = 0x00, 0x01 // program_number = 1
	sec[10] = 0xE0 | byte((tsPIDPMT>>8)&0x1F)
	sec[11] = byte(tsPIDPMT & 0xFF)
	crc := mpegtsCRC32(sec)
	pkt[17] = byte(crc >> 24)
	pkt[18] = byte(crc >> 16)
	pkt[19] = byte(crc >> 8)
	pkt[20] = byte(crc)
	m.writeBuf = append(m.writeBuf, pkt[:]...)
}

func (m *mpegtsMuxer) appendPMT() {
	var pkt [tsPacketSize]byte
	for i := range pkt {
		pkt[i] = 0xFF
	}
	pkt[0] = tsSyncByte
	pkt[1] = 0x40 | byte((tsPIDPMT>>8)&0x1F)
	pkt[2] = byte(tsPIDPMT & 0xFF)
	pkt[3] = 0x10 | (m.ccPMT & 0x0F)
	m.ccPMT = (m.ccPMT + 1) & 0x0F
	pkt[4] = 0x00 // pointer_field

	sec := pkt[5:22]
	sec[0] = 0x02 // table_id = PMT
	sec[1] = 0xB0 // section_syntax_indicator=1
	sec[2] = 0x12 // section_length = 18 (9 fixed + 5 stream + 4 CRC)
	sec[3], sec[4] = 0x00, 0x01
	sec[5] = 0xC1 // version 0, current_next=1
	sec[6] = 0x00
	sec[7] = 0x00
	sec[8] = 0xE0 | byte((tsPIDVideo>>8)&0x1F) // PCR_PID = video PID
	sec[9] = byte(tsPIDVideo & 0xFF)
	sec[10], sec[11] = 0xF0, 0x00 // program_info_length = 0
	sec[12] = tsStreamH264        // stream_type = H.264
	sec[13] = 0xE0 | byte((tsPIDVideo>>8)&0x1F)
	sec[14] = byte(tsPIDVideo & 0xFF)
	sec[15], sec[16] = 0xF0, 0x00 // ES_info_length = 0
	crc := mpegtsCRC32(sec)
	pkt[22] = byte(crc >> 24)
	pkt[23] = byte(crc >> 16)
	pkt[24] = byte(crc >> 8)
	pkt[25] = byte(crc)
	m.writeBuf = append(m.writeBuf, pkt[:]...)
}
