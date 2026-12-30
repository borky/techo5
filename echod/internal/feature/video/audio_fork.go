//go:build !dot && !panel

package video

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
	"github.com/HuskerMinion/techo5/echod/internal/lib/useragent"
)

func init() {
	media.SetExternalDecoder(audioFallback{})
}

// audioLimitsFor returns ulimit flags for the audio-only ffmpeg child. TECHO5's own minimal builds
// (techo5-ffmpeg / techo5-ffmpeg64) link only musl/OpenSSL/zlib and run well under a 192 MB virtual
// address cap; a distribution's dynamically linked /usr/bin/ffmpeg maps many shared libraries into
// virtual address space even while using ~15 MB RSS, so it keeps video's 640 MB virtual cap.
func audioLimitsFor(path string) []string {
	v := "-v 655360"
	if path == decoder32 || path == decoder64 {
		v = "-v 196608"
	}
	return []string{v, "-f 0", "-c 0", "-n 32"}
}

func wrapAudio(path string, args []string) (string, []string) {
	script := "{ echo 1000 > " + oomSelf + "; } 2>/dev/null; "
	for _, l := range audioLimitsFor(path) {
		script += "ulimit " + l + " && "
	}
	script += `exec nice -n ` + niceness + ` "$0" "$@"`
	return shellPath, append([]string{"-c", script, path}, args...)
}

// audioFallback implements media.ExternalDecoder using the image's techo5-ffmpeg binary for
// formats that feature/media's pure-Go decoders do not handle (AAC, HE-AAC, HLS .m3u8, M4A).
// MP3, Ogg Vorbis, Ogg Opus, FLAC, and 48 kHz stereo WAV never touch this path.
type audioFallback struct{}

func (audioFallback) Ready() bool { return Installed() }

// audioPipeArgs builds single-threaded, pipe-only ffmpeg arguments that decode raw stream bytes
// from pipe:0 into 48 kHz 16-bit stereo PCM on pipe:3 with zero network access.
func audioPipeArgs() []string {
	return []string{
		"-hide_banner", "-nostdin", "-loglevel", "error",
		"-threads", "1",
		"-protocol_whitelist", "pipe",
		"-probesize", "131072", "-analyzeduration", "2000000",
		"-i", "pipe:0",
		"-map", "0:a:0", "-vn", "-sn", "-dn",
		"-af", "aresample=" + strconv.Itoa(soundRate) + ":async=1",
		"-ac", strconv.Itoa(soundChannels), "-ar", strconv.Itoa(soundRate),
		"-f", "s16le", "pipe:3",
	}
}

// audioHLSArgs builds single-threaded, audio-only ffmpeg arguments for an HLS (.m3u8) radio stream.
func audioHLSArgs(url string, insecure bool, proxy string) []string {
	a := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-threads", "1"}
	a = append(a, netArgs(url, caFileIf(), insecure, proxy)...)
	a = append(a,
		"-user_agent", useragent.String(),
		"-live_start_index", "-3",
		"-fflags", "nobuffer",
		"-probesize", "131072", "-analyzeduration", "2000000",
		"-i", url,
		"-map", "0:a:0", "-vn", "-sn", "-dn",
		"-af", "aresample="+strconv.Itoa(soundRate)+":async=1",
		"-ac", strconv.Itoa(soundChannels), "-ar", strconv.Itoa(soundRate),
		"-f", "s16le", "pipe:3",
	)
	return a
}

// DecodePipe decodes an already-fetched stream (r) in a zero-network ffmpeg child process.
func (audioFallback) DecodePipe(ctx context.Context, r io.Reader, _ string) (io.ReadCloser, error) {
	if !Installed() {
		return nil, errors.New("video: this image has no decoder")
	}
	cred, err := decoderCred()
	if err != nil {
		return nil, err
	}
	var pipeCred *syscall.Credential
	if cred != nil {
		c := *cred
		// No network needed for pipe:0; drop Android's inet group.
		c.Groups = []uint32{}
		pipeCred = &c
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}

	d := &decoder{stderr: &tail{}, done: make(chan struct{}), video: outR}
	name, argv := wrapAudio(decoderPath(), audioPipeArgs())

	buildCmd := func(useNetNS bool) *exec.Cmd {
		cmd := exec.CommandContext(ctx, name, argv...)
		cmd.Dir = "/"
		cmd.Env = decoderEnv
		cmd.Stdin = inR
		cmd.Stderr = d.stderr
		attr := &syscall.SysProcAttr{Credential: pipeCred, Setpgid: true, Pdeathsig: syscall.SIGKILL}
		if useNetNS {
			attr.Cloneflags = syscall.CLONE_NEWNET
		}
		cmd.SysProcAttr = attr
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 2 * time.Second
		cmd.ExtraFiles = []*os.File{outW}
		return cmd
	}

	tryNetNS := pipeCred != nil && os.Geteuid() == 0 && hasNetNS()
	cmd := buildCmd(tryNetNS)
	if err := cmd.Start(); err != nil {
		if tryNetNS && (errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EPERM)) {
			cmd = buildCmd(false)
			err = cmd.Start()
		}
		if err != nil {
			inR.Close()
			inW.Close()
			outR.Close()
			outW.Close()
			return nil, err
		}
	}
	inR.Close()
	outW.Close()
	preferKill(cmd.Process.Pid)
	d.cmd = cmd
	go func() {
		d.err = cmd.Wait()
		close(d.done)
	}()

	// Copy stream bytes into ffmpeg's stdin with a small 16 KiB buffer inside safe.Go so a panic
	// in an upstream reader can never crash the daemon and inW is always closed. Close does not
	// wait on r.Read so the caller's deferred response-body close unblocks any pending network read.
	safe.Go("ffmpeg audio pipe", func() {
		defer func() { _ = inW.Close() }()
		buf := make([]byte, 16<<10)
		_, _ = io.CopyBuffer(inW, r, buf)
	})

	slog.Debug("media: decoding unsupported audio stream via ffmpeg pipe")
	return &audioStream{d: d, inW: inW}, nil
}

// DecodeHLS fetches and decodes an HLS (.m3u8) radio stream through the decoder's network guard,
// working even when the Video feature switch is off.
//
// When allowHome is false and guarded is false (an internet radio station), traffic is ALWAYS
// forced through the daemon's authenticated public-only guard proxy (even on kernels with the
// TECHO5-VIDEO fence, via a single narrow ACCEPT rule for the proxy's loopback port) so variant
// playlists, live refreshes, redirects, and DNS rebinding can never reach RFC1918 / home-network
// addresses.
func (audioFallback) DecodeHLS(ctx context.Context, rawURL string, allowHome, guarded bool) (io.ReadCloser, error) {
	if !Installed() {
		return nil, errors.New("video: this image has no decoder")
	}
	release := holdAudioGuard()
	proxy, err := audioNetGuard(ctx, allowHome, guarded)
	if err != nil {
		release()
		return nil, err
	}
	cred, err := decoderCred()
	if err != nil {
		release()
		return nil, err
	}

	outR, outW, err := os.Pipe()
	if err != nil {
		release()
		return nil, err
	}
	d := &decoder{stderr: &tail{}, done: make(chan struct{}), video: outR}
	name, argv := wrapAudio(decoderPath(), audioHLSArgs(rawURL, config.Get().Diag.InsecureTLS, proxy))
	cmd := exec.CommandContext(ctx, name, argv...)
	cmd.Dir = "/"
	env := slices.Clone(decoderEnv)
	if proxy != "" {
		// Belt-and-suspenders alongside -http_proxy so every sub-request libavformat makes
		// (variant playlists, live reloads, redirects, AES keys) stays on the guard proxy.
		env = append(env, "http_proxy="+proxy, "https_proxy="+proxy)
	}
	cmd.Env = env
	cmd.Stderr = d.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred, Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	cmd.ExtraFiles = []*os.File{outW}
	if err := cmd.Start(); err != nil {
		outR.Close()
		outW.Close()
		release()
		return nil, err
	}
	outW.Close()
	preferKill(cmd.Process.Pid)
	d.cmd = cmd
	go func() {
		d.err = cmd.Wait()
		close(d.done)
	}()
	releaseWhenDone(d, release)

	slog.Debug("media: decoding HLS radio stream via ffmpeg")
	return &audioStream{d: d, release: release}, nil
}

// audioNetGuard fences an audio-only ffmpeg process without requiring config.Video.On to be true.
func audioNetGuard(ctx context.Context, allowHome, guarded bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cred, err := decoderCred()
	if err != nil {
		return "", err
	}
	// Internet radio HLS (!allowHome && !guarded) ALWAYS uses the public-only proxy so variant
	// playlists, refreshes, redirects, and DNS rebinding cannot reach RFC1918 LAN addresses.
	if !allowHome && !guarded {
		p, port, perr := guardProxyMode(true, guardModePublic)
		if perr != nil {
			return "", perr
		}
		if cred != nil {
			if ferr := fence(cred.Uid); ferr == nil {
				// On fence kernels TECHO5-VIDEO rejects -o lo; permit only the proxy's port.
				if aerr := allowFenceProxyPort(port); aerr != nil {
					return "", aerr
				}
			}
		}
		return p, nil
	}
	if cred == nil {
		return "", nil // tests' stand-in for home/guarded HLS
	}
	ferr := fence(cred.Uid)
	if ferr == nil {
		return "", nil
	}
	mode := guardModeDefault
	if guarded {
		mode = guardModeGuarded
	}
	p, _, perr := guardProxyMode(true, mode)
	if perr != nil {
		return "", errors.Join(ferr, perr)
	}
	return p, nil
}

type audioStream struct {
	d       *decoder
	inW     *os.File
	release func()
	once    sync.Once
}

func (a *audioStream) Read(p []byte) (int, error) {
	n, err := a.d.video.Read(p)
	if err != nil && errors.Is(err, io.EOF) {
		// Brief wait for ffmpeg to finish flushing stderr so any non-zero exit reason is preserved.
		select {
		case <-a.d.done:
		case <-time.After(200 * time.Millisecond):
		}
		select {
		case <-a.d.done:
			if a.d.err != nil {
				if why := a.d.stderr.lastRawFinal(); why != "" {
					return n, fmt.Errorf("ffmpeg audio: %s", hideTokens(why))
				}
			}
		default:
		}
	}
	return n, err
}

func (a *audioStream) Close() error {
	a.once.Do(func() {
		if a.inW != nil {
			_ = a.inW.Close()
		}
		a.d.stop()
		if a.release != nil {
			a.release()
		}
	})
	return nil
}
