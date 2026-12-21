//go:build !dot && !spot

package display

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestGPUProfWritesBoundedRAMLogNotSlog(t *testing.T) {
	dir := t.TempDir()
	flagPath := filepath.Join(dir, "prof-flag")
	logPath := filepath.Join(dir, "gpu-prof.log")

	oldFlag, oldLog, oldMax := gpuProfFlagPath, gpuProfLogPath, gpuProfMaxBytes
	gpuProfFlagPath = flagPath
	gpuProfLogPath = logPath
	gpuProfMaxBytes = 512
	t.Cleanup(func() {
		gpuProfFlagPath = oldFlag
		gpuProfLogPath = oldLog
		gpuProfMaxBytes = oldMax
	})

	if err := os.WriteFile(flagPath, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	var slogBuf bytes.Buffer
	oldSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(oldSlog) })

	var ui gpuUIState
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for i := range 25 {
		now := t0.Add(time.Duration(i) * 400 * time.Millisecond)
		ui.profRecordGPU(now, 18*time.Millisecond, "dash", scene{showDash: true}, nil)
		ui.profRecordCPU(now.Add(200*time.Millisecond), 22*time.Millisecond, 10*time.Millisecond, 12*time.Millisecond, scene{showDash: true}, nil)
	}

	// Disable profiling and ensure the file is closed cleanly.
	if err := os.Remove(flagPath); err != nil {
		t.Fatal(err)
	}
	if ui.profActive(t0.Add(20 * time.Second)) {
		t.Fatal("profActive stayed true after flag removal")
	}

	// slog must only have the enable/disable edges, never summary/slow_gpu/cpu_frame spam.
	slogOut := slogBuf.String()
	for _, forbidden := range []string{"gpu-prof: summary", "gpu-prof: slow_gpu", "gpu-prof: cpu_frame"} {
		if strings.Contains(slogOut, forbidden) {
			t.Errorf("profiler line %q leaked into slog:\n%s", forbidden, slogOut)
		}
	}
	if !strings.Contains(slogOut, "gpu-prof: enabled") || !strings.Contains(slogOut, "gpu-prof: disabled") {
		t.Errorf("missing enable/disable slog markers:\n%s", slogOut)
	}

	// Both active and rotated .1 files exist, have strict 0600 mode, and stay strictly <= gpuProfMaxBytes.
	b0, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading active RAM profiler log: %v", err)
	}
	b1, err := os.ReadFile(logPath + ".1")
	if err != nil {
		t.Fatalf("expected rotated .1 profiler log under 512-byte cap: %v", err)
	}
	for _, p := range []string{logPath, logPath + ".1"} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v (err %v), want 0600", p, fi.Mode().Perm(), err)
		}
	}
	combined := string(b1) + string(b0)
	for _, want := range []string{"gpu-prof: summary", "gpu-prof: slow_gpu", "gpu-prof: cpu_frame"} {
		if !strings.Contains(combined, want) {
			t.Errorf("RAM profiler log missing %q", want)
		}
	}
	if int64(len(b0)) > gpuProfMaxBytes || int64(len(b1)) > gpuProfMaxBytes {
		t.Errorf("RAM profiler logs exceeded strict %d-byte bound: active=%d rotated=%d", gpuProfMaxBytes, len(b0), len(b1))
	}

	// Pre-existing oversized 0644 file must be tightened to 0600 and truncated in place (never rotated oversized),
	// and a single oversized line must be capped strictly <= gpuProfMaxBytes.
	prePath := filepath.Join(dir, "preexisting.log")
	if err := os.WriteFile(prePath, bytes.Repeat([]byte("A"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	gpuProfLogPath = prePath
	var p2 gpuProfState
	p2.writeLine("gpu-prof: huge", "payload", strings.Repeat("X", 2048))
	p2.closeLog()
	fiPre, err := os.Stat(prePath)
	if err != nil {
		t.Fatal(err)
	}
	if fiPre.Mode().Perm() != 0o600 {
		t.Fatalf("preexisting log mode = %v, want 0600", fiPre.Mode().Perm())
	}
	if fiPre.Size() > gpuProfMaxBytes {
		t.Fatalf("preexisting/oversized log size = %d, want <= %d", fiPre.Size(), gpuProfMaxBytes)
	}
	if _, err := os.Stat(prePath + ".1"); !os.IsNotExist(err) {
		t.Fatalf("oversized preexisting file was rotated into .1 instead of truncated in place")
	}

	// Pre-existing oversized 0644 .1 archive must also be tightened to 0600 and capped immediately.
	archPath := filepath.Join(dir, "witharch.log")
	if err := os.WriteFile(archPath+".1", bytes.Repeat([]byte("Z"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	gpuProfLogPath = archPath
	var p3 gpuProfState
	p3.writeLine("gpu-prof: summary", "gpu_n", 1)
	p3.closeLog()
	fiArch, err := os.Stat(archPath + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if fiArch.Mode().Perm() != 0o600 || fiArch.Size() > gpuProfMaxBytes {
		t.Fatalf("preexisting .1 archive mode=%v size=%d, want 0600 and <=%d", fiArch.Mode().Perm(), fiArch.Size(), gpuProfMaxBytes)
	}

	// FIFO at log path must fail immediately without blocking the display goroutine (O_NONBLOCK).
	if runtime.GOOS == "linux" {
		fifoPath := filepath.Join(dir, "pipe.log")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		gpuProfLogPath = fifoPath
		done := make(chan struct{})
		go func() {
			var pf gpuProfState
			pf.writeLine("gpu-prof: summary", "gpu_n", 1)
			pf.closeLog()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("writeLine blocked on FIFO at profiler log path")
		}
	}

	// Symlink at log path must be refused.
	target := filepath.Join(dir, "victim")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "link.log")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatal(err)
	}
	gpuProfLogPath = linkPath
	var p gpuProfState
	p.writeLine("gpu-prof: summary", "gpu_n", 1)
	p.closeLog()
	gotVictim, _ := os.ReadFile(target)
	if string(gotVictim) != "keep" {
		t.Fatalf("symlink target was modified: %q", gotVictim)
	}
}
