package filtering_test

import (
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/wire"
)

var tool = owners.Owner{Kind: owners.APIToken, Name: "tool"}

func apply(t *testing.T, store *filtering.Store, changes ...filtering.Change) {
	t.Helper()
	for _, change := range changes {
		if _, err := store.Apply(tool, change); err != nil {
			t.Fatalf("%+v: %v", change, err)
		}
	}
}

func network(operation filtering.Operation, id, addressRange string) filtering.Change {
	return filtering.Change{Operation: operation, Network: &filtering.Network{ID: id, Name: id, AddressRange: addressRange}}
}

func group(operation filtering.Operation, g filtering.ClientGroup) filtering.Change {
	if g.Name == "" {
		g.Name = g.ID
	}
	return filtering.Change{Operation: operation, ClientGroup: &g}
}

func policy(operation filtering.Operation, p filtering.Policy) filtering.Change {
	if p.Name == "" {
		p.Name = p.ID
	}
	if p.BlockedAnswer == "" {
		p.BlockedAnswer = filtering.ZeroAddress
	}
	return filtering.Change{Operation: operation, Policy: &p}
}

func defaultPolicy(operation filtering.Operation, id string) filtering.Change {
	return filtering.Change{Operation: operation, DefaultPolicy: &filtering.DefaultPolicy{PolicyID: id}}
}

// blocksOwnID makes a policy that blocks a domain with its own ID, which shows
// whose rules a client has.
func blocksOwnID(id string) filtering.Change {
	return policy(filtering.CreatePolicy, filtering.Policy{ID: id, Block: []string{id + ".example"}})
}

func requirePolicies(t *testing.T, store *filtering.Store, want map[string]string) {
	t.Helper()
	for client, wanted := range want {
		got := ""
		for _, p := range store.Policies() {
			if store.RulesFor(netip.MustParseAddr(client)).Judge(wire.Name(p.ID+".example.")) == filtering.Blocked {
				got += p.ID
			}
		}
		if got != wanted {
			t.Errorf("%s has the policy %q, want %q", client, got, wanted)
		}
	}
}

func TestClientHasThePolicyOfTheGroupWithTheMostSpecificRange(t *testing.T) {
	t.Parallel()
	store := filtering.NewStore()
	requirePolicies(t, store, map[string]string{"192.168.1.1": ""})
	apply(t, store,
		blocksOwnID("lan"), blocksOwnID("tv"), blocksOwnID("other"),
		network(filtering.CreateNetwork, "home", "192.168.0.0/16"),
		network(filtering.CreateNetwork, "home6", "2001:DB8::/48"),
		group(filtering.CreateClientGroup, filtering.ClientGroup{ID: "a-lan", NetworkIDs: []string{"home", "home6"}, PolicyID: "lan"}),
		group(filtering.CreateClientGroup, filtering.ClientGroup{ID: "b-tv", AddressRanges: []string{"192.168.1.9/32", "2001:db8:0:1::/64"}, PolicyID: "tv"}),
		group(filtering.CreateClientGroup, filtering.ClientGroup{ID: "c-free", AddressRanges: []string{"192.168.1.0/24"}}),
	)
	want := map[string]string{
		"192.168.2.1":        "lan",
		"192.168.1.1":        "",
		"192.168.1.9":        "tv",
		"::ffff:192.168.1.9": "tv",
		"2001:db8::1":        "lan",
		"2001:db8:0:1::1":    "tv",
		"10.0.0.1":           "",
	}
	requirePolicies(t, store, want)

	apply(t, store, defaultPolicy(filtering.ReplaceDefaultPolicy, "other"))
	want["10.0.0.1"] = "other"
	requirePolicies(t, store, want)

	apply(t, store, network(filtering.ReplaceNetwork, "home", "10.0.0.0/8"))
	want["10.0.0.1"], want["192.168.2.1"] = "lan", "other"
	requirePolicies(t, store, want)

	apply(t, store, filtering.Change{Operation: filtering.ResetDefaultPolicy})
	want["192.168.2.1"] = ""
	requirePolicies(t, store, want)
}

func TestEntriesCoverADomainAndEverythingBelowItAndAllowWins(t *testing.T) {
	t.Parallel()
	const client = "10.0.0.1"
	for _, test := range []struct {
		block, allow []string
		want         map[wire.Name]filtering.Verdict
	}{
		{[]string{"Ads.example."}, nil, map[wire.Name]filtering.Verdict{
			"ads.example.": filtering.Blocked, "ADS.Example.": filtering.Blocked, "x.y.ads.example.": filtering.Blocked,
			"example.": filtering.Unlisted, "myads.example.": filtering.Unlisted, "ads.example.net.": filtering.Unlisted, ".": filtering.Unlisted,
		}},
		{[]string{"example", "ads.good.example"}, []string{"good.example"}, map[wire.Name]filtering.Verdict{
			"bad.example.": filtering.Blocked, "good.example.": filtering.Allowed, "ads.good.example.": filtering.Allowed,
		}},
		{[]string{"same.example"}, []string{"same.example"}, map[wire.Name]filtering.Verdict{"same.example.": filtering.Allowed}},
		{[]string{"."}, []string{"school.example"}, map[wire.Name]filtering.Verdict{
			"www.school.example.": filtering.Allowed, "example.": filtering.Blocked, ".": filtering.Blocked,
		}},
	} {
		store := filtering.NewStore()
		apply(t, store, policy(filtering.CreatePolicy, filtering.Policy{ID: "p", Block: test.block, Allow: test.allow}), defaultPolicy(filtering.CreateDefaultPolicy, "p"))
		for name, want := range test.want {
			if got := store.RulesFor(netip.MustParseAddr(client)).Judge(name); got != want {
				t.Errorf("block %q, allow %q: %s is %v, want %v", test.block, test.allow, name, got, want)
			}
		}
	}
}

// filled has one of each object, which refer to each other.
func filled(t *testing.T) *filtering.Store {
	t.Helper()
	store := filtering.NewStore()
	apply(t, store,
		network(filtering.CreateNetwork, "lan", "192.168.0.0/16"),
		network(filtering.CreateNetwork, "spare", "172.16.0.0/12"),
		blocksOwnID("p"), blocksOwnID("q"),
		group(filtering.CreateClientGroup, filtering.ClientGroup{ID: "g", NetworkIDs: []string{"lan"}, AddressRanges: []string{"10.0.0.0/8"}, PolicyID: "p"}),
		group(filtering.CreateClientGroup, filtering.ClientGroup{ID: "h", NetworkIDs: []string{"spare"}}),
		defaultPolicy(filtering.CreateDefaultPolicy, "q"),
	)
	return store
}

func TestInvalidChangesAreRefusedWithTheFieldAndTheReason(t *testing.T) {
	t.Parallel()
	newGroup := func(g filtering.ClientGroup) filtering.Change {
		g.ID = "new"
		return group(filtering.CreateClientGroup, g)
	}
	newPolicy := func(p filtering.Policy) filtering.Change {
		p.ID = "new"
		return policy(filtering.CreatePolicy, p)
	}
	for name, test := range map[string]struct {
		change        filtering.Change
		kind          problem.Kind
		field, reason string
	}{
		"a network's name":             {network(filtering.CreateNetwork, "a b", "10.0.0.0/8"), problem.Invalid, "name", "1 to 63"},
		"a network's range":            {network(filtering.CreateNetwork, "new", "10.0.0.1/8"), problem.Invalid, "address_range", "did you mean 10.0.0.0/8"},
		"a taken ID":                   {filtering.Change{Operation: filtering.CreateNetwork, Network: &filtering.Network{ID: "lan", Name: "new", AddressRange: "10.0.0.0/8"}}, problem.Conflict, "", "is taken"},
		"a taken name":                 {filtering.Change{Operation: filtering.CreateNetwork, Network: &filtering.Network{ID: "new", Name: "lan", AddressRange: "10.0.0.0/8"}}, problem.Conflict, "name", `another network has this name, with the ID "lan"`},
		"another's name":               {filtering.Change{Operation: filtering.ReplaceNetwork, Network: &filtering.Network{ID: "spare", Name: "lan", AddressRange: "10.0.0.0/8"}}, problem.Conflict, "name", `"lan"`},
		"no such network":              {network(filtering.ReplaceNetwork, "none", "10.0.0.0/8"), problem.NotFound, "", `no network with the ID "none"`},
		"a network in use":             {network(filtering.DeleteNetwork, "lan", ""), problem.Conflict, "", `the client group "g"`},
		"a group's name":               {newGroup(filtering.ClientGroup{Name: "é"}), problem.Invalid, "name", "1 to 63"},
		"a group's range":              {newGroup(filtering.ClientGroup{AddressRanges: []string{"10.1.0.0/16", "10.0.0.1"}}), problem.Invalid, "address_ranges[1]", "such as"},
		"a range twice":                {newGroup(filtering.ClientGroup{AddressRanges: []string{"2001:db8::/32", "2001:DB8::/32"}}), problem.Invalid, "address_ranges[1]", "more than once"},
		"a network twice":              {newGroup(filtering.ClientGroup{NetworkIDs: []string{"lan", "lan"}}), problem.Invalid, "network_ids[1]", "more than once"},
		"a group's network":            {newGroup(filtering.ClientGroup{NetworkIDs: []string{"none"}}), problem.Invalid, "network_ids[0]", `no network with the ID "none"`},
		"a group's policy":             {newGroup(filtering.ClientGroup{PolicyID: "none"}), problem.Invalid, "filtering_policy_id", `no filtering policy with the ID "none"`},
		"another group's range":        {newGroup(filtering.ClientGroup{AddressRanges: []string{"10.0.0.0/8"}}), problem.Conflict, "", `the client groups "g" and "new" both have the range 10.0.0.0/8`},
		"another group's network":      {newGroup(filtering.ClientGroup{AddressRanges: []string{"192.168.0.0/16"}}), problem.Conflict, "", "192.168.0.0/16"},
		"a network that groups share":  {network(filtering.ReplaceNetwork, "spare", "10.0.0.0/8"), problem.Conflict, "", "10.0.0.0/8"},
		"a policy's name":              {newPolicy(filtering.Policy{Name: "a/b"}), problem.Invalid, "name", "1 to 63"},
		"an answer":                    {newPolicy(filtering.Policy{BlockedAnswer: "refused"}), problem.Invalid, "blocked_answer", "nxdomain"},
		"an entry that is not a name":  {newPolicy(filtering.Policy{Block: []string{"ok.example", "a..b"}}), problem.Invalid, "block[1]", "not a domain name"},
		"an allow entry":               {newPolicy(filtering.Policy{Allow: []string{""}}), problem.Invalid, "allow[0]", "not a domain name"},
		"an entry twice":               {newPolicy(filtering.Policy{Block: []string{"a.example", "A.example."}}), problem.Invalid, "block[1]", "more than once"},
		"an entry with a wildcard":     {newPolicy(filtering.Policy{Block: []string{"*.ads.example"}}), problem.Invalid, "block[0]", "write ads.example"},
		"an entry that is an asterisk": {newPolicy(filtering.Policy{Allow: []string{"*"}}), problem.Invalid, "allow[0]", "write . to cover every name"},
		"a wildcard further on":        {newPolicy(filtering.Policy{Block: []string{"ads.*.example"}}), problem.Invalid, "block[0]", "wildcard"},
		"a policy that a group uses":   {policy(filtering.DeletePolicy, filtering.Policy{ID: "p"}), problem.Conflict, "", `the client group "g"`},
		"a policy that is the default": {policy(filtering.DeletePolicy, filtering.Policy{ID: "q"}), problem.Conflict, "", "the default"},
		"no such default":              {defaultPolicy(filtering.ReplaceDefaultPolicy, "none"), problem.Invalid, "filtering_policy_id", `"none"`},
		"an empty default":             {defaultPolicy(filtering.ReplaceDefaultPolicy, ""), problem.Invalid, "filtering_policy_id", "it is empty"},
		"a second default":             {defaultPolicy(filtering.CreateDefaultPolicy, "p"), problem.Conflict, "", "already set"},
	} {
		store := filled(t)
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

func TestSnapshotRestoresEverything(t *testing.T) {
	t.Parallel()
	store, restored := filled(t), filtering.NewStore()
	for _, snapshot := range []filtering.Snapshot{store.Snapshot(), {}} {
		replace, err := restored.PrepareRestore(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		replace()
		if got := restored.Snapshot(); !reflect.DeepEqual(got, snapshot) {
			t.Errorf("restored %+v, want %+v", got, snapshot)
		}
		filters := len(snapshot.Policies) > 0
		if got := restored.RulesFor(netip.MustParseAddr("192.168.0.1")).Judge("p.example.") == filtering.Blocked; got != filters {
			t.Errorf("after restoring %+v, filtering is %v", snapshot, got)
		}
	}
	broken := store.Snapshot()
	broken.Networks = nil
	if _, err := restored.PrepareRestore(broken); err == nil {
		t.Error("a snapshot whose client group has a missing network was restored")
	}
}

func TestOnlyTheOwnerChangesAnObjectUntilATakeover(t *testing.T) {
	t.Parallel()
	store := filled(t)
	other := owners.Owner{Kind: owners.APIToken, Name: "other"}
	store.RenameOwner(tool, other)
	for name, test := range map[string]struct{ change, takeover filtering.Change }{
		"network": {network(filtering.ReplaceNetwork, "lan", "192.0.2.0/24"), network(filtering.TakeOverNetwork, "lan", "")},
		"group":   {group(filtering.ReplaceClientGroup, filtering.ClientGroup{ID: "g"}), group(filtering.TakeOverClientGroup, filtering.ClientGroup{ID: "g"})},
		"policy":  {policy(filtering.ReplacePolicy, filtering.Policy{ID: "p"}), policy(filtering.TakeOverPolicy, filtering.Policy{ID: "p"})},
		"default": {defaultPolicy(filtering.ReplaceDefaultPolicy, "p"), filtering.Change{Operation: filtering.TakeOverDefaultPolicy}},
	} {
		var refused *problem.Problem
		if _, err := store.Apply(tool, test.change); !errors.As(err, &refused) || refused.Type != problem.NotOwner || !strings.Contains(refused.Reason, `"other"`) {
			t.Errorf("%s: changing another's gave %v", name, err)
		}
		if _, err := store.Apply(other, test.change); err != nil {
			t.Errorf("%s: the renamed owner's change gave %v", name, err)
		}
		apply(t, store, test.takeover, test.change)
	}
}
