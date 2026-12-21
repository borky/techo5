//go:build !dot && !spot && !panel

package home

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
)

// TestWebRTCMPEGTSPipeDecodesSingleIDRNV12 verifies on Show builds (!dot && !spot && !panel)
// that our MPEG-TS muxer + video.OpenCameraPipeNV12 decodes Frame #1 promptly from a live OPEN
// pipe containing only a single initial IDR plus P-frames (without waiting for pipe EOF).
func TestWebRTCMPEGTSPipeDecodesSingleIDRNV12(t *testing.T) {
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

	cam, err := video.OpenCameraPipeNV12(ctx, pr, 160, 120, 160, 120, false, false, false)
	_ = pr.Close()
	if err != nil {
		_ = pw.Close()
		t.Fatalf("OpenCameraPipeNV12 failed: %v", err)
	}
	defer cam.Close()

	// Hold the pipe OPEN until Frame #1 is observed so EOF cannot mask probing delays.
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
		t.Fatalf("failed to decode NV12 frame #1 from open single-IDR MPEG-TS pipe: %v", err)
	}
	if fr.CropW != 160 || fr.CropH != 120 {
		t.Fatalf("decoded NV12 crop = %dx%d, want 160x120", fr.CropW, fr.CropH)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("NV12 frame #1 took too long (%v) on open pipe", elapsed)
	}
	for i := 0; i < 3; i++ {
		if _, err := cam.Next(2 * time.Second); err != nil {
			t.Fatalf("NV12 P-frame %d decode failed: %v", i+1, err)
		}
	}
	cancel()
	<-writerDone
}
