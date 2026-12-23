package filtering_test

import (
	"net/netip"
	"reflect"
	"testing"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/wire"
)

func blocklist(operation filtering.Operation, id, url string) filtering.Change {
	return filtering.Change{Operation: operation, Blocklist: &filtering.Blocklist{ID: id, Name: id, URL: url}}
}

// downloaded has the domains of each blocklist by its ID.
type downloaded map[string]filtering.Domains

func (d downloaded) Domains(blocklistID string) filtering.Domains { return d[blocklistID] }

// withLists has the blocklists l and m, and the policy p that is the default and has l.
func withLists(t *testing.T) stores {
	t.Helper()
	s := newStores()
	s.apply(t, blocklist(filtering.CreateBlocklist, "l", "https://lists.example/l"), blocklist(filtering.CreateBlocklist, "m", "http://lists.example/m"),
		policy(filtering.CreatePolicy, filtering.Policy{ID: "p", BlocklistIDs: []string{"l"}, Allow: []string{"good.ads.example"}}),
		defaultPolicy(filtering.CreateDefaultPolicy, "p"))
	return s
}

func TestPolicyBlocksWhatItsBlocklistsHaveUnlessItAllowsIt(t *testing.T) {
	t.Parallel()
	s := withLists(t)
	lists := downloaded{"l": {"ads.example.": true}, "m": {"bad.example.": true}}
	check := func(want map[wire.Name]filtering.Verdict) {
		t.Helper()
		for name, verdict := range want {
			if got := s.RulesFor(netip.MustParseAddr("10.0.0.1")).Judge(name, lists); got != verdict {
				t.Errorf("%s is %v, want %v", name, got, verdict)
			}
		}
	}
	check(map[wire.Name]filtering.Verdict{
		"X.Ads.example.": filtering.Blocked, "x.good.ads.example.": filtering.Allowed, "bad.example.": filtering.Unlisted, "example.": filtering.Unlisted,
	})
	s.apply(t, policy(filtering.ReplacePolicy, filtering.Policy{ID: "p", BlocklistIDs: []string{"m", "l"}}))
	check(map[wire.Name]filtering.Verdict{"good.ads.example.": filtering.Blocked, "bad.example.": filtering.Blocked})
}

func TestSubscriptionsTellWhenTheyMayHaveChanged(t *testing.T) {
	t.Parallel()
	s := newStores()
	lists, changed := s.Subscriptions()
	if len(lists) != 0 {
		t.Errorf("a new store has %+v", lists)
	}
	s.apply(t, blocklist(filtering.CreateBlocklist, "l", "https://lists.example/l"))
	select {
	case <-changed:
	default:
		t.Error("nothing told that a blocklist was created")
	}
	lists, changed = s.Subscriptions()
	if len(lists) != 1 || lists[0].ID != "l" {
		t.Errorf("there are %+v", lists)
	}
	select {
	case <-changed:
		t.Error("it told of a change before there was one")
	default:
	}
}

func TestInvalidChangesOfBlocklistsAreRefused(t *testing.T) {
	t.Parallel()
	newList := func(url string) filtering.Change { return blocklist(filtering.CreateBlocklist, "new", url) }
	named := func(name string) filtering.Change {
		change := newList("https://lists.example/new")
		change.Blocklist.Name = name
		return change
	}
	replacing := func(ids ...string) filtering.Change {
		return policy(filtering.ReplacePolicy, filtering.Policy{ID: "p", BlocklistIDs: ids})
	}
	samePolicy := policy(filtering.CreatePolicy, filtering.Policy{ID: "new", Name: "p", BlocklistIDs: []string{"m"}, Allow: []string{"good.ads.example"}})
	for name, test := range map[string]struct {
		change        filtering.Change
		kind          problem.Kind
		field, reason string
	}{
		"a policy with a missing one":   {replacing("l", "none"), problem.Invalid, "blocklist_ids[1]", `no blocklist with the ID "none"`},
		"a policy with one twice":       {replacing("l", "l"), problem.Invalid, "blocklist_ids[1]", "more than once"},
		"a policy's name, other lists":  {samePolicy, problem.Conflict, "name", "another filtering policy"},
		"one that a policy has":         {blocklist(filtering.DeleteBlocklist, "l", ""), problem.Conflict, "", `the filtering policy "p"`},
		"one that is not there":         {blocklist(filtering.DeleteBlocklist, "none", ""), problem.NotFound, "", `"none"`},
		"a name":                        {named("a/b"), problem.Invalid, "name", "1 to 63"},
		"a taken name":                  {named("l"), problem.Conflict, "name", `another blocklist has this name, with the ID "l"`},
		"no URL":                        {newList(""), problem.Invalid, "url", "https://"},
		"a URL without a host":          {newList("https://:443/list"), problem.Invalid, "url", "https://"},
		"a file":                        {newList("file:///etc/hosts"), problem.Invalid, "url", "https://"},
		"a URL without a scheme":        {newList("lists.example/ads"), problem.Invalid, "url", "https://"},
		"a URL that cannot be read":     {newList("https://lists.example/%zz"), problem.Invalid, "url", "https://"},
		"a URL with a name or password": {newList("https://joe:secret@lists.example/ads"), problem.Invalid, "url", "password"},
	} {
		s := withLists(t)
		before := s.Snapshot()
		err := test.change.Check()
		if err == nil {
			_, err = s.Apply(tool, test.change)
		}
		requireRefusal(t, name, err, test.kind, test.field, test.reason)
		if after := s.Snapshot(); !reflect.DeepEqual(after, before) {
			t.Errorf("%s: the refused change left %+v", name, after)
		}
	}
}

func TestSnapshotRestoresBlocklistsAndTheirOwners(t *testing.T) {
	t.Parallel()
	s, restored := withLists(t), newStores()
	_, changed := restored.Subscriptions()
	replace, err := restored.PrepareRestore(s.Snapshot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	replace()
	if got := restored.Snapshot(); !reflect.DeepEqual(got, s.Snapshot()) {
		t.Errorf("restored %+v, want %+v", got, s.Snapshot())
	}
	select {
	case <-changed:
	default:
		t.Error("nothing told of the restored blocklists")
	}
	restored.RenameOwner(tool, other)
	change := blocklist(filtering.ReplaceBlocklist, "m", "https://lists.example/other")
	if _, err := restored.Apply(tool, change); err == nil {
		t.Error("someone else changed a blocklist")
	}
	if _, err := restored.Apply(other, change); err != nil {
		t.Error(err)
	}
	restored.apply(t, blocklist(filtering.TakeOverBlocklist, "m", ""), change)
	missing := s.Snapshot()
	missing.Blocklists = nil
	if _, err := restored.PrepareRestore(missing, nil); err == nil {
		t.Error("a snapshot whose policy has a missing blocklist was restored")
	}
}
