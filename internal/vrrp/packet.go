package vrrp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"time"
)

const (
	protocolNumber = 112
	// firstByte is version 3 and the type ADVERTISEMENT.
	firstByte     = 3<<4 | 1
	headerLength  = 8
	intervalUnit  = 10 * time.Millisecond
	intervalMask  = 0x0fff
	hopLimit      = 255
	maxPacketSize = headerLength + 255*16
)

// advertisement is the only message of VRRP (RFC 9568, section 5).
type advertisement struct {
	routerID  uint8
	priority  uint8
	interval  time.Duration
	addresses []netip.Addr
}

// encode needs the addresses of the IP packet for the checksum, which covers them
// for IPv6 only.
func (a advertisement) encode(source, destination netip.Addr) []byte {
	packet := []byte{firstByte, a.routerID, a.priority, uint8(len(a.addresses))}
	packet = binary.BigEndian.AppendUint16(packet, uint16(a.interval/intervalUnit)&intervalMask)
	packet = append(packet, 0, 0)
	for _, address := range a.addresses {
		packet = append(packet, address.AsSlice()...)
	}
	binary.BigEndian.PutUint16(packet[6:], checksum(packet, source, destination))
	return packet
}

func decode(packet []byte, source, destination netip.Addr) (advertisement, error) {
	if len(packet) < headerLength {
		return advertisement{}, errors.New("it is too short")
	}
	if packet[0] != firstByte {
		return advertisement{}, fmt.Errorf("its version and type are %#x, not those of a VRRPv3 advertisement", packet[0])
	}
	count, size := int(packet[3]), source.BitLen()/8
	if count == 0 || len(packet) != headerLength+count*size {
		return advertisement{}, fmt.Errorf("it has %d bytes for %d addresses", len(packet), count)
	}
	if checksum(packet, source, destination) != 0 {
		return advertisement{}, errors.New("its checksum is wrong")
	}
	a := advertisement{
		routerID: packet[1], priority: packet[2],
		interval: time.Duration(binary.BigEndian.Uint16(packet[4:])&intervalMask) * intervalUnit,
	}
	if a.interval == 0 {
		return advertisement{}, errors.New("its interval is zero")
	}
	for rest := packet[headerLength:]; len(rest) > 0; rest = rest[size:] {
		address, _ := netip.AddrFromSlice(rest[:size])
		a.addresses = append(a.addresses, address)
	}
	return a, nil
}

// checksum is zero for a packet that has the right one.
func checksum(packet []byte, source, destination netip.Addr) uint16 {
	var sum uint32
	add := func(data []byte) {
		for ; len(data) > 1; data = data[2:] {
			sum += uint32(binary.BigEndian.Uint16(data))
		}
		if len(data) == 1 {
			sum += uint32(data[0]) << 8
		}
	}
	if source.Is6() {
		add(source.AsSlice())
		add(destination.AsSlice())
		sum += uint32(len(packet)) + protocolNumber
	}
	add(packet)
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return ^uint16(sum)
}
