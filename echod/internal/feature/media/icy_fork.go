package media

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// StreamMeta is inline track metadata carried by a live radio stream (SHOUTcast/Icecast ICY
// StreamTitle).
type StreamMeta struct {
	Title  string
	Artist string
}

// Empty reports whether neither title nor artist is populated.
func (m StreamMeta) Empty() bool { return m.Title == "" && m.Artist == "" }

const (
	// minICYMetaInt rejects hostile tiny intervals (such as Icy-MetaInt: 1) that would interleave
	// metadata every few bytes; real SHOUTcast/Icecast servers use 8192–32768 bytes.
	minICYMetaInt = 256
	// maxICYMetaInt caps an ICY metadata interval at 1 MiB to ignore bogus headers.
	maxICYMetaInt = 1 << 20
	// icyMinEmit limits StreamMeta notifications to at most once per second while coalescing so
	// the latest title is always delivered once the window passes.
	icyMinEmit = time.Second
)

// parseICYMetaInt parses an Icy-MetaInt response header value.
// Returns (0, nil) when the header is absent, (n, nil) when valid, or an error when a server
// advertises an unsupported/hostile interval (e.g. < 256 bytes, where audio bytes would be
// corrupted if we ignored the header).
func parseICYMetaInt(v string) (int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, nil
	}
	if n < minICYMetaInt || n > maxICYMetaInt {
		return 0, fmt.Errorf("invalid Icy-MetaInt %d", n)
	}
	return n, nil
}

// icyReader strips inline SHOUTcast/Icecast metadata blocks interleaved every metaint audio bytes
// and reports rate-limited StreamTitle updates to onMeta without extra goroutines or per-block
// allocations.
type icyReader struct {
	r          io.Reader
	metaint    int
	rem        int
	onMeta     func(StreamMeta)
	minEmit    time.Duration
	now        func() time.Time
	hasEmitted bool
	emitted    StreamMeta
	lastEmitAt time.Time
	hasPending bool
	pending    StreamMeta
	metaBuf    []byte
}

func newICYReader(r io.Reader, metaint int, onMeta func(StreamMeta)) *icyReader {
	return &icyReader{
		r:       r,
		metaint: metaint,
		rem:     metaint,
		onMeta:  onMeta,
		minEmit: icyMinEmit,
		now:     time.Now,
	}
}

func (ir *icyReader) maybeFlushPending() {
	if !ir.hasPending || ir.onMeta == nil {
		return
	}
	now := ir.now()
	if ir.hasEmitted && ir.minEmit > 0 && now.Sub(ir.lastEmitAt) < ir.minEmit {
		return
	}
	m := ir.pending
	ir.hasPending = false
	if ir.hasEmitted && m == ir.emitted {
		return
	}
	ir.hasEmitted = true
	ir.emitted = m
	ir.lastEmitAt = now
	ir.onMeta(m)
}

func (ir *icyReader) recordMeta(m StreamMeta) {
	if ir.onMeta == nil {
		return
	}
	if ir.hasEmitted && m == ir.emitted && !ir.hasPending {
		return
	}
	now := ir.now()
	if !ir.hasEmitted || ir.minEmit <= 0 || now.Sub(ir.lastEmitAt) >= ir.minEmit {
		ir.hasPending = false
		if ir.hasEmitted && m == ir.emitted {
			return
		}
		ir.hasEmitted = true
		ir.emitted = m
		ir.lastEmitAt = now
		ir.onMeta(m)
		return
	}
	ir.hasPending = true
	ir.pending = m
}

func (ir *icyReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for ir.rem == 0 {
		var lenByte [1]byte
		if _, err := io.ReadFull(ir.r, lenByte[:]); err != nil {
			ir.maybeFlushPending()
			return 0, err
		}
		if n := int(lenByte[0]) * 16; n > 0 {
			if cap(ir.metaBuf) < n {
				ir.metaBuf = make([]byte, n)
			}
			buf := ir.metaBuf[:n]
			if _, err := io.ReadFull(ir.r, buf); err != nil {
				ir.maybeFlushPending()
				return 0, err
			}
			if m, ok := parseICYMeta(buf); ok {
				ir.recordMeta(m)
			}
		}
		ir.rem = ir.metaint
	}
	ir.maybeFlushPending()
	want := min(len(p), ir.rem)
	n, err := ir.r.Read(p[:want])
	ir.rem -= n
	return n, err
}

// parseICYMeta extracts StreamTitle from raw ICY metadata bytes (e.g.
// "StreamTitle='Artist - Song';StreamUrl=”;\x00..."). Searching is performed directly on the raw
// bytes with an ASCII case-insensitive match so invalid UTF-8 or Latin-1 bytes before StreamTitle
// can never shift byte offsets or panic. Embedded apostrophes such as
// "Guns N' Roses - Sweet Child O' Mine" are preserved by terminating on "';" or a trailing "'".
// Non-UTF-8 titles are decoded as Windows-1252, which is common on SHOUTcast servers.
func parseICYMeta(raw []byte) (StreamMeta, bool) {
	for len(raw) > 0 && raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}
	const key = "streamtitle='"
	idx := indexFoldASCII(raw, key)
	if idx < 0 {
		return StreamMeta{}, false
	}
	rest := raw[idx+len(key):]
	end := indexBytes(rest, "';")
	if end < 0 {
		for i := len(rest) - 1; i >= 0; i-- {
			if rest[i] == '\'' {
				end = i
				break
			}
		}
	}
	if end < 0 {
		return StreamMeta{}, false
	}
	valBytes := rest[:end]
	var decoded string
	if utf8.Valid(valBytes) {
		decoded = string(valBytes)
	} else {
		decoded = decodeWin1252(valBytes)
	}
	val := cleanMetaText(decoded, 200)
	if val == "" {
		return StreamMeta{}, true
	}
	if artist, title, ok := strings.Cut(val, " - "); ok {
		artist = strings.TrimSpace(artist)
		title = strings.TrimSpace(title)
		if artist != "" && title != "" {
			return StreamMeta{Title: title, Artist: artist}, true
		}
	}
	return StreamMeta{Title: val}, true
}

// indexFoldASCII searches haystack for an ASCII-only needle (which must be lowercase) without
// mutating or reallocating haystack, preserving exact byte offsets regardless of encoding.
func indexFoldASCII(haystack []byte, lowerNeedle string) int {
	n := len(lowerNeedle)
	if n == 0 {
		return 0
	}
	if len(haystack) < n {
		return -1
	}
	for i := 0; i <= len(haystack)-n; i++ {
		match := true
		for j := 0; j < n; j++ {
			b := haystack[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func indexBytes(haystack []byte, needle string) int {
	n := len(needle)
	if n == 0 {
		return 0
	}
	if len(haystack) < n {
		return -1
	}
	for i := 0; i <= len(haystack)-n; i++ {
		match := true
		for j := 0; j < n; j++ {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// win1252 maps bytes 0x80–0x9F to their Windows-1252 Unicode code points; 0xA0–0xFF match Unicode
// Latin-1 directly. Undefined slots map to 0 and are skipped.
var win1252 = [32]rune{
	0x20AC, 0, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0, 0x017D, 0,
	0, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0, 0x017E, 0x0178,
}

func decodeWin1252(b []byte) string {
	var out strings.Builder
	out.Grow(len(b) * 2)
	for _, c := range b {
		switch {
		case c < 0x80:
			out.WriteByte(c)
		case c < 0xA0:
			if r := win1252[c-0x80]; r != 0 {
				out.WriteRune(r)
			}
		default:
			out.WriteRune(rune(c))
		}
	}
	return out.String()
}

func cleanMetaText(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(min(len(s), maxRunes*4))
	count := 0
	for len(s) > 0 && count < maxRunes {
		r, sz := utf8.DecodeRuneInString(s)
		s = s[sz:]
		if r == utf8.RuneError && sz == 1 {
			continue
		}
		if unicode.IsControl(r) {
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteByte(' ')
				count++
			}
			continue
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(strings.Join(strings.Fields(b.String()), " "))
}
