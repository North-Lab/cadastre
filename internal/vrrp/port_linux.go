package vrrp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"
)

var (
	everyone4 = netip.MustParseAddr("224.0.0.18")
	everyone6 = netip.MustParseAddr("ff02::12")
	allNodes6 = netip.MustParseAddr("ff02::1")
)

// errForeign is for a packet that did not come from another node on the segment.
var errForeign = errors.New("the packet is not for this port")

// port is one network interface as the election for one virtual IP needs it.
type port struct {
	device  *net.Interface
	virtual netip.Addr
	own     netip.Addr
	// peers are the other nodes. Without any, everyone gets each advertisement.
	peers []netip.Addr
	four  *ipv4.PacketConn
	six   *ipv6.PacketConn
	conn  net.PacketConn
}

func openPort(device string, virtual netip.Addr, peers, allVirtual []netip.Addr) (*port, error) {
	if err := checkCapabilities(); err != nil {
		return nil, err
	}
	found, err := net.InterfaceByName(device)
	if err != nil {
		return nil, fmt.Errorf("the network interface %q of virtual_ip.interface: %w", device, err)
	}
	p := &port{device: found, virtual: virtual}
	if _, err := p.inspect(); err != nil {
		return nil, err
	}
	if err := p.checkFree(); err != nil {
		return nil, err
	}
	if p.own, err = p.chooseSource(peers, allVirtual); err != nil {
		return nil, err
	}
	p.peers = slices.DeleteFunc(slices.Clone(peers), func(a netip.Addr) bool { return a == p.own })
	if err := p.listen(len(peers) == 0); err != nil {
		p.close()
		return nil, fmt.Errorf("opening VRRP on %s: %w", device, err)
	}
	return p, nil
}

func checkCapabilities() error {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var sets [2]unix.CapUserData
	if err := unix.Capget(&header, &sets[0]); err != nil {
		return fmt.Errorf("reading the capabilities of the process: %w", err)
	}
	var missing []string
	for _, needed := range []struct {
		bit  int
		name string
	}{{unix.CAP_NET_ADMIN, "CAP_NET_ADMIN"}, {unix.CAP_NET_RAW, "CAP_NET_RAW"}} {
		if sets[needed.bit/32].Effective&(1<<(needed.bit%32)) == 0 {
			missing = append(missing, needed.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the process needs %s, which it does not have", strings.Join(missing, " and "))
	}
	return nil
}

// inspect finds out whether the interface still works, and whether it has got another
// MAC address, as that of a bond or a bridge can.
func (p *port) inspect() (changed bool, err error) {
	now, err := net.InterfaceByName(p.device.Name)
	switch {
	case err != nil:
		return false, fmt.Errorf("the network interface %q: %w", p.device.Name, err)
	case now.Index != p.device.Index:
		return false, fmt.Errorf("the network interface %q is another one now", p.device.Name)
	case now.Flags&net.FlagUp == 0 || now.Flags&net.FlagRunning == 0:
		return false, fmt.Errorf("the network interface %q is down or has no link", p.device.Name)
	case len(now.HardwareAddr) != 6:
		return false, fmt.Errorf("the network interface %q is not an Ethernet one", p.device.Name)
	}
	if p.own.IsValid() {
		assigned, err := addressesOf(now)
		if err != nil {
			return false, err
		}
		if !slices.Contains(assigned, p.own) {
			return false, fmt.Errorf("the network interface %q no longer has the address %s", p.device.Name, p.own)
		}
	}
	changed = !bytes.Equal(now.HardwareAddr, p.device.HardwareAddr)
	p.device = now
	return changed, nil
}

func addressesOf(device *net.Interface) ([]netip.Addr, error) {
	assigned, err := device.Addrs()
	if err != nil {
		return nil, fmt.Errorf("listing the addresses of the network interface %q: %w", device.Name, err)
	}
	var addresses []netip.Addr
	for _, a := range assigned {
		if network, ok := a.(*net.IPNet); ok {
			address, _ := netip.AddrFromSlice(network.IP)
			addresses = append(addresses, address.Unmap())
		}
	}
	return addresses, nil
}

// checkFree refuses an address that this machine has anyway. Holding it would give it
// a lifetime, and dropping it would take the machine off the network. What a holder
// that was killed left behind is removed.
func (p *port) checkFree() error {
	existing, err := listAddresses()
	if err != nil {
		return fmt.Errorf("listing the machine's addresses: %w", err)
	}
	for _, a := range existing {
		if a.address != p.virtual {
			continue
		}
		if a.valid > addressLifetime || a.device != p.device.Index {
			return fmt.Errorf("%s is already an address of this machine, from another source than Cadastre", p.virtual)
		}
		return p.drop()
	}
	return nil
}

// chooseSource returns the address that the other nodes know this one by: the
// interface's one among the peers or, with multicast, the one that RFC 9568 says.
func (p *port) chooseSource(peers, allVirtual []netip.Addr) (netip.Addr, error) {
	assigned, err := addressesOf(p.device)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, address := range assigned {
		if address.Is4() != p.virtual.Is4() || slices.Contains(allVirtual, address) {
			continue
		}
		if len(peers) > 0 && slices.Contains(peers, address) || len(peers) == 0 && (address.Is4() || address.IsLinkLocalUnicast()) {
			return address, nil
		}
	}
	switch {
	case len(peers) > 0:
		return netip.Addr{}, fmt.Errorf("no address of the network interface %q is among the peers of the virtual IP", p.device.Name)
	case p.virtual.Is4():
		return netip.Addr{}, fmt.Errorf("the network interface %q has no IPv4 address of its own", p.device.Name)
	default:
		return netip.Addr{}, fmt.Errorf("the network interface %q has no link-local IPv6 address", p.device.Name)
	}
}

func (p *port) listen(multicast bool) (err error) {
	network, any := "ip6:112", "::"
	if p.virtual.Is4() {
		network, any = "ip4:112", "0.0.0.0"
	}
	if p.conn, err = p.openRaw(network, any); err != nil {
		return err
	}
	if p.virtual.Is4() {
		p.four = ipv4.NewPacketConn(p.conn)
		err = errors.Join(p.four.SetTTL(hopLimit), p.four.SetMulticastTTL(hopLimit), p.four.SetMulticastLoopback(false),
			p.four.SetMulticastInterface(p.device), p.four.SetControlMessage(ipv4.FlagTTL|ipv4.FlagDst, true))
		if multicast {
			err = errors.Join(err, p.four.JoinGroup(p.device, &net.IPAddr{IP: everyone4.AsSlice()}))
		}
		return err
	}
	p.six = ipv6.NewPacketConn(p.conn)
	err = errors.Join(p.six.SetHopLimit(hopLimit), p.six.SetMulticastHopLimit(hopLimit), p.six.SetMulticastLoopback(false),
		p.six.SetMulticastInterface(p.device), p.six.SetControlMessage(ipv6.FlagHopLimit|ipv6.FlagDst, true))
	if multicast {
		err = errors.Join(err, p.six.JoinGroup(p.device, &net.IPAddr{IP: everyone6.AsSlice()}))
	}
	return err
}

// openRaw opens a socket that sees only this interface.
func (p *port) openRaw(network, address string) (net.PacketConn, error) {
	config := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var bound error
		err := raw.Control(func(fd uintptr) { bound = unix.BindToDevice(int(fd), p.device.Name) })
		return errors.Join(err, bound)
	}}
	return config.ListenPacket(context.Background(), network, address)
}

func (p *port) source() netip.Addr { return p.own }

func (p *port) close() {
	if p.conn != nil {
		p.conn.Close()
	}
}

func (p *port) send(a advertisement) error {
	destinations := p.peers
	if len(destinations) == 0 && p.virtual.Is4() {
		destinations = []netip.Addr{everyone4}
	} else if len(destinations) == 0 {
		destinations = []netip.Addr{everyone6}
	}
	var lastErr error
	sent := false
	for _, destination := range destinations {
		packet, to := a.encode(p.own, destination), &net.IPAddr{IP: destination.AsSlice()}
		var err error
		if p.four != nil {
			_, err = p.four.WriteTo(packet, &ipv4.ControlMessage{Src: p.own.AsSlice(), IfIndex: p.device.Index}, to)
		} else {
			_, err = p.six.WriteTo(packet, &ipv6.ControlMessage{Src: p.own.AsSlice(), IfIndex: p.device.Index}, to)
		}
		if err != nil {
			lastErr = fmt.Errorf("sending a VRRP advertisement: %w", err)
		} else {
			sent = true
		}
	}
	// One peer that cannot be reached says nothing about this node.
	if sent {
		return nil
	}
	return lastErr
}

func (p *port) receive() (packet []byte, source, destination netip.Addr, err error) {
	buffer := make([]byte, maxPacketSize)
	var n, hops int
	var from net.Addr
	var to net.IP
	if p.four != nil {
		var control *ipv4.ControlMessage
		if n, control, from, err = p.four.ReadFrom(buffer); err == nil && control != nil {
			hops, to = control.TTL, control.Dst
		}
	} else {
		var control *ipv6.ControlMessage
		if n, control, from, err = p.six.ReadFrom(buffer); err == nil && control != nil {
			hops, to = control.HopLimit, control.Dst
		}
	}
	if err != nil {
		return nil, source, destination, err
	}
	if sender, ok := from.(*net.IPAddr); ok {
		source, _ = netip.AddrFromSlice(sender.IP)
	}
	destination, _ = netip.AddrFromSlice(to)
	source, destination = source.Unmap(), destination.Unmap()
	// Only a sender on the same segment can make a packet arrive with this limit.
	if hops != hopLimit || source == p.own || source.BitLen() != p.own.BitLen() || len(p.peers) > 0 && !slices.Contains(p.peers, source) {
		return nil, source, destination, errForeign
	}
	return buffer[:n], source, destination, nil
}

// announce makes the machines on the segment send to this one from now on.
func (p *port) announce() error {
	var err error
	if p.virtual.Is4() {
		err = p.announceARP()
	} else {
		err = p.advertiseNeighbor()
	}
	if err != nil {
		return fmt.Errorf("announcing the virtual IP: %w", err)
	}
	return nil
}

// announceARP broadcasts an ARP announcement (RFC 5227, section 3).
func (p *port) announceARP() error {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	broadcast := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	hardware, address := p.device.HardwareAddr, p.virtual.AsSlice()
	frame := slices.Concat(broadcast, hardware, []byte{0x08, 0x06}, // Ethernet, with ARP in it.
		[]byte{0, 1, 0x08, 0x00, 6, 4, 0, 1}, // A request about IPv4 on Ethernet.
		hardware, address, make([]byte, 6), address)
	return unix.Sendto(fd, frame, 0, &unix.SockaddrLinklayer{Ifindex: p.device.Index, Halen: 6})
}

// advertiseNeighbor sends an unsolicited neighbor advertisement (RFC 4861, section
// 7.2.6). Its Router flag is clear, because this node is none.
func (p *port) advertiseNeighbor() error {
	conn, err := p.openRaw("ip6:ipv6-icmp", "::")
	if err != nil {
		return err
	}
	defer conn.Close()
	six := ipv6.NewPacketConn(conn)
	if err := six.SetMulticastHopLimit(hopLimit); err != nil {
		return err
	}
	const neighborAdvertisement, override, targetLinkLayerAddress = 136, 0x20, 2
	message := slices.Concat([]byte{neighborAdvertisement, 0, 0, 0, override, 0, 0, 0}, p.virtual.AsSlice(),
		[]byte{targetLinkLayerAddress, 1}, p.device.HardwareAddr)
	_, err = six.WriteTo(message, &ipv6.ControlMessage{Src: p.virtual.AsSlice(), IfIndex: p.device.Index}, &net.IPAddr{IP: allNodes6.AsSlice()})
	return err
}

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
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 1}); err != nil {
		return err
	}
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
	if err := unix.Sendto(fd, append(request, body...), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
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
			if code := int32(native.Uint32(message.Data)); code != 0 {
				return unix.Errno(-code)
			}
			return nil
		}
	}
	return errors.New("the kernel did not answer the request")
}
