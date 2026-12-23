//go:build !linux

package vrrp

import (
	"errors"
	"net/netip"
	"time"
)

var (
	errForeign  = errors.New("the packet is not for this port")
	errNotLinux = errors.New("only a node on Linux can hold a virtual IP")
)

type port struct{}

func openPort(string, netip.Addr, []netip.Addr, []netip.Addr) (*port, error) { return nil, errNotLinux }

func (*port) source() netip.Addr       { return netip.Addr{} }
func (*port) inspect() (bool, error)   { return false, errNotLinux }
func (*port) send(advertisement) error { return errNotLinux }
func (*port) hold(time.Duration) error { return errNotLinux }
func (*port) drop() error              { return errNotLinux }
func (*port) announce() error          { return errNotLinux }
func (*port) close()                   {}

func (*port) receive() (packet []byte, source, destination netip.Addr, err error) {
	return nil, netip.Addr{}, netip.Addr{}, errNotLinux
}
