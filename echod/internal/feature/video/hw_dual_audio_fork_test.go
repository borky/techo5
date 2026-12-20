//go:build !dot && !panel

package video

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDemuxArgsDualStreamAndSeekAVSync verifies P2.13: DemuxArgs opens a separate audio stream
// (e.g. YouTube DASH) alongside hardware-copied H.264/HEVC video, maps 1:a:0, and keeps audio
// duration and video MKV PTS tightly synchronized across mid-GOP HTTP Range seeks with real ffmpeg.
func TestDemuxArgsDualStreamAndSeekAVSync(t *testing.T) {
	d := Decoding{
		URL:   "https://rr1---sn.googlevideo.com/videoplayback?id=1",
		Audio: "https://rr1---sn.googlevideo.com/videoplayback?id=2",
		Info:  Info{VideoCodec: "h264", VideoIndex: 0, AudioIndex: 0},
		Start: 90 * time.Second,
	}
	args := DemuxArgs(d)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-ss 90.000 -copyts -start_at_zero -i " + d.URL,
		"-ss 90.000 -i " + d.Audio,
		"-map 0:v:0",
		"-c:v copy",
		"-map 1:a:0",
		"first_pts=4320000",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("dual-stream DemuxArgs missing %q in:\n%s", want, joined)
		}
	}
	if strings.Count(joined, "-request_size 4194304") < 2 {
		t.Errorf("expected YouTube netArgs applied to both video and audio URLs:\n%s", joined)
	}

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	vPath := filepath.Join(dir, "v.mp4")
	aPath := filepath.Join(dir, "a.m4a")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=25:duration=5",
		"-c:v", "libx264", "-g", "25", "-pix_fmt", "yuv420p", "-an", vPath).CombinedOutput(); err != nil {
		t.Fatalf("make video fixture: %v\n%s", err, out)
	}
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=5",
		"-c:a", "aac", "-vn", aPath).CombinedOutput(); err != nil {
		t.Fatalf("make audio fixture: %v\n%s", err, out)
	}

	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	// Run exact DemuxArgs mid-GOP (Start = 2.4s between keyframes 2.0s and 3.0s) over real HTTP!
	seekAt := 2400 * time.Millisecond
	realArgs := DemuxArgs(Decoding{
		URL:   srv.URL + "/v.mp4",
		Audio: srv.URL + "/a.m4a",
		Info:  Info{VideoCodec: "h264", VideoIndex: 0, AudioIndex: 0},
		Start: seekAt,
	})
	vr, vw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer vr.Close()
	cmd := exec.Command("ffmpeg", realArgs...)
	cmd.ExtraFiles = []*os.File{vw} // fd 3 = pipe:3 (MKV video)
	var pcmBuf, errBuf bytes.Buffer
	cmd.Stdout = &pcmBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		vw.Close()
		t.Fatalf("start ffmpeg: %v", err)
	}
	vw.Close()

	mkv := NewMKVReader(vr)
	if err := mkv.Header(); err != nil {
		t.Fatalf("MKV Header failed: %v (stderr=%s)", err, errBuf.String())
	}
	var firstPTS, lastPTS time.Duration
	frames := 0
	for {
		pkt, err := mkv.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("MKV Next failed: %v", err)
		}
		if frames == 0 {
			firstPTS = pkt.PTS
		}
		lastPTS = pkt.PTS
		frames++
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("ffmpeg exited with error: %v (stderr=%s)", err, errBuf.String())
	}

	// Video starts at the keyframe at/before 2.4s (2.0s) and runs to ~4.96s.
	if firstPTS < 1900*time.Millisecond || firstPTS > seekAt {
		t.Errorf("first video PTS = %v, want keyframe in [1.9s, %v]", firstPTS, seekAt)
	}
	if lastPTS < 4800*time.Millisecond || lastPTS > 5100*time.Millisecond {
		t.Errorf("last video PTS = %v, want ~4.96s", lastPTS)
	}
	// Audio PCM must cover [2.4s, 5.0s] = ~2.600s within 40 ms (48 kHz * 2 ch * 2 bytes = 192000 B/s).
	audioDur := time.Duration(float64(pcmBuf.Len()) / float64(soundRate*soundChannels*2) * float64(time.Second))
	wantAudio := 5*time.Second - seekAt
	diff := audioDur - wantAudio
	if diff < 0 {
		diff = -diff
	}
	if diff > 40*time.Millisecond {
		t.Errorf("dual-stream seek audio duration = %v, want %v ± 40ms (bytes=%d)", audioDur, wantAudio, pcmBuf.Len())
	}
}
