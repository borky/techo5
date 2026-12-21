//go:build !dot && !panel

package home

import (
	"net"
	"strings"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
)

// webrtcUDPRecvBuf requests a 2 MiB kernel UDP receive buffer per ICE socket so high-bitrate
// 1080p/2K/4K H.264 IDR keyframe bursts (150-400 KiB in ~10 ms) do not overflow embedded Linux's
// default 208 KiB rmem_default/rmem_max and drop packets (RcvbufErrors) before Pion reads them.
const webrtcUDPRecvBuf = 2 << 20

type udpRecvBufNet struct {
	*stdnet.Net
	recvBuf int
}

func newUDPRecvBufNet(recvBuf int) (transport.Net, error) {
	base, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}
	return &udpRecvBufNet{Net: base, recvBuf: recvBuf}, nil
}

func (n *udpRecvBufNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	c, err := n.Net.ListenUDP(network, locAddr)
	if err != nil {
		return nil, err
	}
	setUDPRecvBuf(c, n.recvBuf)
	return c, nil
}

func (n *udpRecvBufNet) ListenPacket(network, address string) (net.PacketConn, error) {
	c, err := n.Net.ListenPacket(network, address)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(network, "udp") {
		setUDPRecvBuf(c, n.recvBuf)
	}
	return c, nil
}

func (n *udpRecvBufNet) DialUDP(network string, laddr, raddr *net.UDPAddr) (transport.UDPConn, error) {
	c, err := n.Net.DialUDP(network, laddr, raddr)
	if err != nil {
		return nil, err
	}
	setUDPRecvBuf(c, n.recvBuf)
	return c, nil
}
