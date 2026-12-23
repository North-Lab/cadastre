package replay

import (
	"net/netip"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/special"
	"github.com/North-Lab/cadastre/internal/wire"
)

// specialQuestions are about special names. Two servers often treat them differently,
// and a capture can lack them. Of the reverse domains they have only some, because
// two ranges alone are eighty.
var specialQuestions = func() []Question {
	var questions []Question
	for _, address := range []string{
		"0.0.0.0", "10.0.0.1", "100.64.0.1", "127.0.0.1", "169.254.0.1", "172.16.0.1", "192.0.2.1", "192.168.0.1",
		"198.51.100.1", "203.0.113.1", "255.255.255.255", "::", "::1", "2001:db8::1", "fd00::1", "fe80::1",
	} {
		questions = append(questions, Question{wire.ReverseName(netip.MustParseAddr(address)), wire.TypePTR})
	}
	for _, zone := range []wire.Name{"10.in-addr.arpa.", "168.192.in-addr.arpa.", "d.f.ip6.arpa."} {
		questions = append(questions, Question{zone, wire.TypePTR})
	}
	names := []wire.Name{"localhost.", "home.arpa."}
	for _, domain := range special.Domains() {
		if !strings.HasSuffix(string(domain), ".in-addr.arpa.") && !strings.HasSuffix(string(domain), ".ip6.arpa.") {
			names = append(names, "name."+domain)
		}
	}
	for _, name := range names {
		questions = append(questions, Question{name, wire.TypeA}, Question{name, wire.TypeAAAA})
	}
	return questions
}()

// special returns the special questions that were not captured.
func (c *Captured) special() []Question {
	return slices.DeleteFunc(slices.Clone(specialQuestions), func(q Question) bool { return c.has(q) })
}

// ToAsk returns every question of a replay: the captured ones, and the special ones.
func (c *Captured) ToAsk() []Question { return slices.Concat(c.Questions, c.special()) }
