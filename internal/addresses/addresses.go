// Package addresses reads addresses and ranges as people write them, and says
// which addresses are local.
package addresses

import (
	"fmt"
	"net/netip"
	"slices"
)

// localRanges are the private, loopback, link-local and Tailscale addresses
// (ADR 0007).
var localRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("100.64.0.0/10"),
}

// LocalRanges returns the ranges of the addresses that IsLocal is true for.
func LocalRanges() []netip.Prefix { return slices.Clone(localRanges) }

// IsLocal reports whether an address only means something inside a network.
func IsLocal(address netip.Addr) bool {
	address = OfClient(address)
	return slices.ContainsFunc(localRanges, func(r netip.Prefix) bool { return r.Contains(address) })
}

// ParseServer reads the address of one DNS server, with an optional port.
func ParseServer(text string, defaultPort uint16) (netip.AddrPort, error) {
	server, err := netip.ParseAddrPort(text)
	if err != nil {
		address, err := netip.ParseAddr(text)
		if err != nil {
			return netip.AddrPort{}, fmt.Errorf("%q is not an IP address with an optional port, such as 192.0.2.53, 192.0.2.53:5353 or [2001:db8::53]:5353", text)
		}
		server = netip.AddrPortFrom(address, defaultPort)
	}
	if server.Port() == 0 {
		return netip.AddrPort{}, fmt.Errorf("%q has port 0, which no server can have", text)
	}
	if server.Addr().IsUnspecified() || server.Addr().IsMulticast() || server.Addr().Unmap() == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return netip.AddrPort{}, fmt.Errorf("%q is not the address of one server", text)
	}
	return server, nil
}

// ParseRange reads a range in the only form that means what it says.
func ParseRange(text string) (netip.Prefix, error) {
	parsed, err := netip.ParsePrefix(text)
	switch {
	case err != nil:
		return netip.Prefix{}, fmt.Errorf("%q is not an address range, such as 192.0.2.0/24 or 2001:db8::/32", text)
	case parsed.Addr().Is4In6():
		return netip.Prefix{}, fmt.Errorf("%q is a range of IPv4 addresses; write it as one", text)
	case parsed != parsed.Masked():
		return netip.Prefix{}, fmt.Errorf("%q does not start at the first address of a range; did you mean %s?", text, parsed.Masked())
	}
	return parsed, nil
}

// ParseRanges reads a list without duplicates. With an error, it returns which
// of the texts is at fault.
func ParseRanges(texts []string) (ranges []netip.Prefix, fault int, err error) {
	for i, text := range texts {
		parsed, err := ParseRange(text)
		if err == nil && slices.Contains(ranges, parsed) {
			err = fmt.Errorf("%q is there more than once", text)
		}
		if err != nil {
			return nil, i, err
		}
		ranges = append(ranges, parsed)
	}
	return ranges, 0, nil
}

// OfClient returns a client's address in the form that ranges contain. A socket
// for both families gives IPv4 addresses inside IPv6 ones.
func OfClient(address netip.Addr) netip.Addr { return address.Unmap().WithZone("") }
