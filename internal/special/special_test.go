package special_test

import (
	"net/netip"
	"testing"

	"github.com/North-Lab/cadastre/internal/special"
	"github.com/North-Lab/cadastre/internal/wire"
)

func TestReverseNamesAreSpecialExactlyInTheLocalRanges(t *testing.T) {
	t.Parallel()
	for _, r := range []struct{ before, first, last, after string }{
		{"", "0.0.0.0", "0.255.255.255", "1.0.0.0"},
		{"9.255.255.255", "10.0.0.0", "10.255.255.255", "11.0.0.0"},
		{"100.63.255.255", "100.64.0.0", "100.127.255.255", "100.128.0.0"},
		{"126.255.255.255", "127.0.0.0", "127.255.255.255", "128.0.0.0"},
		{"169.253.255.255", "169.254.0.0", "169.254.255.255", "169.255.0.0"},
		{"172.15.255.255", "172.16.0.0", "172.31.255.255", "172.32.0.0"},
		{"192.0.1.255", "192.0.2.0", "192.0.2.255", "192.0.3.0"},
		{"192.167.255.255", "192.168.0.0", "192.168.255.255", "192.169.0.0"},
		{"198.51.99.255", "198.51.100.0", "198.51.100.255", "198.51.101.0"},
		{"203.0.112.255", "203.0.113.0", "203.0.113.255", "203.0.114.0"},
		{"255.255.255.254", "255.255.255.255", "255.255.255.255", ""},
		{"", "::", "::1", "::2"},
		{"2001:db7:ffff:ffff:ffff:ffff:ffff:ffff", "2001:db8::", "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff", "2001:db9::"},
		{"fcff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "fd00::", "fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "fe00::"},
		{"fe7f:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "fe80::", "febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "fec0::"},
	} {
		for address, want := range map[string]bool{r.before: false, r.first: true, r.last: true, r.after: false} {
			if address == "" {
				continue
			}
			name := wire.ReverseName(netip.MustParseAddr(address))
			if _, got := special.Answer(wire.Query{Name: name, Type: wire.TypePTR}); got != want {
				t.Errorf("the name of %s is special: %v, want %v", address, got, want)
			}
		}
	}
	for i := range 256 {
		for block, want := range map[byte]bool{172: i >= 16 && i <= 31, 100: i >= 64 && i <= 127} {
			address := netip.AddrFrom4([4]byte{block, byte(i), 3, 4})
			if _, got := special.Answer(wire.Query{Name: wire.ReverseName(address), Type: wire.TypePTR}); got != want {
				t.Errorf("the name of %s is special: %v, want %v", address, got, want)
			}
		}
	}
}
