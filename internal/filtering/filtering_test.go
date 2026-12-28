package filtering_test

import (
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/wire"
)

var (
	tool  = owners.Owner{Kind: owners.APIToken, Name: "tool"}
	other = owners.Owner{Kind: owners.APIToken, Name: "other"}
)

// stores has the policies and the groups that they depend on.
type stores struct {
	*filtering.Store
	groups *networks.Store
}

func newStores() stores {
	groups, policies := filtering.NewStores()
	return stores{policies, groups}
}

func (s stores) apply(t *testing.T, changes ...filtering.Change) {
	t.Helper()
	for _, change := range changes {
		if _, err := s.Apply(replicated.By(tool), change); err != nil {
			t.Fatalf("%+v: %v", change, err)
		}
	}
}

func (s stores) setGroup(operation networks.Operation, g networks.ClientGroup) error {
	g.Name = g.ID
	_, err := s.groups.Apply(replicated.By(tool), networks.Change{Operation: operation, ClientGroup: &g})
	return err
}

func (s stores) createGroup(t *testing.T, id, policy string, ranges ...string) {
	t.Helper()
	if err := s.setGroup(networks.CreateClientGroup, networks.ClientGroup{ID: id, PolicyID: policy, AddressRanges: ranges}); err != nil {
		t.Fatal(err)
	}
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

func (s stores) requirePolicies(t *testing.T, want map[string]string) {
	t.Helper()
	for client, wanted := range want {
		got := ""
		for _, p := range s.Policies() {
			if s.RulesFor(netip.MustParseAddr(client)).Judge(wire.Name(p.ID+".example."), nil) == filtering.Blocked {
				got += p.ID
			}
		}
		if got != wanted {
			t.Errorf("%s has the policy %q, want %q", client, got, wanted)
		}
	}
}

func TestClientHasThePolicyOfItsGroupOrTheDefault(t *testing.T) {
	t.Parallel()
	s := newStores()
	s.requirePolicies(t, map[string]string{"192.168.1.1": ""})
	s.apply(t, blocksOwnID("lan"), blocksOwnID("other"))
	s.createGroup(t, "lan", "lan", "192.168.0.0/16")
	s.createGroup(t, "free", "", "192.168.1.0/24")
	want := map[string]string{"192.168.2.1": "lan", "192.168.1.1": "", "10.0.0.1": ""}
	s.requirePolicies(t, want)

	s.apply(t, defaultPolicy(filtering.ReplaceDefaultPolicy, "other"))
	want["10.0.0.1"] = "other"
	s.requirePolicies(t, want)

	if err := s.setGroup(networks.ReplaceClientGroup, networks.ClientGroup{ID: "lan", PolicyID: "other", AddressRanges: []string{"192.168.0.0/16"}}); err != nil {
		t.Fatal(err)
	}
	want["192.168.2.1"] = "other"
	s.requirePolicies(t, want)

	s.apply(t, filtering.Change{Operation: filtering.ResetDefaultPolicy})
	want["10.0.0.1"] = ""
	s.requirePolicies(t, want)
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
		s := newStores()
		s.apply(t, policy(filtering.CreatePolicy, filtering.Policy{ID: "p", Block: test.block, Allow: test.allow}), defaultPolicy(filtering.CreateDefaultPolicy, "p"))
		for name, want := range test.want {
			if got := s.RulesFor(netip.MustParseAddr(client)).Judge(name, nil); got != want {
				t.Errorf("block %q, allow %q: %s is %v, want %v", test.block, test.allow, name, got, want)
			}
		}
	}
}

func filled(t *testing.T) stores {
	t.Helper()
	s := newStores()
	s.apply(t, blocksOwnID("p"), blocksOwnID("q"), policy(filtering.CreatePolicy, filtering.Policy{ID: "r", Block: []string{"a.example"}, Allow: []string{"b.example"}}))
	s.createGroup(t, "g", "p", "10.0.0.0/8")
	s.apply(t, defaultPolicy(filtering.CreateDefaultPolicy, "q"))
	return s
}

func requireRefusal(t *testing.T, what string, err error, kind problem.Kind, field, reason string) {
	t.Helper()
	var refused *problem.Problem
	if !errors.As(err, &refused) || refused.Kind != kind || refused.Field != field || !strings.Contains(refused.Reason, reason) {
		t.Errorf("%s: got %#v", what, err)
	}
}

func TestInvalidChangesAreRefusedWithTheFieldAndTheReason(t *testing.T) {
	t.Parallel()
	newPolicy := func(p filtering.Policy) filtering.Change {
		p.ID = "new"
		return policy(filtering.CreatePolicy, p)
	}
	const taken = `another filtering policy has this name, with the ID "r"`
	for name, test := range map[string]struct {
		change        filtering.Change
		kind          problem.Kind
		field, reason string
	}{
		"a policy's name":              {newPolicy(filtering.Policy{Name: "a/b"}), problem.Invalid, "name", "1 to 63"},
		"a taken name, other blocks":   {newPolicy(filtering.Policy{Name: "r", Allow: []string{"b.example"}}), problem.Conflict, "name", taken},
		"a taken name, other allows":   {newPolicy(filtering.Policy{Name: "r", Block: []string{"a.example"}}), problem.Conflict, "name", taken},
		"a taken name, other answer":   {newPolicy(filtering.Policy{Name: "r", Block: []string{"a.example"}, Allow: []string{"b.example"}, BlockedAnswer: filtering.NXDOMAIN}), problem.Conflict, "name", taken},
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
		s := filled(t)
		before := s.Snapshot()
		err := test.change.Check()
		if err == nil {
			_, err = s.Apply(replicated.By(tool), test.change)
		}
		requireRefusal(t, name, err, test.kind, test.field, test.reason)
		if after := s.Snapshot(); !reflect.DeepEqual(after, before) {
			t.Errorf("%s: the refused change left %+v", name, after)
		}
	}
}

func TestIdenticalPolicyOfAnotherOwnerIsAConflict(t *testing.T) {
	t.Parallel()
	s := filled(t)
	same := blocksOwnID("p")
	same.Policy.ID = "new"
	if applied, err := s.Apply(replicated.By(tool), same); err != nil || applied.Policy.ID != "p" {
		t.Errorf("its owner's repeated creation gave %+v, %v", applied.Policy, err)
	}
	_, err := s.Apply(replicated.By(other), same)
	requireRefusal(t, "another's creation", err, problem.Conflict, "name", `belongs to the API token "tool"`)
}

func TestClientGroupNeedsAPolicyThatExists(t *testing.T) {
	t.Parallel()
	s := filled(t)
	before := s.groups.Snapshot()
	for _, operation := range []networks.Operation{networks.CreateClientGroup, networks.ReplaceClientGroup} {
		id := map[networks.Operation]string{networks.CreateClientGroup: "new", networks.ReplaceClientGroup: "g"}[operation]
		requireRefusal(t, string(operation), s.setGroup(operation, networks.ClientGroup{ID: id, PolicyID: "none"}),
			problem.Invalid, "filtering_policy_id", `no filtering policy with the ID "none"`)
	}
	if after := s.groups.Snapshot(); !reflect.DeepEqual(after, before) {
		t.Errorf("the refused changes left %+v", after)
	}
}

func TestSnapshotRestoresEverything(t *testing.T) {
	t.Parallel()
	s, restored := filled(t), newStores()
	for _, snapshot := range []filtering.Snapshot{s.Snapshot(), {}} {
		replace, err := restored.PrepareRestore(snapshot, nil)
		if err != nil {
			t.Fatal(err)
		}
		replace()
		if got := restored.Snapshot(); !reflect.DeepEqual(got, snapshot) {
			t.Errorf("restored %+v, want %+v", got, snapshot)
		}
		filters := len(snapshot.Policies) > 0
		if got := restored.RulesFor(netip.MustParseAddr("192.168.0.1")).Judge("q.example.", nil) == filtering.Blocked; got != filters {
			t.Errorf("after restoring %+v, filtering is %v", snapshot, got)
		}
	}
	withGroups := func(name string) any {
		if name != networks.Name {
			return nil
		}
		return s.groups.Snapshot()
	}
	if _, err := restored.PrepareRestore(s.Snapshot(), withGroups); err != nil {
		t.Error(err)
	}
	if _, err := restored.PrepareRestore(filtering.Snapshot{}, withGroups); err == nil {
		t.Error("a snapshot whose client group has a missing policy was restored")
	}
}

func TestOnlyTheOwnerChangesAnObjectUntilATakeover(t *testing.T) {
	t.Parallel()
	s := filled(t)
	s.RenameOwner(tool, other)
	for name, test := range map[string]struct{ change, takeover filtering.Change }{
		"policy":  {policy(filtering.ReplacePolicy, filtering.Policy{ID: "p"}), policy(filtering.TakeOverPolicy, filtering.Policy{ID: "p"})},
		"default": {defaultPolicy(filtering.ReplaceDefaultPolicy, "p"), filtering.Change{Operation: filtering.TakeOverDefaultPolicy}},
	} {
		var refused *problem.Problem
		if _, err := s.Apply(replicated.By(tool), test.change); !errors.As(err, &refused) || refused.Type != problem.NotOwner || !strings.Contains(refused.Reason, `"other"`) {
			t.Errorf("%s: changing another's gave %v", name, err)
		}
		if _, err := s.Apply(replicated.By(other), test.change); err != nil {
			t.Errorf("%s: the renamed owner's change gave %v", name, err)
		}
		s.apply(t, test.takeover, test.change)
	}
}
