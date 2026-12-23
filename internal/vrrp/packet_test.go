package vrrp

import (
	"bytes"
	"encoding/hex"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/fuzztest"
)

var (
	source4, group4 = netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("224.0.0.18")
	source6, group6 = netip.MustParseAddr("fe80::1"), netip.MustParseAddr("ff02::12")
)

// The checksums are from another program, written from RFC 9568, section 5.2.8.
func TestAdvertisementOnTheWire(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		source, destination netip.Addr
		address, wire       string
	}{
		{source4, group4, "192.0.2.53", "31359601" + "0032" + "7661" + "c0000235"},
		{source6, group6, "fd00::53", "31359601" + "0032" + "3d24" + "fd000000000000000000000000000053"},
	} {
		a := advertisement{routerID: 53, priority: 150, interval: 500 * time.Millisecond, addresses: []netip.Addr{netip.MustParseAddr(test.address)}}
		packet := a.encode(test.source, test.destination)
		if got := hex.EncodeToString(packet); got != test.wire {
			t.Errorf("%s is sent as %s, want %s", test.address, got, test.wire)
		}
		if got, err := decode(packet, test.source, test.destination); err != nil || !reflect.DeepEqual(got, a) {
			t.Errorf("%s is read as %+v, %v", test.address, got, err)
		}
	}
}

func TestDamagedAdvertisementIsRefused(t *testing.T) {
	t.Parallel()
	good := advertisement{routerID: 1, priority: 150, interval: time.Second, addresses: []netip.Addr{source4}}.encode(source4, group4)
	fixed := func(change func(packet []byte) []byte) []byte {
		packet := change(bytes.Clone(good))
		packet[6], packet[7] = 0, 0
		sum := checksum(packet, source4, group4)
		packet[6], packet[7] = byte(sum>>8), byte(sum)
		return packet
	}
	for name, packet := range map[string][]byte{
		"nothing":          {},
		"half":             good[:6],
		"wrong checksum":   append(bytes.Clone(good[:11]), 9),
		"version 2":        fixed(func(p []byte) []byte { p[0] = 0x21; return p }),
		"no address":       fixed(func(p []byte) []byte { p[3] = 0; return p[:8] }),
		"missing address":  fixed(func(p []byte) []byte { p[3] = 2; return p }),
		"more than it has": fixed(func(p []byte) []byte { return append(p, 0, 0) }),
		"no interval":      fixed(func(p []byte) []byte { p[4], p[5] = 0, 0; return p }),
	} {
		if got, err := decode(packet, source4, group4); err == nil {
			t.Errorf("%s: read as %+v", name, got)
		}
	}
}

func FuzzAdvertisement(f *testing.F) {
	for _, addresses := range [][]netip.Addr{{source4}, {source4, source4}, {source6}} {
		a := advertisement{routerID: 1, priority: 150, interval: time.Second, addresses: addresses}
		f.Add(a.encode(addresses[0], group4), addresses[0].Is6())
	}
	f.Fuzz(func(t *testing.T, packet []byte, isIPv6 bool) {
		fuzztest.EndIfHung(t)
		source, destination := source4, group4
		if isIPv6 {
			source, destination = source6, group6
		}
		if len(packet) >= headerLength {
			// Few random packets would have the right one.
			packet[6], packet[7] = 0, 0
			sum := checksum(packet, source, destination)
			packet[6], packet[7] = byte(sum>>8), byte(sum)
		}
		a, err := decode(packet, source, destination)
		if err != nil {
			return
		}
		packet[4] &= 0x0f // The receiver ignores the reserved bits.
		again, err := decode(a.encode(source, destination), source, destination)
		if err != nil || !reflect.DeepEqual(again, a) || len(a.encode(source, destination)) != len(packet) {
			t.Errorf("%x is read as %+v, and that as %+v, %v", packet, a, again, err)
		}
	})
}
