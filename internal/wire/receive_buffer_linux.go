package wire

import (
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

// growReceiveBuffer keeps a buffer that is large already, because setting a size
// can also make it smaller than the system's default.
func growReceiveBuffer(udp *net.UDPConn) error {
	size, err := receiveBuffer(udp)
	if err != nil || size >= udpReceiveBuffer {
		return err
	}
	return udp.SetReadBuffer(udpReceiveBuffer)
}

func receiveBuffer(udp *net.UDPConn) (size int, err error) {
	raw, err := udp.SyscallConn()
	if err != nil {
		return 0, err
	}
	var failed error
	err = raw.Control(func(descriptor uintptr) {
		size, failed = unix.GetsockoptInt(int(descriptor), unix.SOL_SOCKET, unix.SO_RCVBUF)
	})
	return size, errors.Join(err, failed)
}
