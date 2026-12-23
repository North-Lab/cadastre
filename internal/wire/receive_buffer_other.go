//go:build !linux

package wire

import "net"

func growReceiveBuffer(udp *net.UDPConn) error { return udp.SetReadBuffer(udpReceiveBuffer) }
