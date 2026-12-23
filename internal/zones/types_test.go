package zones_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/problem"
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
		if !local || got.Code != test.code || ownerNames(got.Answer) != test.answer || ownerNames(got.Authority) != test.authority {
			t.Errorf("%s %s: local %v, code %d, answer %q, authority %q; want %+v",
				test.name, test.recordType, local, got.Code, ownerNames(got.Answer), ownerNames(got.Authority), test)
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
		if got, _ := store.Lookup(wire.Query{Name: name, Type: wire.TypeDS}); ownerNames(got.Answer) != string(name) || len(got.Authority) != 0 || !got.Authoritative {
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
		{"dname.example", "CNAME", "x.example.", "type", `"dname.example." cannot have a CNAME, because it has other record sets: DNAME`},
		{"example", "CNAME", "x.example.", "type", `"example." cannot have a CNAME, because it is the zone's own name`},
		{"cut.example", "DNAME", "new.example.", "type", `"cut.example." cannot have both a DNAME and an NS`},
		{"b.example", "DNAME", "new.example.", "type", `"b.example." cannot have a DNAME while names below it`},
		{"example", "DNAME", "new.test.", "type", "names below it"},
		{"alias.example", "SRV", "0 0 1 x.example.", "type", `"alias.example." cannot have a record set of type SRV, because it has a CNAME`},
		{"example", "DS", "1 13 2 00", "type", `"example." cannot have a DS`},
	} {
		_, err := store.Apply(writer, set("z", "new", test.name, test.recordType, test.value))
		var problem *problem.Problem
		if !errors.As(err, &problem) || problem.Field != test.field || !strings.Contains(problem.Reason, test.reason) {
			t.Errorf("%s %s: %v, want a problem with the %s about %q", test.name, test.recordType, err, test.field, test.reason)
		}
	}
	apex := zones.NewStore()
	apply(t, apex, zone("z", "example"), set("z", "1", "example", "NS", "ns.test."), set("z", "2", "example", "DNAME", "new.test."))
	if got, _ := apex.Lookup(wire.Query{Name: "x.example.", Type: wire.TypeA}); ownerNames(got.Answer) != "example. x.example." {
		t.Errorf("a DNAME at the top of a zone answers %+v", got)
	}
}

func TestTypesThatCanNeverBeAsWantedFailTheCheck(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		change        zones.Change
		field, reason string
	}{
		{set("z", "new", "*.example", "DNAME", "new.example."), "type", "wildcard"},
		{set("z", "new", "two.example", "DNAME", "a.example.", "b.example."), "values", "only one DNAME"},
	} {
		err := test.change.Check()
		var problem *problem.Problem
		if !errors.As(err, &problem) || problem.Field != test.field || !strings.Contains(problem.Reason, test.reason) {
			t.Errorf("%+v: %v, want a problem with the %s about %q", test.change.RecordSet, err, test.field, test.reason)
		}
	}
}

func TestAChangeThatFailsItsCheckIsUnreadableAndNotRefused(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z", "example"))
	for _, change := range []zones.Change{
		set("z", "1", "a.example", "FUTURE", "x"),
		set("z", "1", "a.example", "A", "x"),
		zone("other", "a..example"),
	} {
		_, err := store.Apply(writer, change)
		var refusal *problem.Problem
		if err == nil || errors.As(err, &refusal) {
			t.Errorf("%+v: %v, want an error that is not a refusal", change, err)
		}
	}
}

func TestSameValuesIgnoresOrderAndSpelling(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		recordType string
		a, b       []string
		same       bool
	}{
		{"AAAA", []string{"2001:db8::1", "2001:db8::2"}, []string{"2001:DB8::2", "2001:DB8:0::1"}, true},
		{"AAAA", []string{"2001:db8::1", "2001:db8::2"}, []string{"2001:db8::1"}, false},
		{"MX", []string{"10 a.example."}, []string{"10 b.example."}, false},
		{"MX", []string{"x"}, []string{"x"}, false},
		{"FUTURE", []string{"x"}, []string{"x"}, false},
	} {
		if got := zones.SameValues(test.recordType, test.a, test.b); got != test.same {
			t.Errorf("%s %q and %q are the same: %v", test.recordType, test.a, test.b, got)
		}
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
	if got.Authoritative || len(got.Answer) != 0 || ownerNames(got.Authority) != "cut.example." {
		t.Errorf("answers %+v", got)
	}
}
