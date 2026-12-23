package settings_test

import (
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
)

var tool = owners.Owner{Kind: owners.APIToken, Name: "tool"}

func apply(t *testing.T, store *settings.Store, change settings.Change) settings.Change {
	t.Helper()
	applied, err := store.Apply(tool, change)
	if err != nil {
		t.Fatal(err)
	}
	return applied
}

func allow(ranges ...string) settings.Change {
	return settings.Change{Operation: settings.ReplaceClientAccess, ClientAccess: &settings.ClientAccess{AllowedRanges: ranges}}
}

func upstream(operation settings.Operation, id, name, address string) settings.Change {
	return settings.Change{Operation: operation, Upstream: &settings.Upstream{ID: id, Name: name, Address: address}}
}

func TestOnlyPrivateAddressesMayAskByDefault(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	for address, want := range map[string]bool{
		"10.0.0.0": true, "10.255.255.255": true, "9.255.255.255": false, "11.0.0.0": false,
		"172.16.0.0": true, "172.31.255.255": true, "172.15.255.255": false, "172.32.0.0": false,
		"192.168.0.0": true, "192.168.255.255": true, "192.167.255.255": false, "192.169.0.0": false,
		"100.64.0.0": true, "100.127.255.255": true, "100.63.255.255": false, "100.128.0.0": false,
		"127.0.0.1": true, "127.255.255.255": true, "128.0.0.0": false,
		"169.254.0.1": true, "169.253.255.255": false, "169.255.0.0": false,
		"::1": true, "::": false, "::2": false,
		"fc00::": true, "fdff::1": true, "fe00::1": false,
		"fe80::1": true, "fe80::1%eth0": true, "febf::1": true, "fec0::1": false,
		"2001:db8::1": false, "8.8.8.8": false, "0.0.0.0": false,
		"::ffff:192.168.1.1": true, "::ffff:8.8.8.8": false,
	} {
		if got := store.Allows(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s may ask: %v, want %v", address, got, want)
		}
	}
	if store.Allows(netip.Addr{}) {
		t.Error("an unknown address may ask")
	}
}

func TestAllowedRangesReplaceTheDefaultsUntilTheyAreReset(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	defaults := store.ClientAccess()
	apply(t, store, allow("2001:db8::/32", "192.0.2.7/32"))
	for address, want := range map[string]bool{"2001:db8::1": true, "192.0.2.7": true, "192.0.2.8": false, "10.0.0.1": false} {
		if got := store.Allows(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s may ask: %v, want %v", address, got, want)
		}
	}
	apply(t, store, settings.Change{Operation: settings.ResetClientAccess})
	if got := store.ClientAccess(); !reflect.DeepEqual(got, defaults) || !store.Allows(netip.MustParseAddr("10.0.0.1")) {
		t.Errorf("after a reset the ranges are %+v, want %+v", got, defaults)
	}
}

func TestUpstreamsAreUsedInTheOrderOfTheirNames(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	apply(t, store, upstream(settings.CreateUpstream, "1", "second", "[2001:db8::1]:5353"))
	apply(t, store, upstream(settings.CreateUpstream, "2", "first", "192.0.2.1"))
	want := []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:53"), netip.MustParseAddrPort("[2001:db8::1]:5353")}
	if got := store.Servers(); !reflect.DeepEqual(got, want) {
		t.Errorf("servers %v, want %v", got, want)
	}
	apply(t, store, upstream(settings.ReplaceUpstream, "2", "third", "2001:db8::2"))
	want = []netip.AddrPort{want[1], netip.MustParseAddrPort("[2001:db8::2]:53")}
	if got := store.Servers(); !reflect.DeepEqual(got, want) {
		t.Errorf("after a change, servers %v, want %v", got, want)
	}
	apply(t, store, settings.Change{Operation: settings.DeleteUpstream, Upstream: &settings.Upstream{ID: "1"}})
	if got := store.Servers(); !reflect.DeepEqual(got, want[1:]) {
		t.Errorf("after a deletion, servers %v, want %v", got, want[1:])
	}
}

func TestInvalidSettingsAreRefusedWithTheFieldAndTheReason(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change        settings.Change
		kind          problem.Kind
		field, reason string
	}{
		"no name":                {upstream(settings.CreateUpstream, "2", "", "192.0.2.1"), problem.Invalid, "name", "1 to 63"},
		"a long name":            {upstream(settings.CreateUpstream, "2", strings.Repeat("a", 64), "192.0.2.1"), problem.Invalid, "name", "1 to 63"},
		"a name with a newline":  {upstream(settings.CreateUpstream, "2", "a\nb", "192.0.2.1"), problem.Invalid, "name", "letters"},
		"a server's name":        {upstream(settings.CreateUpstream, "2", "b", "dns.example.com"), problem.Invalid, "address", "IP address"},
		"port 0":                 {upstream(settings.CreateUpstream, "2", "b", "192.0.2.1:0"), problem.Invalid, "address", "port"},
		"every address":          {upstream(settings.CreateUpstream, "2", "b", "0.0.0.0"), problem.Invalid, "address", "one server"},
		"a multicast address":    {upstream(settings.CreateUpstream, "2", "b", "ff02::fb"), problem.Invalid, "address", "one server"},
		"a taken name":           {upstream(settings.CreateUpstream, "2", "taken", "192.0.2.2"), problem.Conflict, "name", `ID "1"`},
		"another's name":         {upstream(settings.ReplaceUpstream, "other", "taken", "192.0.2.3"), problem.Conflict, "name", `ID "1"`},
		"a taken ID":             {upstream(settings.CreateUpstream, "1", "new", "192.0.2.2"), problem.Conflict, "", "is taken"},
		"replacing nothing":      {upstream(settings.ReplaceUpstream, "none", "new", "192.0.2.2"), problem.NotFound, "", `ID "none"`},
		"deleting nothing":       {upstream(settings.DeleteUpstream, "none", "", ""), problem.NotFound, "", `ID "none"`},
		"no ranges":              {allow(), problem.Invalid, "allowed_ranges", "at least one"},
		"a range without a size": {allow("10.0.0.0/8", "192.0.2.1"), problem.Invalid, "allowed_ranges[1]", "such as"},
		"an address in a range":  {allow("192.0.2.1/24"), problem.Invalid, "allowed_ranges[0]", "192.0.2.0/24"},
		"a mapped range":         {allow("::ffff:192.0.2.0/120"), problem.Invalid, "allowed_ranges[0]", "IPv4"},
		"a range twice":          {allow("2001:db8::/32", "2001:DB8:0::/32"), problem.Invalid, "allowed_ranges[1]", "more than once"},
	} {
		store := settings.NewStore()
		apply(t, store, upstream(settings.CreateUpstream, "1", "taken", "192.0.2.1"))
		apply(t, store, upstream(settings.CreateUpstream, "other", "other", "192.0.2.3"))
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

func TestRepeatedCreationReturnsWhatExists(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	apply(t, store, upstream(settings.CreateUpstream, "1", "a", "192.0.2.1"))
	if got := apply(t, store, upstream(settings.CreateUpstream, "2", "a", "192.0.2.1")); got.Upstream.ID != "1" {
		t.Errorf("got %+v, want the upstream that exists", got.Upstream)
	}
}

func restore(t *testing.T, store *settings.Store, snapshot settings.Snapshot) {
	t.Helper()
	replace, err := store.PrepareRestore(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	replace()
}

func TestClientAccessIsCreatedOnlyWhileTheDefaultsApply(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	create := func(ranges ...string) settings.Change {
		return settings.Change{Operation: settings.CreateClientAccess, ClientAccess: &settings.ClientAccess{AllowedRanges: ranges}}
	}
	defaults := store.ClientAccess().AllowedRanges
	for _, set := range []settings.Change{create("192.0.2.0/24"), allow(defaults...)} {
		apply(t, store, set)
		var refused *problem.Problem
		if _, err := store.Apply(tool, create("192.0.2.0/24")); !errors.As(err, &refused) || refused.Kind != problem.Conflict {
			t.Errorf("after %+v: got %v, want a conflict", set.ClientAccess, err)
		}
		if got := store.ClientAccess(); !reflect.DeepEqual(got.AllowedRanges, set.ClientAccess.AllowedRanges) {
			t.Errorf("the refused creation left %+v", got)
		}
		apply(t, store, settings.Change{Operation: settings.ResetClientAccess})
	}
	apply(t, store, create("192.0.2.0/24"))
}

func TestSnapshotRestoresTheSettings(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	apply(t, store, upstream(settings.CreateUpstream, "1", "a", "192.0.2.1"))
	apply(t, store, allow("192.0.2.0/24"))
	restored := settings.NewStore()
	restore(t, restored, store.Snapshot())
	if !reflect.DeepEqual(restored.Snapshot(), store.Snapshot()) || len(restored.Servers()) != 1 || restored.Allows(netip.MustParseAddr("10.0.0.1")) {
		t.Errorf("restored %+v", restored.Snapshot())
	}
	restore(t, restored, settings.Snapshot{})
	if len(restored.Servers()) != 0 || !restored.Allows(netip.MustParseAddr("10.0.0.1")) {
		t.Errorf("an empty snapshot left %+v", restored.Snapshot())
	}
}
