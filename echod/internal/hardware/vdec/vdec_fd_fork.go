//go:build linux

package vdec

import "golang.org/x/sys/unix"

// DupFD returns a caller-owned CLOEXEC duplicate of the slot's underlying sealed memfd for
// zero-copy sharing with techo5-gpu's OP_VIDEO_SLOT path, synchronized against Slot.release so
// the descriptor can never be closed or reused mid-registration. Caller must close the returned fd.
func (s *Slot) DupFD() (int, bool) {
	if s == nil {
		return -1, false
	}
	s.fdMu.Lock()
	defer s.fdMu.Unlock()
	if s.gone || s.fd <= 0 {
		return -1, false
	}
	dup, err := unix.FcntlInt(uintptr(s.fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil || dup < 0 {
		return -1, false
	}
	return dup, true
}
