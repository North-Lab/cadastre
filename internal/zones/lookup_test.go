package zones_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

// The names and most answers are the worked example of RFC 4592, section 2.2.1.
func rfc4592(t *testing.T) *zones.Store {
	store := zones.NewStore()
	apply(t, store,
		zone("z", "example"),
		set("z", "1", "example", "NS", "ns.example.com.", "ns.example.net."),
		set("z", "2", "*.example", "TXT", `"this is a wildcard"`),
		set("z", "3", "*.example", "MX", "10 host1.example."),
		set("z", "4", "sub.*.example", "TXT", `"this is not a wildcard"`),
		set("z", "5", "host1.example", "A", "192.0.2.1"),
		set("z", "6", "_ssh._tcp.host1.example", "TXT", `"stands in for SRV"`),
		set("z", "7", "_ssh._tcp.host2.example", "TXT", `"stands in for SRV"`),
		set("z", "8", "subdel.example", "NS", "ns.example.com.", "ns.subdel.example."),
		set("z", "9", "ns.subdel.example", "A", "192.0.2.53"),
	)
	return store
}

func TestLookup(t *testing.T) {
	t.Parallel()
	const none = ""
	store := rfc4592(t)
	apply(t, store,
		zone("child", "child.example"),
		set("child", "c1", "www.child.example", "A", "192.0.2.80"),
		set("z", "10", "alias.example", "CNAME", "middle.example."),
		set("z", "11", "middle.example", "CNAME", "HOST1.example."),
		set("z", "12", "out.example", "CNAME", "www.elsewhere.test."),
		set("z", "13", "broken.example", "CNAME", "gone.host1.example."),
		set("z", "14", "untyped.example", "CNAME", "host1.example."),
		set("z", "15", "loop1.example", "CNAME", "loop2.example."),
		set("z", "16", "loop2.example", "CNAME", "loop1.example."),
		set("z", "17", "across.example", "CNAME", "www.child.example."),
		set("z", "18", "delegated.example", "CNAME", "www.subdel.example."),
		set("z", "19", "deep.wild.example", "TXT", `"x"`),
		set("z", "20", "*.wild.example", "CNAME", "a.wild.example."),
	)
	for _, test := range []struct {
		name       wire.Name
		recordType wire.Type
		code       wire.Code
		answer     string
		authority  string
		elsewhere  wire.Name
	}{
		{"host1.example.", wire.TypeA, wire.Success, "host1.example.", none, none},
		{"HOST1.Example.", wire.TypeA, wire.Success, "HOST1.Example.", none, none},
		{"host3.example.", wire.TypeMX, wire.Success, "host3.example.", none, none},
		{"host3.example.", wire.TypeA, wire.Success, none, "example.", none},
		{"foo.bar.example.", wire.TypeTXT, wire.Success, "foo.bar.example.", none, none},
		{"*.example.", wire.TypeMX, wire.Success, "*.example.", none, none},
		{"host1.example.", wire.TypeMX, wire.Success, none, "example.", none},
		{"sub.*.example.", wire.TypeMX, wire.Success, none, "example.", none},
		{"ghost.*.example.", wire.TypeMX, wire.NameError, none, "example.", none},
		{"_telnet._tcp.host1.example.", wire.TypeTXT, wire.NameError, none, "example.", none},
		{"host2.example.", wire.TypeTXT, wire.Success, none, "example.", none},
		{"_tcp.host2.example.", wire.TypeTXT, wire.Success, none, "example.", none},
		{"example.", wire.TypeNS, wire.Success, "example. example.", none, none},
		{"example.", wire.TypeSOA, wire.Success, "example.", none, none},
		{"example.", wire.TypeA, wire.Success, none, "example.", none},
		{"example.", wire.TypeANY, wire.Success, "example. example. example.", none, none},

		{"host.subdel.example.", wire.TypeA, wire.Success, none, "subdel.example. subdel.example.", none},
		{"subdel.example.", wire.TypeNS, wire.Success, none, "subdel.example. subdel.example.", none},
		{"subdel.example.", wire.TypeDS, wire.Success, none, "example.", none},
		{"x.subdel.example.", wire.TypeDS, wire.Success, none, "subdel.example. subdel.example.", none},

		{"alias.example.", wire.TypeA, wire.Success, "alias.example. middle.example. HOST1.example.", none, none},
		{"alias.example.", wire.TypeCNAME, wire.Success, "alias.example.", none, none},
		{"alias.example.", wire.TypeANY, wire.Success, "alias.example.", none, none},
		{"untyped.example.", wire.TypeAAAA, wire.Success, "untyped.example.", "example.", none},
		{"broken.example.", wire.TypeA, wire.NameError, "broken.example.", "example.", none},
		{"out.example.", wire.TypeA, wire.Success, "out.example.", none, "www.elsewhere.test."},
		{"loop1.example.", wire.TypeA, wire.Success, "loop1.example. loop2.example.", none, none},
		{"across.example.", wire.TypeA, wire.Success, "across.example. www.child.example.", none, none},
		{"delegated.example.", wire.TypeA, wire.Success, "delegated.example.", "subdel.example. subdel.example.", none},
		{"b.wild.example.", wire.TypeA, wire.Success, "b.wild.example. a.wild.example.", none, none},
		{"x.deep.wild.example.", wire.TypeA, wire.NameError, none, "example.", none},

		{"nothing.child.example.", wire.TypeTXT, wire.NameError, none, "child.example.", none},
		{"child.example.", wire.TypeDS, wire.Success, none, "example.", none},
		{"example.", wire.TypeDS, wire.Success, none, "example.", none},
	} {
		got, elsewhere := store.Lookup(wire.Query{Name: test.name, Type: test.recordType})
		if elsewhere != test.elsewhere || got.Code != test.code || owners(got.Answer) != test.answer || owners(got.Authority) != test.authority {
			t.Errorf("%s type %d: elsewhere %q, code %d, answer %q, authority %q; want %+v",
				test.name, test.recordType, elsewhere, got.Code, owners(got.Answer), owners(got.Authority), test)
		}
	}
}

func owners(records []wire.Record) string {
	var names []string
	for _, r := range records {
		names = append(names, string(r.Name))
	}
	return strings.Join(names, " ")
}

func TestReferralIsNotAuthoritativeAndCarriesGlue(t *testing.T) {
	t.Parallel()
	got, _ := rfc4592(t).Lookup(wire.Query{Name: "host.subdel.example.", Type: wire.TypeA})
	if got.Authoritative || owners(got.Additional) != "ns.subdel.example." {
		t.Errorf("authoritative %v, additional %q", got.Authoritative, owners(got.Additional))
	}
}

func TestNameInNoZoneIsNotLocal(t *testing.T) {
	t.Parallel()
	for _, name := range []wire.Name{".", "test.", "notexample.", "example.test."} {
		if got, elsewhere := rfc4592(t).Lookup(wire.Query{Name: name, Type: wire.TypeA}); elsewhere != name || len(got.Answer) > 0 {
			t.Errorf("%s: %+v, and elsewhere %q", name, got, elsewhere)
		}
	}
}

func TestOverlayAnswersOnlyForNamesWithRecordSets(t *testing.T) {
	t.Parallel()
	overlay := func(id, name string) zones.Change {
		change := zone(id, name)
		change.Zone.Overlay = true
		return change
	}
	store := zones.NewStore()
	apply(t, store,
		overlay("o", "example"),
		set("o", "1", "www.example", "A", "192.0.2.1"),
		set("o", "2", "a.empty.example", "A", "192.0.2.1"),
		set("o", "3", "*.wild.example", "A", "192.0.2.1"),
		set("o", "4", "a.b.wild.example", "A", "192.0.2.1"),
		set("o", "5", "cut.example", "NS", "ns.cut.example."),
		set("o", "6", "alias.example", "CNAME", "Other.example."),
		set("o", "7", "loop.example", "CNAME", "loop.example."),
		set("o", "8", "moved.example", "DNAME", "www.example."),
		set("o", "9", "signed.example", "DS", "60485 13 2 0123456789abcdef"),
		zone("signed", "signed.example"),
		set("o", "10", "shadowed.example", "A", "192.0.2.1"),
		zone("shadowed", "shadowed.example"),
		zone("child", "child.example"),
		overlay("below", "below.child.example"),
		overlay("full", "full.test"),
		set("full", "f1", "full.test", "MX", "10 mail.full.test."),
	)
	for _, test := range []struct {
		name       wire.Name
		recordType wire.Type
		elsewhere  bool
	}{
		{"www.example.", wire.TypeA, false},
		{"www.example.", wire.TypeAAAA, false},
		{"below.www.example.", wire.TypeA, true},
		{"other.example.", wire.TypeA, true},

		{"example.", wire.TypeSOA, false},
		{"example.", wire.TypeA, true},
		{"example.", wire.TypeNS, true},
		{"example.", wire.TypeDS, true},
		{"example.", wire.TypeANY, true},
		{"full.test.", wire.TypeA, false},
		{"full.test.", wire.TypeSOA, false},

		{"empty.example.", wire.TypeA, true},
		{"a.empty.example.", wire.TypeA, false},
		{"wild.example.", wire.TypeA, true},
		{"x.wild.example.", wire.TypeAAAA, false},
		{"x.y.wild.example.", wire.TypeA, false},
		{"b.wild.example.", wire.TypeA, true},
		{"c.b.wild.example.", wire.TypeA, true},

		{"x.cut.example.", wire.TypeA, false},
		{"cut.example.", wire.TypeDS, false},
		{"loop.example.", wire.TypeA, false},
		{"moved.example.", wire.TypeA, false},
		{"signed.example.", wire.TypeDS, false},
		{"shadowed.example.", wire.TypeDS, false},

		{"child.example.", wire.TypeA, false},
		{"child.example.", wire.TypeDS, true},
		{"x.child.example.", wire.TypeDS, false},
		{"x.child.example.", wire.TypeA, false},
		{"below.child.example.", wire.TypeA, true},
		{"below.child.example.", wire.TypeDS, false},
		{"x.below.child.example.", wire.TypeA, true},
	} {
		got, elsewhere := store.Lookup(wire.Query{Name: test.name, Type: test.recordType})
		if (elsewhere == test.name) != test.elsewhere || elsewhere != "" && !test.elsewhere || test.elsewhere && len(got.Answer)+len(got.Authority) > 0 {
			t.Errorf("%s type %d: elsewhere %q, %+v; want elsewhere %v", test.name, test.recordType, elsewhere, got, test.elsewhere)
		}
	}
	if got, elsewhere := store.Lookup(wire.Query{Name: "alias.example.", Type: wire.TypeA}); elsewhere != "Other.example." || owners(got.Answer) != "alias.example." {
		t.Errorf("a CNAME to a name that the zone does not hold: elsewhere %q, %+v", elsewhere, got)
	}
}

func TestDeletingTheLastRecordSetBelowANameRemovesTheName(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z", "example"), set("z", "1", "a.b.example", "A", "192.0.2.1"), set("z", "2", "c.b.example", "A", "192.0.2.1"))
	remove := func(id string) zones.Change {
		return zones.Change{Operation: zones.DeleteRecordSet, RecordSet: &zones.RecordSet{ID: id, ZoneID: "z"}}
	}
	for i, want := range []wire.Code{wire.Success, wire.Success, wire.NameError} {
		if got, _ := store.Lookup(wire.Query{Name: "b.example.", Type: wire.TypeA}); got.Code != want {
			t.Errorf("code %d after %d deletions, want %d", got.Code, i, want)
		}
		if i < 2 {
			apply(t, store, remove(fmt.Sprint(i+1)))
		}
	}
}

func TestNegativeAnswerIsRememberedNoLongerThanTheSOA(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	short := zone("z", "example")
	short.Zone.SOA.TTL, short.Zone.SOA.NegativeTTL = 60, 300
	apply(t, store, short)
	got, _ := store.Lookup(wire.Query{Name: "absent.example.", Type: wire.TypeA})
	if len(got.Authority) != 1 || got.Authority[0].TTL != 60 {
		t.Errorf("authority %+v, want an SOA with a TTL of 60", got.Authority)
	}
}
