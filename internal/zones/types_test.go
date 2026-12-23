package zones_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func TestDNAMERedirectsTheNamesBelowIt(t *testing.T) {
	t.Parallel()
	long := strings.Repeat(strings.Repeat("a", 60)+".", 3)
	store := zones.NewStore()
	apply(t, store,
		zone("z", "example"), zone("other", "other.test"), zone("root", "."),
		set("z", "1", "old.example", "DNAME", "new.example."),
		set("z", "2", "old.example", "A", "192.0.2.1"),
		set("z", "3", "www.new.example", "A", "192.0.2.2"),
		set("z", "4", "away.example", "DNAME", "elsewhere.other.test."),
		set("z", "5", "long.example", "DNAME", long+"example."),
		set("z", "6", "loop.example", "DNAME", "loop.example."),
		set("z", "7", "top.example", "DNAME", "."),
		set("root", "8", "host", "A", "192.0.2.3"),
		set("z", "9", "www.new.example", "TXT", "\"x\""),
		set("z", "10", "twice.example", "DNAME", "hop.example."),
		set("z", "11", "www.hop.example", "CNAME", "end.twice.example."),
		set("z", "12", "end.hop.example", "A", "192.0.2.4"),
	)
	for _, test := range []struct {
		name       wire.Name
		recordType wire.Type
		code       wire.Code
		answer     string
		authority  string
	}{
		{"Www.OLD.example.", wire.TypeA, wire.Success, "old.example. Www.OLD.example. Www.new.example.", ""},
		{"www.old.example.", wire.TypeCNAME, wire.Success, "old.example. www.old.example.", ""},
		{"www.old.example.", wire.TypeANY, wire.Success, "old.example. www.old.example.", ""},
		{"a.b.old.example.", wire.TypeA, wire.NameError, "old.example. a.b.old.example.", "example."},
		{"old.example.", wire.TypeA, wire.Success, "old.example.", ""},
		{"old.example.", wire.TypeDNAME, wire.Success, "old.example.", ""},
		{"x.away.example.", wire.TypeA, wire.NameError, "away.example. x.away.example.", "other.test."},
		{wire.Name(long + "long.example."), wire.TypeA, wire.NameTooLong, "long.example.", ""},
		{"x.loop.example.", wire.TypeA, wire.Success, "loop.example. x.loop.example.", ""},
		{"host.top.example.", wire.TypeA, wire.Success, "top.example. host.top.example. host.", ""},
		{"www.twice.example.", wire.TypeA, wire.Success, "twice.example. www.twice.example. www.hop.example. end.twice.example. end.hop.example.", ""},
	} {
		got, local := store.Lookup(wire.Query{Name: test.name, Type: test.recordType})
		if !local || got.Code != test.code || owners(got.Answer) != test.answer || owners(got.Authority) != test.authority {
			t.Errorf("%s %s: local %v, code %d, answer %q, authority %q; want %+v",
				test.name, test.recordType, local, got.Code, owners(got.Answer), owners(got.Authority), test)
		}
	}
}

func TestDSIsAnsweredByTheZoneAbove(t *testing.T) {
	t.Parallel()
	const digest = "60485 13 2 0123456789abcdef"
	store := zones.NewStore()
	apply(t, store,
		zone("z", "example"), zone("child", "child.example"),
		set("z", "1", "child.example", "DS", digest),
		set("z", "2", "cut.example", "NS", "ns.elsewhere.test."),
		set("z", "3", "cut.example", "DS", digest),
	)
	for _, name := range []wire.Name{"child.example.", "cut.example."} {
		if got, _ := store.Lookup(wire.Query{Name: name, Type: wire.TypeDS}); owners(got.Answer) != string(name) || len(got.Authority) != 0 || !got.Authoritative {
			t.Errorf("%s answers %+v", name, got)
		}
	}
}

func TestTypesThatCannotBeWhereTheyAreWantedAreRefused(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store,
		zone("z", "example"),
		set("z", "1", "dname.example", "DNAME", "new.example."),
		set("z", "2", "cut.example", "NS", "ns.example."),
		set("z", "3", "a.b.example", "A", "192.0.2.1"),
		set("z", "4", "alias.example", "CNAME", "a.b.example."),
	)
	for _, test := range []struct {
		name, recordType, value, field, reason string
	}{
		{"x.y.dname.example", "A", "192.0.2.1", "name", `below "dname.example"`},
		{"dname.example", "NS", "ns.example.", "type", "DNAME"},
		{"dname.example", "CNAME", "x.example.", "type", "CNAME"},
		{"cut.example", "DNAME", "new.example.", "type", "NS"},
		{"b.example", "DNAME", "new.example.", "type", "names below it"},
		{"example", "DNAME", "new.test.", "type", "names below it"},
		{"alias.example", "SRV", "0 0 1 x.example.", "type", "CNAME"},
		{"*.example", "DNAME", "new.example.", "type", "wildcard"},
		{"example", "DS", "1 13 2 00", "type", "zone above"},
	} {
		_, err := store.Apply(set("z", "new", test.name, test.recordType, test.value))
		var problem *zones.Problem
		if !errors.As(err, &problem) || problem.Field != test.field || !strings.Contains(problem.Reason, test.reason) {
			t.Errorf("%s %s: %v, want a problem with the %s about %q", test.name, test.recordType, err, test.field, test.reason)
		}
	}
	two := set("z", "new", "two.example", "DNAME", "a.example.", "b.example.")
	if _, err := store.Apply(two); err == nil || !strings.Contains(err.Error(), "only one DNAME") {
		t.Errorf("two DNAMEs: %v", err)
	}
	apex := zones.NewStore()
	apply(t, apex, zone("z", "example"), set("z", "1", "example", "NS", "ns.test."), set("z", "2", "example", "DNAME", "new.test."))
	if got, _ := apex.Lookup(wire.Query{Name: "x.example.", Type: wire.TypeA}); owners(got.Answer) != "example. x.example." {
		t.Errorf("a DNAME at the top of a zone answers %+v", got)
	}
}

func TestADNAMEThatPointsBelowItselfEndsSoon(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z", "example"), set("z", "1", "d.example", "DNAME", "x.d.example."))
	got, _ := store.Lookup(wire.Query{Name: "www.d.example.", Type: wire.TypeA})
	if got.Code != wire.Success || len(got.Answer) < 2 || len(got.Answer) > 20 {
		t.Errorf("code %d and %d records", got.Code, len(got.Answer))
	}
}

func TestDSBelowADelegationIsReferred(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store,
		zone("z", "example"), zone("below", "a.cut.example"),
		set("z", "1", "cut.example", "NS", "ns.elsewhere.test."),
	)
	got, _ := store.Lookup(wire.Query{Name: "a.cut.example.", Type: wire.TypeDS})
	if got.Authoritative || len(got.Answer) != 0 || owners(got.Authority) != "cut.example." {
		t.Errorf("answers %+v", got)
	}
}
