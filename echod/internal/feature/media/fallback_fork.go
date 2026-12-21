package media

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
)

// ExternalDecoder decodes streams that the built-in pure-Go decoders cannot handle (such as AAC,
// HE-AAC, and HLS .m3u8) into 48 kHz 16-bit stereo PCM (s16le). Registered by feature/video on
// devices that carry techo5-ffmpeg.
type ExternalDecoder interface {
	// Ready reports whether the external decoder binary is installed and usable on this device.
	Ready() bool
	// DecodePipe decodes raw stream bytes from r (already fetched via streamClient/guardedClient)
	// with zero network access in the child process. contentType is an optional MIME hint.
	DecodePipe(ctx context.Context, r io.Reader, contentType string) (io.ReadCloser, error)
	// DecodeHLS fetches and decodes an HLS (.m3u8) stream at url through the decoder's network guard.
	// allowHome is true only when the station originally pointed at the home network (never for an
	// internet station). guarded is true for add-on streams.
	DecodeHLS(ctx context.Context, url string, allowHome, guarded bool) (io.ReadCloser, error)
}

type extHolder struct{ d ExternalDecoder }

var extDecoder atomic.Pointer[extHolder]

// SetExternalDecoder registers the fallback external audio decoder (typically feature/video's
// audio-only techo5-ffmpeg runner) and returns the previous one. Passing nil clears it.
func SetExternalDecoder(d ExternalDecoder) ExternalDecoder {
	var next *extHolder
	if d != nil {
		next = &extHolder{d: d}
	}
	if prev := extDecoder.Swap(next); prev != nil {
		return prev.d
	}
	return nil
}

func externalDecoder() ExternalDecoder {
	if h := extDecoder.Load(); h != nil {
		return h.d
	}
	return nil
}

// ExternalDecoderReady reports whether an external fallback audio decoder (for AAC/HE-AAC/HLS) is
// registered and ready on this device.
func ExternalDecoderReady() bool {
	d := externalDecoder()
	return d != nil && d.Ready()
}

// AnyCodecReady reports whether this device can play radio streams in any common codec, either via
// its local external decoder (techo5-ffmpeg) or via a connected Music Assistant library.
func AnyCodecReady() bool {
	return ExternalDecoderReady() || LibraryReady()
}

// CanPlayCodec reports whether this device can decode a Radio Browser codec string itself (without
// Music Assistant): always MP3, Ogg Vorbis, Ogg Opus, and FLAC, plus AAC/HE-AAC/HLS/M4A when an
// external fallback decoder is ready.
func CanPlayCodec(codec string) bool {
	ext := ExternalDecoderReady()
	if strings.TrimSpace(codec) == "" {
		return ext
	}
	for _, tok := range strings.FieldsFunc(strings.ToUpper(codec), func(r rune) bool {
		return r == ',' || r == '/' || r == ' ' || r == ';'
	}) {
		switch tok {
		case "MP3", "OGG", "VORBIS", "OPUS", "FLAC":
			return true
		case "AAC", "AAC+", "HE-AAC", "HEAAC", "M4A", "MP4", "HLS", "M3U8":
			if ext {
				return true
			}
		}
	}
	return false
}
