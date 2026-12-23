package wire

import (
	"net/netip"
	"testing"
)

func TestReverseName(t *testing.T) {
	t.Parallel()
	for address, want := range map[string]Name{
		"192.0.2.10":              "10.2.0.192.in-addr.arpa.",
		"10.0.0.255":              "255.0.0.10.in-addr.arpa.",
		"4321:0:1:2:3:4:567:89ab": "b.a.9.8.7.6.5.0.4.0.0.0.3.0.0.0.2.0.0.0.1.0.0.0.0.0.0.0.1.2.3.4.ip6.arpa.",
		"::ffff:192.0.2.1":        "1.0.2.0.0.0.0.c.f.f.f.f.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa.",
	} {
		if got := ReverseName(netip.MustParseAddr(address)); got != want || !got.IsReverse() {
			t.Errorf("%s has the name %q, want %q", address, got, want)
		}
	}
	for _, name := range []Name{".", "arpa.", "home.example.", "xin-addr.arpa."} {
		if name.IsReverse() {
			t.Errorf("%q is taken for a reverse name", name)
		}
	}
}
