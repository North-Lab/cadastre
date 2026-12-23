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
	}{
		{"host1.example.", wire.TypeA, wire.Success, "host1.example.", none},
		{"HOST1.Example.", wire.TypeA, wire.Success, "HOST1.Example.", none},
		{"host3.example.", wire.TypeMX, wire.Success, "host3.example.", none},
		{"host3.example.", wire.TypeA, wire.Success, none, "example."},
		{"foo.bar.example.", wire.TypeTXT, wire.Success, "foo.bar.example.", none},
		{"*.example.", wire.TypeMX, wire.Success, "*.example.", none},
		{"host1.example.", wire.TypeMX, wire.Success, none, "example."},
		{"sub.*.example.", wire.TypeMX, wire.Success, none, "example."},
		{"ghost.*.example.", wire.TypeMX, wire.NameError, none, "example."},
		{"_telnet._tcp.host1.example.", wire.TypeTXT, wire.NameError, none, "example."},
		{"host2.example.", wire.TypeTXT, wire.Success, none, "example."},
		{"_tcp.host2.example.", wire.TypeTXT, wire.Success, none, "example."},
		{"example.", wire.TypeNS, wire.Success, "example. example.", none},
		{"example.", wire.TypeSOA, wire.Success, "example.", none},
		{"example.", wire.TypeA, wire.Success, none, "example."},
		{"example.", wire.TypeANY, wire.Success, "example. example. example.", none},

		{"host.subdel.example.", wire.TypeA, wire.Success, none, "subdel.example. subdel.example."},
		{"subdel.example.", wire.TypeNS, wire.Success, none, "subdel.example. subdel.example."},
		{"subdel.example.", wire.TypeDS, wire.Success, none, "example."},
		{"x.subdel.example.", wire.TypeDS, wire.Success, none, "subdel.example. subdel.example."},

		{"alias.example.", wire.TypeA, wire.Success, "alias.example. middle.example. HOST1.example.", none},
		{"alias.example.", wire.TypeCNAME, wire.Success, "alias.example.", none},
		{"alias.example.", wire.TypeANY, wire.Success, "alias.example.", none},
		{"untyped.example.", wire.TypeAAAA, wire.Success, "untyped.example.", "example."},
		{"broken.example.", wire.TypeA, wire.NameError, "broken.example.", "example."},
		{"out.example.", wire.TypeA, wire.Success, "out.example.", none},
		{"loop1.example.", wire.TypeA, wire.Success, "loop1.example. loop2.example.", none},
		{"across.example.", wire.TypeA, wire.Success, "across.example. www.child.example.", none},
		{"delegated.example.", wire.TypeA, wire.Success, "delegated.example.", "subdel.example. subdel.example."},
		{"b.wild.example.", wire.TypeA, wire.Success, "b.wild.example. a.wild.example.", none},
		{"x.deep.wild.example.", wire.TypeA, wire.NameError, none, "example."},

		{"nothing.child.example.", wire.TypeTXT, wire.NameError, none, "child.example."},
		{"child.example.", wire.TypeDS, wire.Success, none, "example."},
		{"example.", wire.TypeDS, wire.Success, none, "example."},
	} {
		got, local := store.Lookup(wire.Query{Name: test.name, Type: test.recordType})
		if !local || got.Code != test.code || ownerNames(got.Answer) != test.answer || ownerNames(got.Authority) != test.authority {
			t.Errorf("%s type %d: local %v, code %d, answer %q, authority %q; want %+v",
				test.name, test.recordType, local, got.Code, ownerNames(got.Answer), ownerNames(got.Authority), test)
		}
	}
}

func ownerNames(records []wire.Record) string {
	var names []string
	for _, r := range records {
		names = append(names, string(r.Name))
	}
	return strings.Join(names, " ")
}

func TestReferralIsNotAuthoritativeAndCarriesGlue(t *testing.T) {
	t.Parallel()
	got, _ := rfc4592(t).Lookup(wire.Query{Name: "host.subdel.example.", Type: wire.TypeA})
	if got.Authoritative || ownerNames(got.Additional) != "ns.subdel.example." {
		t.Errorf("authoritative %v, additional %q", got.Authoritative, ownerNames(got.Additional))
	}
}

func TestNameInNoZoneIsNotLocal(t *testing.T) {
	t.Parallel()
	for _, name := range []wire.Name{".", "test.", "notexample.", "example.test."} {
		if got, local := rfc4592(t).Lookup(wire.Query{Name: name, Type: wire.TypeA}); local {
			t.Errorf("%s: %+v", name, got)
		}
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
