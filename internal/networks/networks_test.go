package networks_test

import (
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

var (
	tool  = owners.Owner{Kind: owners.APIToken, Name: "tool"}
	other = owners.Owner{Kind: owners.APIToken, Name: "other"}
)

func anyPolicy(string) error { return nil }

func apply(t *testing.T, store *networks.Store, changes ...networks.Change) {
	t.Helper()
	for _, change := range changes {
		if _, err := store.Apply(replicated.By(tool), change); err != nil {
			t.Fatalf("%+v: %v", change, err)
		}
	}
}

func network(operation networks.Operation, id, addressRange string) networks.Change {
	return networks.Change{Operation: operation, Network: &networks.Network{ID: id, Name: id, AddressRange: addressRange}}
}

func group(operation networks.Operation, g networks.ClientGroup) networks.Change {
	if g.Name == "" {
		g.Name = g.ID
	}
	return networks.Change{Operation: operation, ClientGroup: &g}
}

func requireGroups(t *testing.T, store *networks.Store, want map[string]string) {
	t.Helper()
	for client, wanted := range want {
		if got, found := store.GroupOf(netip.MustParseAddr(client)); got.ID != wanted || found != (wanted != "") {
			t.Errorf("%s is in the group %q, %v, want %q", client, got.ID, found, wanted)
		}
	}
}

func TestClientIsInTheGroupWithTheMostSpecificRange(t *testing.T) {
	t.Parallel()
	store := networks.NewStore(anyPolicy)
	requireGroups(t, store, map[string]string{"192.168.1.1": ""})
	apply(t, store,
		network(networks.CreateNetwork, "home", "192.168.0.0/16"),
		network(networks.CreateNetwork, "home6", "2001:DB8::/48"),
		group(networks.CreateClientGroup, networks.ClientGroup{ID: "a-lan", NetworkIDs: []string{"home", "home6"}}),
		group(networks.CreateClientGroup, networks.ClientGroup{ID: "b-tv", AddressRanges: []string{"192.168.1.9/32", "2001:db8:0:1::/64"}}),
		group(networks.CreateClientGroup, networks.ClientGroup{ID: "c-free", AddressRanges: []string{"192.168.1.0/24"}}),
	)
	want := map[string]string{
		"192.168.2.1":        "a-lan",
		"192.168.1.1":        "c-free",
		"192.168.1.9":        "b-tv",
		"::ffff:192.168.1.9": "b-tv",
		"2001:db8::1":        "a-lan",
		"2001:db8:0:1::1":    "b-tv",
		"10.0.0.1":           "",
	}
	requireGroups(t, store, want)

	apply(t, store, network(networks.ReplaceNetwork, "home", "10.0.0.0/8"))
	want["10.0.0.1"], want["192.168.2.1"] = "a-lan", ""
	requireGroups(t, store, want)
}

func filled(t *testing.T) *networks.Store {
	t.Helper()
	store := networks.NewStore(anyPolicy)
	apply(t, store,
		network(networks.CreateNetwork, "lan", "192.168.0.0/16"),
		network(networks.CreateNetwork, "spare", "172.16.0.0/12"),
		group(networks.CreateClientGroup, networks.ClientGroup{ID: "g", NetworkIDs: []string{"lan"}, AddressRanges: []string{"10.0.0.0/8"}, PolicyID: "p"}),
		group(networks.CreateClientGroup, networks.ClientGroup{ID: "h", NetworkIDs: []string{"spare"}}),
	)
	return store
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
	named := func(operation networks.Operation, id, name string) networks.Change {
		return networks.Change{Operation: operation, Network: &networks.Network{ID: id, Name: name, AddressRange: "10.0.0.0/8"}}
	}
	newGroup := func(g networks.ClientGroup) networks.Change {
		g.ID = "new"
		return group(networks.CreateClientGroup, g)
	}
	const taken = `another client group has this name, with the ID "g"`
	lan, ten := []string{"lan"}, []string{"10.0.0.0/8"}
	for name, test := range map[string]struct {
		change        networks.Change
		kind          problem.Kind
		field, reason string
	}{
		"a network's name":            {network(networks.CreateNetwork, "a b", "10.0.0.0/8"), problem.Invalid, "name", "1 to 63"},
		"a network's range":           {network(networks.CreateNetwork, "new", "10.0.0.1/8"), problem.Invalid, "address_range", "did you mean 10.0.0.0/8"},
		"a taken ID":                  {named(networks.CreateNetwork, "lan", "new"), problem.Conflict, "", "is taken"},
		"a taken name":                {named(networks.CreateNetwork, "new", "lan"), problem.Conflict, "name", `another network has this name, with the ID "lan"`},
		"another's name":              {named(networks.ReplaceNetwork, "spare", "lan"), problem.Conflict, "name", `"lan"`},
		"no such network":             {network(networks.ReplaceNetwork, "none", "10.0.0.0/8"), problem.NotFound, "", `no network with the ID "none"`},
		"a network in use":            {network(networks.DeleteNetwork, "lan", ""), problem.Conflict, "", `the client group "g"`},
		"a group's name":              {newGroup(networks.ClientGroup{Name: "é"}), problem.Invalid, "name", "1 to 63"},
		"a taken name, no networks":   {newGroup(networks.ClientGroup{Name: "g", AddressRanges: ten, PolicyID: "p"}), problem.Conflict, "name", taken},
		"a taken name, no ranges":     {newGroup(networks.ClientGroup{Name: "g", NetworkIDs: lan, PolicyID: "p"}), problem.Conflict, "name", taken},
		"a taken name, no policy":     {newGroup(networks.ClientGroup{Name: "g", NetworkIDs: lan, AddressRanges: ten}), problem.Conflict, "name", taken},
		"a group's range":             {newGroup(networks.ClientGroup{AddressRanges: []string{"10.1.0.0/16", "10.0.0.1"}}), problem.Invalid, "address_ranges[1]", "such as"},
		"a range twice":               {newGroup(networks.ClientGroup{AddressRanges: []string{"2001:db8::/32", "2001:DB8::/32"}}), problem.Invalid, "address_ranges[1]", "more than once"},
		"a network twice":             {newGroup(networks.ClientGroup{NetworkIDs: []string{"lan", "lan"}}), problem.Invalid, "network_ids[1]", "more than once"},
		"a group's network":           {newGroup(networks.ClientGroup{NetworkIDs: []string{"none"}}), problem.Invalid, "network_ids[0]", `no network with the ID "none"`},
		"another group's range":       {newGroup(networks.ClientGroup{AddressRanges: ten}), problem.Conflict, "", `the client groups "g" and "new" both have the range 10.0.0.0/8`},
		"another group's network":     {newGroup(networks.ClientGroup{AddressRanges: []string{"192.168.0.0/16"}}), problem.Conflict, "", "192.168.0.0/16"},
		"a network that groups share": {network(networks.ReplaceNetwork, "spare", "10.0.0.0/8"), problem.Conflict, "", "10.0.0.0/8"},
	} {
		store := filled(t)
		before := store.Snapshot()
		err := test.change.Check()
		if err == nil {
			_, err = store.Apply(replicated.By(tool), test.change)
		}
		requireRefusal(t, name, err, test.kind, test.field, test.reason)
		if after := store.Snapshot(); !reflect.DeepEqual(after, before) {
			t.Errorf("%s: the refused change left %+v", name, after)
		}
	}
}

func TestIdenticalObjectOfAnotherOwnerIsAConflict(t *testing.T) {
	t.Parallel()
	store := filled(t)
	for name, change := range map[string]networks.Change{
		"network": {Operation: networks.CreateNetwork, Network: &networks.Network{ID: "new", Name: "lan", AddressRange: "192.168.0.0/16"}},
		"group":   {Operation: networks.CreateClientGroup, ClientGroup: &networks.ClientGroup{ID: "new", Name: "h", NetworkIDs: []string{"spare"}}},
	} {
		before := store.Snapshot()
		if _, err := store.Apply(replicated.By(tool), change); err != nil || !reflect.DeepEqual(store.Snapshot(), before) {
			t.Errorf("%s: its owner's repeated creation gave %v and left %+v", name, err, store.Snapshot())
		}
		_, err := store.Apply(replicated.By(other), change)
		requireRefusal(t, name, err, problem.Conflict, "name", `belongs to the API token "tool"`)
	}
}

func TestSnapshotRestoresEverything(t *testing.T) {
	t.Parallel()
	store, restored := filled(t), networks.NewStore(anyPolicy)
	for _, snapshot := range []networks.Snapshot{store.Snapshot(), {}} {
		replace, err := restored.PrepareRestore(snapshot, nil)
		if err != nil {
			t.Fatal(err)
		}
		replace()
		if got := restored.Snapshot(); !reflect.DeepEqual(got, snapshot) {
			t.Errorf("restored %+v, want %+v", got, snapshot)
		}
		if _, found := restored.GroupOf(netip.MustParseAddr("192.168.0.1")); found != (len(snapshot.ClientGroups) > 0) {
			t.Errorf("after restoring %+v, the client has a group: %v", snapshot, found)
		}
	}
	broken := store.Snapshot()
	broken.Networks = nil
	if _, err := restored.PrepareRestore(broken, nil); err == nil {
		t.Error("a snapshot whose client group has a missing network was restored")
	}
}

func TestOnlyTheOwnerChangesAnObjectUntilATakeover(t *testing.T) {
	t.Parallel()
	store := filled(t)
	store.RenameOwner(tool, other)
	if got, _ := store.GroupOf(netip.MustParseAddr("10.0.0.1")); got.Owner != other {
		t.Errorf("after a rename, the client's group belongs to %s", got.Owner)
	}
	for name, test := range map[string]struct{ change, takeover networks.Change }{
		"network": {network(networks.ReplaceNetwork, "lan", "192.0.2.0/24"), network(networks.TakeOverNetwork, "lan", "")},
		"group":   {group(networks.ReplaceClientGroup, networks.ClientGroup{ID: "g"}), group(networks.TakeOverClientGroup, networks.ClientGroup{ID: "g"})},
	} {
		var refused *problem.Problem
		if _, err := store.Apply(replicated.By(tool), test.change); !errors.As(err, &refused) || refused.Type != problem.NotOwner || !strings.Contains(refused.Reason, `"other"`) {
			t.Errorf("%s: changing another's gave %v", name, err)
		}
		if _, err := store.Apply(replicated.By(other), test.change); err != nil {
			t.Errorf("%s: the renamed owner's change gave %v", name, err)
		}
		apply(t, store, test.takeover, test.change)
	}
}
