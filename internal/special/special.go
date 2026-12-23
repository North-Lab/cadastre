// Package special answers names that mean something only on the local network, or
// nothing in DNS at all, so that nobody outside is asked for them. ADR 0007 lists
// them with what each one does and why.
package special

import (
	"fmt"
	"maps"
	"slices"

	"github.com/North-Lab/cadastre/internal/wire"
)

// ttl is what RFC 6303, section 3, has in its example.
const ttl = 3 * 60 * 60

type kind int

const (
	// emptyZone has no names except its own.
	emptyZone kind = iota
	// emptyZoneExceptDS is one whose DS question is forwarded, because the public
	// answer proves to a client that the zone may be unsigned.
	emptyZoneExceptDS
	// noData is a domain in which no name has any records, but none is denied either.
	noData
	// nonexistent is a domain that does not exist, and neither does its own name.
	nonexistent
	loopback
)

var domains = func() map[wire.Name]kind {
	byName := map[wire.Name]kind{
		"home.arpa.":               emptyZoneExceptDS,
		"service.arpa.":            emptyZoneExceptDS,
		"resolver.arpa.":           noData,
		"localhost.":               loopback,
		"invalid.":                 nonexistent,
		"test.":                    nonexistent,
		"local.":                   nonexistent,
		"onion.":                   nonexistent,
		"internal.":                nonexistent,
		"9.3.3.3.3.eth-addr.arpa.": nonexistent,

		"0.in-addr.arpa.":               emptyZone,
		"10.in-addr.arpa.":              emptyZone,
		"127.in-addr.arpa.":             emptyZone,
		"254.169.in-addr.arpa.":         emptyZone,
		"168.192.in-addr.arpa.":         emptyZone,
		"2.0.192.in-addr.arpa.":         emptyZone,
		"100.51.198.in-addr.arpa.":      emptyZone,
		"113.0.203.in-addr.arpa.":       emptyZone,
		"255.255.255.255.in-addr.arpa.": emptyZone,

		"0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa.": emptyZone,
		"1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa.": emptyZone,
		"d.f.ip6.arpa.":             emptyZone,
		"8.e.f.ip6.arpa.":           emptyZone,
		"9.e.f.ip6.arpa.":           emptyZone,
		"a.e.f.ip6.arpa.":           emptyZone,
		"b.e.f.ip6.arpa.":           emptyZone,
		"8.b.d.0.1.0.0.2.ip6.arpa.": emptyZone,
	}
	addRange := func(first, last int, below string) {
		for i := first; i <= last; i++ {
			byName[wire.Name(fmt.Sprintf("%d.%s", i, below))] = emptyZone
		}
	}
	addRange(16, 31, "172.in-addr.arpa.")
	addRange(64, 127, "100.in-addr.arpa.")
	return byName
}()

var (
	nobody       = wire.Must(wire.ParseMailbox("nobody.invalid."))
	loopbackIPv4 = wire.Must(wire.ParseData(wire.TypeA, "127.0.0.1"))
	loopbackIPv6 = wire.Must(wire.ParseData(wire.TypeAAAA, "::1"))
)

// Domains returns every domain whose names are special, in a fixed order.
func Domains() []wire.Name { return slices.Sorted(maps.Keys(domains)) }

// Answer answers a question about a special name. It returns false for any other
// name, and for a question that has to be forwarded although its name is special.
func Answer(q wire.Query) (wire.Response, bool) {
	name := q.Name.Key()
	domain, k, ok := find(name)
	isApex := name == domain
	if !ok || k == emptyZoneExceptDS && isApex && q.Type == wire.TypeDS {
		return wire.Response{}, false
	}
	response := wire.Response{Authoritative: true}
	switch k {
	case loopback:
		response.Answer = matching(q, loopbackIPv4, loopbackIPv6)
	case noData:
	case nonexistent:
		response.Code = wire.NameError
	case emptyZone, emptyZoneExceptDS:
		if isApex {
			response.Answer = matching(q, soa(domain), wire.Must(wire.ParseData(wire.TypeNS, string(domain))))
		} else {
			response.Code = wire.NameError
		}
	}
	if len(response.Answer) == 0 {
		response.Authority = []wire.Record{{Name: domain, TTL: ttl, Data: soa(domain)}}
	}
	return response, true
}

func find(name wire.Name) (domain wire.Name, k kind, ok bool) {
	for domain, more := name, true; more; domain, more = domain.Parent() {
		if k, ok := domains[domain]; ok {
			return domain, k, true
		}
	}
	return "", 0, false
}

func matching(q wire.Query, all ...wire.Data) []wire.Record {
	var records []wire.Record
	for _, data := range all {
		if q.Type == data.Type() || q.Type == wire.TypeANY {
			records = append(records, wire.Record{Name: q.Name, TTL: ttl, Data: data})
		}
	}
	return records
}

// soa has the values of the empty zone in RFC 6303, section 3.
func soa(domain wire.Name) wire.Data {
	return wire.SOA{PrimaryServer: domain, Mailbox: nobody, Serial: 1, Refresh: 3600, Retry: 1200, Expire: 604800, NegativeTTL: ttl}.Data()
}
