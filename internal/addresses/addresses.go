// Package addresses reads address ranges as people write them, and compares
// clients with them.
package addresses

import (
	"fmt"
	"net/netip"
	"slices"
)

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
