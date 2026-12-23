package vrrp

import (
	"encoding/binary"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestAddressRequest(t *testing.T) {
	t.Parallel()
	for text, preferred := range map[string]uint32{"192.0.2.53": 2, "2001:db8::53": 0} {
		address := netip.MustParseAddr(text)
		for _, kind := range []uint16{unix.RTM_NEWADDR, unix.RTM_DELADDR} {
			messages, err := syscall.ParseNetlinkMessage(addressRequest(kind, unix.NLM_F_REPLACE, 7, address, 2*time.Second))
			if err != nil || len(messages) != 1 {
				t.Fatalf("%s: %d messages, %v", text, len(messages), err)
			}
			message := messages[0]
			if message.Header.Type != kind || message.Header.Flags != unix.NLM_F_REQUEST|unix.NLM_F_ACK|unix.NLM_F_REPLACE {
				t.Errorf("%s: the header is %+v", text, message.Header)
			}
			if message.Data[1] != uint8(address.BitLen()) || binary.NativeEndian.Uint32(message.Data[4:]) != 7 {
				t.Errorf("%s: the prefix and the interface are in %v", text, message.Data[:8])
			}
			attributes, err := syscall.ParseNetlinkRouteAttr(&message)
			if err != nil {
				t.Fatal(err)
			}
			values := map[uint16][]byte{}
			for _, a := range attributes {
				values[a.Attr.Type] = a.Value
			}
			if got, _ := netip.AddrFromSlice(values[unix.IFA_LOCAL]); got != address {
				t.Errorf("%s: the address is %s", text, got)
			}
			times, held := values[unix.IFA_CACHEINFO]
			if held != (kind == unix.RTM_NEWADDR) {
				t.Errorf("%s: request %d has the attributes %v", text, kind, values)
			}
			if held && (binary.NativeEndian.Uint32(times) != preferred || binary.NativeEndian.Uint32(times[4:]) != 2) {
				t.Errorf("%s: the lifetimes are %v, want %d and 2", text, times, preferred)
			}
		}
	}
}
