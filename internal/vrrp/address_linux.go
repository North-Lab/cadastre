package vrrp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// hold adds the address, or makes the kernel keep it for longer.
func (p *port) hold(lifetime time.Duration) error {
	if err := changeAddress(unix.RTM_NEWADDR, unix.NLM_F_CREATE|unix.NLM_F_REPLACE, p.device.Index, p.virtual, lifetime); err != nil {
		return fmt.Errorf("adding %s to %s: %w", p.virtual, p.device.Name, err)
	}
	return nil
}

func (p *port) drop() error {
	err := changeAddress(unix.RTM_DELADDR, 0, p.device.Index, p.virtual, 0)
	if err == nil || errors.Is(err, unix.EADDRNOTAVAIL) || errors.Is(err, unix.ENODEV) {
		return nil
	}
	return fmt.Errorf("removing %s from %s: %w", p.virtual, p.device.Name, err)
}

type assignedAddress struct {
	address netip.Addr
	device  int
	valid   time.Duration
}

func listAddresses() ([]assignedAddress, error) {
	table, err := syscall.NetlinkRIB(unix.RTM_GETADDR, unix.AF_UNSPEC)
	if err != nil {
		return nil, err
	}
	messages, err := syscall.ParseNetlinkMessage(table)
	if err != nil {
		return nil, err
	}
	var all []assignedAddress
	for _, message := range messages {
		if message.Header.Type != unix.RTM_NEWADDR || len(message.Data) < unix.SizeofIfAddrmsg {
			continue
		}
		attributes, err := syscall.ParseNetlinkRouteAttr(&message)
		if err != nil {
			return nil, err
		}
		a := assignedAddress{device: int(binary.NativeEndian.Uint32(message.Data[4:]))}
		for _, attribute := range attributes {
			switch attribute.Attr.Type {
			case unix.IFA_LOCAL:
				a.address, _ = netip.AddrFromSlice(attribute.Value)
			case unix.IFA_ADDRESS:
				if !a.address.IsValid() {
					a.address, _ = netip.AddrFromSlice(attribute.Value)
				}
			case unix.IFA_CACHEINFO:
				a.valid = time.Duration(binary.NativeEndian.Uint32(attribute.Value[4:])) * time.Second
			}
		}
		all = append(all, a)
	}
	return all, nil
}

// changeAddress sends one request to the kernel's rtnetlink and waits for the answer.
func changeAddress(kind, flags uint16, device int, address netip.Addr, lifetime time.Duration) error {
	return askKernel(addressRequest(kind, flags, device, address, lifetime))
}

// addressRequest is a message for rtnetlink about one address of a network interface.
func addressRequest(kind, flags uint16, device int, address netip.Addr, lifetime time.Duration) []byte {
	native := binary.NativeEndian
	family, preferred := uint8(unix.AF_INET), uint32(lifetime/time.Second)
	if address.Is6() {
		// A deprecated address is not used for the node's own connections (RFC 4862).
		family, preferred = unix.AF_INET6, 0
	}
	attribute := func(kind uint16, value []byte) []byte {
		header := native.AppendUint16(native.AppendUint16(nil, uint16(unix.SizeofRtAttr+len(value))), kind)
		return append(header, value...)
	}
	body := []byte{family, uint8(address.BitLen()), 0, unix.RT_SCOPE_UNIVERSE}
	body = native.AppendUint32(body, uint32(device))
	body = append(body, attribute(unix.IFA_LOCAL, address.AsSlice())...)
	body = append(body, attribute(unix.IFA_ADDRESS, address.AsSlice())...)
	if kind == unix.RTM_NEWADDR {
		// Another node may still have the address, so looking for duplicates would fail.
		body = append(body, attribute(unix.IFA_FLAGS, native.AppendUint32(nil, unix.IFA_F_NODAD|unix.IFA_F_NOPREFIXROUTE))...)
		times := native.AppendUint32(native.AppendUint32(nil, preferred), uint32(lifetime/time.Second))
		body = append(body, attribute(unix.IFA_CACHEINFO, append(times, make([]byte, 8)...))...)
	}
	request := native.AppendUint32(nil, uint32(unix.SizeofNlMsghdr+len(body)))
	request = native.AppendUint16(request, kind)
	request = native.AppendUint16(request, unix.NLM_F_REQUEST|unix.NLM_F_ACK|flags)
	request = append(native.AppendUint32(request, 1), 0, 0, 0, 0)
	return append(request, body...)
}

// askKernel sends one request to rtnetlink and returns the error in the answer, if any.
func askKernel(request []byte) error {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 1}); err != nil {
		return err
	}
	if err := unix.Sendto(fd, request, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}
	answer := make([]byte, 4096)
	n, _, err := unix.Recvfrom(fd, answer, 0)
	if err != nil {
		return err
	}
	messages, err := syscall.ParseNetlinkMessage(answer[:n])
	if err != nil {
		return err
	}
	for _, message := range messages {
		if message.Header.Type == unix.NLMSG_ERROR && len(message.Data) >= 4 {
			if code := int32(binary.NativeEndian.Uint32(message.Data)); code != 0 {
				return unix.Errno(-code)
			}
			return nil
		}
	}
	return errors.New("the kernel did not answer the request")
}
