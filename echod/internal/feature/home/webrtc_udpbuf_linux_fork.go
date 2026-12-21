//go:build linux && !dot && !panel

package home

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// setUDPRecvBuf expands a UDP socket's kernel receive buffer to size bytes. On embedded Linux
// targets with small net.core.rmem_max (e.g. 208 KiB), SO_RCVBUFFORCE (when running privileged)
// raises the per-socket receive buffer without mutating system-wide sysctls; unprivileged builds
// and tests fall back cleanly to SetReadBuffer (SO_RCVBUF).
func setUDPRecvBuf(conn any, size int) {
	if conn == nil || size <= 0 {
		return
	}
	if sc, ok := conn.(syscall.Conn); ok {
		if raw, err := sc.SyscallConn(); err == nil {
			var sockErr error
			if ctrlErr := raw.Control(func(fd uintptr) {
				sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, size)
			}); ctrlErr == nil && sockErr == nil {
				return
			}
		}
	}
	if rb, ok := conn.(interface{ SetReadBuffer(int) error }); ok {
		_ = rb.SetReadBuffer(size)
	}
}
