package settings_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
)

func rule(operation settings.Operation, id, domain string, upstreams ...string) settings.Change {
	return settings.Change{Operation: operation, ForwardingRule: &settings.ForwardingRule{ID: id, Domain: domain, UpstreamIDs: upstreams}}
}

func onlyForRules(c settings.Change) settings.Change {
	c.Upstream.OnlyForRules = true
	return c
}

// storeWith has the upstreams 1, 2 and 3, whose addresses end in the same
// number and whose names are in the opposite order. Only 1 is a default one.
func storeWith(t *testing.T, changes ...settings.Change) *settings.Store {
	t.Helper()
	store := settings.NewStore()
	apply(t, store, upstream(settings.CreateUpstream, "1", "c", "192.0.2.1"))
	apply(t, store, onlyForRules(upstream(settings.CreateUpstream, "2", "b", "192.0.2.2")))
	apply(t, store, onlyForRules(upstream(settings.CreateUpstream, "3", "a", "192.0.2.3")))
	for _, c := range changes {
		apply(t, store, c)
	}
	return store
}

// route gives the domain of the rule for a name and the last digits of the addresses to ask.
func route(store *settings.Store, name wire.Name) string {
	rule, servers := store.Route(name)
	domain, _, _ := strings.Cut(rule, " ")
	text := domain + ":"
	for _, s := range servers {
		address := s.Address.Addr().String()
		text += address[len(address)-1:]
	}
	return text
}

func requireRoutes(t *testing.T, store *settings.Store, want map[wire.Name]string) {
	t.Helper()
	for name, want := range want {
		if got := route(store, name); got != want {
			t.Errorf("%s goes to %s, want %s", name, got, want)
		}
	}
}

func TestMostSpecificRuleChoosesTheUpstreams(t *testing.T) {
	t.Parallel()
	store := storeWith(t,
		rule(settings.CreateForwardingRule, "r1", "TS.net", "2"),
		rule(settings.CreateForwardingRule, "r2", "lab.ts.net.", "2", "3"),
		rule(settings.CreateForwardingRule, "r3", "168.192.in-addr.arpa", "3"),
	)
	requireRoutes(t, store, map[wire.Name]string{
		"ts.net.": "ts.net.:2", "a.b.Ts.Net.": "ts.net.:2",
		"lab.ts.net.": "lab.ts.net.:32", "nas.lab.ts.net.": "lab.ts.net.:32", "xlab.ts.net.": "ts.net.:2",
		"nets.net.": ":1", "net.": ":1", ".": ":1",
		"1.1.168.192.in-addr.arpa.": "168.192.in-addr.arpa.:3", "1.1.169.192.in-addr.arpa.": ":1",
	})
	if got := len(store.Servers()); got != 3 {
		t.Errorf("%d servers are in use, want 3", got)
	}

	apply(t, store, rule(settings.ReplaceForwardingRule, "r2", "other.example", "1"))
	apply(t, store, settings.Change{Operation: settings.DeleteForwardingRule, ForwardingRule: &settings.ForwardingRule{ID: "r3"}})
	apply(t, store, onlyForRules(upstream(settings.ReplaceUpstream, "2", "b", "192.0.2.9")))
	requireRoutes(t, store, map[wire.Name]string{
		"nas.lab.ts.net.": "ts.net.:9", "other.example.": "other.example.:1", "1.1.168.192.in-addr.arpa.": ":1",
	})
	if got := len(store.Servers()); got != 2 {
		t.Errorf("%d servers are in use, want 2", got)
	}
}

func TestRuleWithOtherUpstreamsIsAnotherRoute(t *testing.T) {
	t.Parallel()
	store := storeWith(t, rule(settings.CreateForwardingRule, "r", "ts.net", "2"))
	first, _ := store.Route("nas.ts.net.")
	apply(t, store, upstream(settings.CreateUpstream, "4", "d", "192.0.2.4"))
	if same, _ := store.Route("nas.ts.net."); same != first {
		t.Errorf("after an unrelated change the route is %q, and was %q", same, first)
	}
	apply(t, store, rule(settings.ReplaceForwardingRule, "r", "ts.net", "3"))
	second, _ := store.Route("nas.ts.net.")
	apply(t, store, onlyForRules(upstream(settings.ReplaceUpstream, "3", "a", "192.0.2.33")))
	third, _ := store.Route("nas.ts.net.")
	if first == second || second == third {
		t.Errorf("the routes are %q, %q and %q, want three different ones", first, second, third)
	}
}

func TestUpstreamsOnlyForRulesDoNotCountAsDefaultOnes(t *testing.T) {
	t.Parallel()
	dot := onlyForRules(encrypted(settings.CreateUpstream, "4", "d", nil))
	store := storeWith(t, dot, rule(settings.CreateForwardingRule, "r", "ts.net", "1"))
	requireRoutes(t, store, map[wire.Name]string{"www.example.": ":1"})

	apply(t, store, encrypted(settings.ReplaceUpstream, "4", "d", func(u *settings.Upstream) { u.Address = "192.0.2.4" }))
	requireRoutes(t, store, map[wire.Name]string{"www.example.": ":4", "ts.net.": "ts.net.:1"})
}

func TestInvalidRulesAreRefusedWithTheFieldAndTheReason(t *testing.T) {
	t.Parallel()
	const create, replace = settings.CreateForwardingRule, settings.ReplaceForwardingRule
	mixing := onlyForRules(upstream(settings.CreateUpstream, "9", "z", "192.0.2.9"))
	mixing.Upstream.MixWithEncrypted = true
	for name, test := range map[string]struct {
		change        settings.Change
		kind          problem.Kind
		field, reason string
	}{
		"no domain":                 {rule(create, "n", "", "1"), problem.Invalid, "domain", "empty"},
		"the root":                  {rule(create, "n", ".", "1"), problem.Invalid, "domain", "default upstreams"},
		"a wildcard":                {rule(create, "n", "*.example", "1"), problem.Invalid, "domain", `"example"`},
		"an escaped wildcard":       {rule(create, "n", `\*.example.`, "1"), problem.Invalid, "domain", `"example"`},
		"a wildcard for every name": {rule(create, "n", "*", "1"), problem.Invalid, "domain", "default upstreams"},
		"no upstreams":              {rule(create, "n", "example"), problem.Invalid, "upstream_ids", "at least one"},
		"an upstream twice":         {rule(create, "n", "example", "1", "2", "1"), problem.Invalid, "upstream_ids[2]", "more than once"},
		"an absent upstream":        {rule(create, "n", "example", "1", "8"), problem.Invalid, "upstream_ids[1]", `ID "8"`},
		"replacing with an absent":  {rule(replace, "r2", "example", "8"), problem.Invalid, "upstream_ids[0]", `ID "8"`},
		"a taken domain":            {rule(create, "n", "TS.net.", "2"), problem.Conflict, "domain", `ID "r1"`},
		"another's domain":          {rule(replace, "r2", "ts.net", "2"), problem.Conflict, "domain", `ID "r1"`},
		"a taken ID":                {rule(create, "r1", "example", "2"), problem.Conflict, "", "is taken"},
		"replacing nothing":         {rule(replace, "none", "example", "2"), problem.NotFound, "", `ID "none"`},
		"deleting nothing":          {rule(settings.DeleteForwardingRule, "none", ""), problem.NotFound, "", `ID "none"`},
		"deleting a rule's own":     {upstream(settings.DeleteUpstream, "2", "", ""), problem.Conflict, "", `"ts.net", "z.example"`},
		"mixing one only for rules": {mixing, problem.Invalid, "mix_with_encrypted", "only_for_rules"},
	} {
		store := storeWith(t, rule(create, "r2", "z.example", "2"), rule(create, "r1", "ts.net", "2"))
		before := store.Snapshot()
		err := test.change.Check()
		if err == nil {
			_, err = store.Apply(tool, test.change)
		}
		var refused *problem.Problem
		if !errors.As(err, &refused) || refused.Kind != test.kind || refused.Field != test.field || !strings.Contains(refused.Reason, test.reason) {
			t.Errorf("%s: got %#v", name, err)
		}
		if after := store.Snapshot(); !reflect.DeepEqual(after, before) {
			t.Errorf("%s: the refused change left %+v", name, after)
		}
	}
}

func TestRepeatedCreationOfARuleReturnsWhatExists(t *testing.T) {
	t.Parallel()
	store := storeWith(t, rule(settings.CreateForwardingRule, "r", "ts.net", "2", "3"))
	if got := apply(t, store, rule(settings.CreateForwardingRule, "other", "ts.net", "2", "3")); got.ForwardingRule.ID != "r" {
		t.Errorf("got %+v, want the rule that exists", got.ForwardingRule)
	}
	var refused *problem.Problem
	if _, err := store.Apply(tool, rule(settings.CreateForwardingRule, "other", "ts.net", "2")); !errors.As(err, &refused) || refused.Kind != problem.Conflict {
		t.Errorf("other upstreams gave %v, want a conflict", err)
	}
	if _, err := store.Apply(owners.Owner{Kind: owners.APIToken, Name: "other"}, rule(settings.CreateForwardingRule, "other", "ts.net", "2", "3")); !errors.As(err, &refused) || refused.Kind != problem.Conflict {
		t.Errorf("another writer gave %v, want a conflict", err)
	}
}

func staleAnswers(operation settings.Operation, maxAge uint32) settings.Change {
	return settings.Change{Operation: operation, StaleAnswers: &settings.StaleAnswers{MaxAge: maxAge}}
}

func TestStaleAnswersHaveADefaultAgeUntilItIsSet(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	requireAge := func(want time.Duration) {
		t.Helper()
		if got := store.MaxStaleAge(); got != want {
			t.Errorf("answers may be stale for %s, want %s", got, want)
		}
	}
	requireAge(24 * time.Hour)
	apply(t, store, staleAnswers(settings.CreateStaleAnswers, 0))
	requireAge(0)
	var refused *problem.Problem
	if _, err := store.Apply(tool, staleAnswers(settings.CreateStaleAnswers, 0)); !errors.As(err, &refused) || refused.Kind != problem.Conflict {
		t.Errorf("a second creation gave %v, want a conflict", err)
	}
	apply(t, store, staleAnswers(settings.ReplaceStaleAnswers, 604800))
	requireAge(7 * 24 * time.Hour)
	if err := staleAnswers(settings.ReplaceStaleAnswers, 604801).Check(); !errors.As(err, &refused) || refused.Field != "max_age" {
		t.Errorf("more than 7 days gave %v", err)
	}
	apply(t, store, settings.Change{Operation: settings.ResetStaleAnswers})
	requireAge(24 * time.Hour)
	if _, err := store.Apply(tool, settings.Change{Operation: settings.TakeOverStaleAnswers}); !errors.As(err, &refused) || refused.Kind != problem.NotFound {
		t.Errorf("taking the default over gave %v", err)
	}
}

func TestSnapshotRestoresRulesAndStaleAnswers(t *testing.T) {
	t.Parallel()
	store := storeWith(t, rule(settings.CreateForwardingRule, "r", "ts.net", "2"), staleAnswers(settings.CreateStaleAnswers, 60))
	restored := settings.NewStore()
	restore(t, restored, store.Snapshot())
	if !reflect.DeepEqual(restored.Snapshot(), store.Snapshot()) || restored.MaxStaleAge() != time.Minute {
		t.Errorf("restored %+v", restored.Snapshot())
	}
	requireRoutes(t, restored, map[wire.Name]string{"a.ts.net.": "ts.net.:2", "www.example.": ":1"})
	restore(t, restored, settings.Snapshot{})
	if restored.MaxStaleAge() != 24*time.Hour || len(restored.ForwardingRules()) != 0 {
		t.Errorf("an empty snapshot left %+v", restored.Snapshot())
	}
}
