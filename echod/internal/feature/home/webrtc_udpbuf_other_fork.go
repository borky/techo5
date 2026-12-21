//go:build !linux && !dot && !panel

package home

func setUDPRecvBuf(conn any, size int) {
	if conn == nil || size <= 0 {
		return
	}
	if rb, ok := conn.(interface{ SetReadBuffer(int) error }); ok {
		_ = rb.SetReadBuffer(size)
	}
}
