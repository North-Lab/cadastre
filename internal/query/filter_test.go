package query_test

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

// chain answers any question with CNAMEs in the order given, as owner and target.
type chain [][2]wire.Name

func (chain) Enabled() bool { return true }

func (c chain) Answer(q wire.Query) wire.Response {
	response := wire.Response{Code: fromUpstream}
	for _, link := range c {
		response.Answer = append(response.Answer, wire.Record{Name: link[0], Data: wire.Alias(link[1])})
	}
	return response
}

func filterWith(t *testing.T, policy filtering.Policy) *filtering.Store {
	t.Helper()
	store := filtering.NewStore(networks.NewStore(nil))
	policy.ID, policy.Name = "p", "p"
	for _, change := range []filtering.Change{
		{Operation: filtering.CreatePolicy, Policy: &policy},
		{Operation: filtering.CreateDefaultPolicy, DefaultPolicy: &filtering.DefaultPolicy{PolicyID: "p"}},
	} {
		if _, err := store.Apply(replicated.By(owners.Owner{}), change); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func TestEveryTargetOfAChainIsCheckedUnlessTheQuestionIsAllowed(t *testing.T) {
	t.Parallel()
	filter := filterWith(t, filtering.Policy{
		Block: []string{"bad.example"}, Allow: []string{"good.example"}, BlockedAnswer: filtering.NXDOMAIN,
	})
	for name, test := range map[string]struct {
		asked wire.Name
		chain chain
		want  wire.Code
	}{
		"nothing listed":              {"www.example.", chain{{"www.example.", "a.example."}}, fromUpstream},
		"a blocked target":            {"www.example.", chain{{"WWW.example.", "x.Bad.example."}}, wire.NameError},
		"a blocked target further on": {"www.example.", chain{{"a.example.", "bad.example."}, {"www.example.", "A.example."}}, wire.NameError},
		"an allowed target":           {"www.example.", chain{{"www.example.", "good.example."}, {"good.example.", "a.example."}}, fromUpstream},
		"allowed, then blocked":       {"www.example.", chain{{"www.example.", "good.example."}, {"good.example.", "bad.example."}}, wire.NameError},
		"blocked, then allowed":       {"www.example.", chain{{"www.example.", "bad.example."}, {"bad.example.", "good.example."}}, wire.NameError},
		"an allowed question":         {"good.example.", chain{{"good.example.", "bad.example."}}, fromUpstream},
		"a loop":                      {"www.example.", chain{{"www.example.", "a.example."}, {"a.example.", "www.example."}}, fromUpstream},
	} {
		handler := query.Handler(settings.NewStore(), zones.NewStore(), filter, nil, test.chain)
		got := handler(wire.Query{Name: test.asked, Type: wire.TypeA, Client: netip.MustParseAddr("10.0.0.1")})
		if got.Code != test.want || (got.Code == wire.NameError) != (len(got.Answer) == 0) {
			t.Errorf("%s: %+v, want code %s", name, got, test.want)
		}
	}
}

// A resolver may take a name error to mean that nothing exists below the name (RFC 8020).
func TestBlockedNameErrorDoesNotDenyAllowedNamesBelowIt(t *testing.T) {
	t.Parallel()
	filter := filterWith(t, filtering.Policy{
		Block: []string{"example"}, Allow: []string{"shop.a.example"}, BlockedAnswer: filtering.NXDOMAIN,
	})
	handler := query.Handler(settings.NewStore(), zones.NewStore(), filter, nil, answerer{true})
	for name, want := range map[wire.Name]wire.Code{
		"example.": wire.Success, "a.example.": wire.Success, "b.example.": wire.NameError, "shop.a.example.": fromUpstream,
	} {
		got := handler(wire.Query{Name: name, Type: wire.TypeA, Client: netip.MustParseAddr("10.0.0.1")})
		if got.Code != want {
			t.Errorf("%s: %+v, want code %s", name, got, want)
		}
		if blocked := want != fromUpstream; blocked && !slices.ContainsFunc(got.Authority, func(r wire.Record) bool { return r.Data.Type() == wire.TypeSOA }) {
			t.Errorf("%s: no SOA says how long to remember it", name)
		}
	}
}

func TestFilteringWithoutAnUpstream(t *testing.T) {
	t.Parallel()
	filter := filterWith(t, filtering.Policy{Block: []string{"bad.example"}, BlockedAnswer: filtering.NXDOMAIN})
	handler := query.Handler(settings.NewStore(), zones.NewStore(), filter, nil, answerer{false})
	for name, want := range map[wire.Name]wire.Code{"bad.example.": wire.NameError, "www.example.": wire.Refused} {
		got := handler(wire.Query{Name: name, Type: wire.TypeA, Client: netip.MustParseAddr("10.0.0.1")})
		if got.Code != want || got.RecursionAvailable {
			t.Errorf("%s: %+v, want code %s and no recursion", name, got, want)
		}
	}
}
