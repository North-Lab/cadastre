package vrrp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"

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
	// others are the other nodes. Without any, everyone gets each advertisement.
	others []netip.Addr
	four   *ipv4.PacketConn
	six    *ipv6.PacketConn
	conn   net.PacketConn
}

func openPort(device string, virtual netip.Addr, nodeAddresses, allVirtual []netip.Addr) (*port, error) {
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
	if p.own, err = p.chooseSource(nodeAddresses, allVirtual); err != nil {
		return nil, err
	}
	p.others = slices.DeleteFunc(slices.Clone(nodeAddresses), func(a netip.Addr) bool { return a == p.own })
	if err := p.listen(len(nodeAddresses) == 0); err != nil {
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
// interface's one in nodeAddresses or, with multicast, the one that RFC 9568 says.
func (p *port) chooseSource(nodeAddresses, allVirtual []netip.Addr) (netip.Addr, error) {
	assigned, err := addressesOf(p.device)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, address := range assigned {
		if address.Is4() != p.virtual.Is4() || slices.Contains(allVirtual, address) {
			continue
		}
		if len(nodeAddresses) > 0 && slices.Contains(nodeAddresses, address) || len(nodeAddresses) == 0 && (address.Is4() || address.IsLinkLocalUnicast()) {
			return address, nil
		}
	}
	switch {
	case len(nodeAddresses) > 0:
		return netip.Addr{}, fmt.Errorf("no address of the network interface %q is in node_addresses of the virtual IP", p.device.Name)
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
	destinations := p.others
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
	// One node that cannot be reached says nothing about this node.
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
	if hops != hopLimit || source == p.own || source.BitLen() != p.own.BitLen() || len(p.others) > 0 && !slices.Contains(p.others, source) {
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
