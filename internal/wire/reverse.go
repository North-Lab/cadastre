package wire

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"codeberg.org/miekg/dns"
)

const (
	reverseIPv4 Name = "in-addr.arpa."
	reverseIPv6 Name = "ip6.arpa."
)

// ReverseName is the name that has the PTR records of an address (RFC 1035,
// section 3.5, and RFC 3596, section 2.5). It is a Key.
func ReverseName(address netip.Addr) Name {
	var labels []string
	suffix := reverseIPv4
	if address.Is4() {
		for _, b := range address.AsSlice() {
			labels = append(labels, strconv.Itoa(int(b)))
		}
	} else {
		suffix = reverseIPv6
		for _, b := range address.AsSlice() {
			labels = append(labels, strconv.FormatUint(uint64(b>>4), 16), strconv.FormatUint(uint64(b&0xf), 16))
		}
	}
	slices.Reverse(labels)
	return Name(strings.Join(labels, ".") + "." + string(suffix))
}

// IsReverse reports whether a Key is in the part of DNS that is for finding
// the names of addresses.
func (n Name) IsReverse() bool {
	_, isIPv4 := n.LabelsBelow(reverseIPv4)
	_, isIPv6 := n.LabelsBelow(reverseIPv6)
	return isIPv4 || isIPv6
}

// Address is the value of an A or AAAA record.
func (d Data) Address() (netip.Addr, bool) {
	switch rr := d.rr.(type) {
	case *dns.A:
		return rr.Addr, true
	case *dns.AAAA:
		return rr.Addr, true
	}
	return netip.Addr{}, false
}
