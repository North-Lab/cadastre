package settings_test

import (
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
)

var tool = owners.Owner{Kind: owners.APIToken, Name: "tool"}

func apply(t *testing.T, store *settings.Store, change settings.Change) settings.Change {
	t.Helper()
	applied, err := store.Apply(replicated.By(tool), change)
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

func encrypted(operation settings.Operation, id, name string, change func(*settings.Upstream)) settings.Change {
	u := settings.Upstream{ID: id, Name: name, Address: "192.0.2.1", Protocol: wire.DoT, TLSName: "dns.example"}
	if change != nil {
		change(&u)
	}
	return settings.Change{Operation: operation, Upstream: &u}
}

func TestEachProtocolHasItsOwnDefaults(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	apply(t, store, encrypted(settings.CreateUpstream, "1", "1", nil))
	apply(t, store, encrypted(settings.CreateUpstream, "2", "2", func(u *settings.Upstream) { u.Protocol = wire.DoH }))
	apply(t, store, encrypted(settings.CreateUpstream, "3", "3", func(u *settings.Upstream) {
		u.Protocol, u.Address, u.Path = wire.DoH, "[2001:db8::1]:8443", "/joe"
	}))
	want := []wire.NamedServer{
		{Name: "1", Server: wire.Server{Address: netip.MustParseAddrPort("192.0.2.1:853"), Protocol: wire.DoT, TLSName: "dns.example"}},
		{Name: "2", Server: wire.Server{Address: netip.MustParseAddrPort("192.0.2.1:443"), Protocol: wire.DoH, TLSName: "dns.example", Path: "/dns-query"}},
		{Name: "3", Server: wire.Server{Address: netip.MustParseAddrPort("[2001:db8::1]:8443"), Protocol: wire.DoH, TLSName: "dns.example", Path: "/joe"}},
	}
	if got := store.Servers(); !reflect.DeepEqual(got, want) {
		t.Errorf("servers %v, want %v", got, want)
	}
}

func TestPlainUpstreamIsNotUsedBesideAnEncryptedOneUnlessItSaysSo(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	names := func() string {
		var protocols []string
		for _, s := range store.Servers() {
			protocols = append(protocols, string(s.Protocol))
		}
		return strings.Join(protocols, " ")
	}
	mixing := upstream(settings.ReplaceUpstream, "2", "2", "192.0.2.2")
	mixing.Upstream.MixWithEncrypted = true
	for _, step := range []struct {
		change settings.Change
		want   string
	}{
		{upstream(settings.CreateUpstream, "2", "2", "192.0.2.2"), "plain"},
		{upstream(settings.CreateUpstream, "3", "3", "192.0.2.3"), "plain plain"},
		{encrypted(settings.CreateUpstream, "1", "1", nil), "dot"},
		{mixing, "dot plain"},
		{settings.Change{Operation: settings.DeleteUpstream, Upstream: &settings.Upstream{ID: "1"}}, "plain plain"},
	} {
		apply(t, store, step.change)
		if got := names(); got != step.want {
			t.Errorf("after %s %s the servers are %q, want %q", step.change.Operation, step.change.Upstream.ID, got, step.want)
		}
	}
}

func TestChangeWithAnUnknownProtocolIsNotReadable(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	_, err := store.Apply(replicated.By(tool), encrypted(settings.CreateUpstream, "1", "1", func(u *settings.Upstream) { u.Protocol = "doq" }))
	var refused *problem.Problem
	if err == nil || errors.As(err, &refused) {
		t.Errorf("got %v, want an error that is not a refusal", err)
	}
}

func TestUpstreamsAreUsedInTheOrderOfTheirNames(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	apply(t, store, upstream(settings.CreateUpstream, "1", "second", "[2001:db8::1]:5353"))
	apply(t, store, upstream(settings.CreateUpstream, "2", "first", "192.0.2.1"))
	plain := func(name, address string) wire.NamedServer {
		return wire.NamedServer{Name: name, Server: wire.Server{Address: netip.MustParseAddrPort(address), Protocol: wire.Plain}}
	}
	want := []wire.NamedServer{plain("first", "192.0.2.1:53"), plain("second", "[2001:db8::1]:5353")}
	if got := store.Servers(); !reflect.DeepEqual(got, want) {
		t.Errorf("servers %v, want %v", got, want)
	}
	apply(t, store, upstream(settings.ReplaceUpstream, "2", "third", "2001:db8::2"))
	want = []wire.NamedServer{want[1], plain("third", "[2001:db8::2]:53")}
	if got := store.Servers(); !reflect.DeepEqual(got, want) {
		t.Errorf("after a change, servers %v, want %v", got, want)
	}
	apply(t, store, settings.Change{Operation: settings.DeleteUpstream, Upstream: &settings.Upstream{ID: "1"}})
	if got := store.Servers(); !reflect.DeepEqual(got, want[1:]) {
		t.Errorf("after a deletion, servers %v, want %v", got, want[1:])
	}
}

func TestUpstreamsWithTheSameServerAreBothAsked(t *testing.T) {
	t.Parallel()
	store := storeWith(t)
	apply(t, store, onlyForRules(upstream(settings.CreateUpstream, "4", "same", "192.0.2.1")))
	apply(t, store, rule(settings.CreateForwardingRule, "r", "ts.net", "4"))
	var names []string
	for _, s := range store.Servers() {
		names = append(names, s.Name)
	}
	if want := []string{"c", "same"}; !slices.Equal(names, want) {
		t.Errorf("the servers are of %q, want %q", names, want)
	}
}

func TestInvalidSettingsAreRefusedWithTheFieldAndTheReason(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change        settings.Change
		kind          problem.Kind
		field, reason string
	}{
		"no name":                       {upstream(settings.CreateUpstream, "2", "", "192.0.2.1"), problem.Invalid, "name", "1 to 63"},
		"a long name":                   {upstream(settings.CreateUpstream, "2", strings.Repeat("a", 64), "192.0.2.1"), problem.Invalid, "name", "1 to 63"},
		"a name with a newline":         {upstream(settings.CreateUpstream, "2", "a\nb", "192.0.2.1"), problem.Invalid, "name", "letters"},
		"a server's name":               {upstream(settings.CreateUpstream, "2", "b", "dns.example.com"), problem.Invalid, "address", "IP address"},
		"port 0":                        {upstream(settings.CreateUpstream, "2", "b", "192.0.2.1:0"), problem.Invalid, "address", "port"},
		"every address":                 {upstream(settings.CreateUpstream, "2", "b", "0.0.0.0"), problem.Invalid, "address", "one server"},
		"a multicast address":           {upstream(settings.CreateUpstream, "2", "b", "ff02::fb"), problem.Invalid, "address", "one server"},
		"a taken name":                  {upstream(settings.CreateUpstream, "2", "taken", "192.0.2.2"), problem.Conflict, "name", `ID "1"`},
		"DoT without a TLS name":        {encrypted(settings.CreateUpstream, "2", "b", func(u *settings.Upstream) { u.TLSName = "" }), problem.Invalid, "tls_name", "needs the name"},
		"a TLS name that is an address": {encrypted(settings.CreateUpstream, "2", "b", func(u *settings.Upstream) { u.TLSName = "192.0.2.1" }), problem.Invalid, "tls_name", "not a host name"},
		"a TLS name with a space":       {encrypted(settings.CreateUpstream, "2", "b", func(u *settings.Upstream) { u.TLSName = "dns example" }), problem.Invalid, "tls_name", "not a host name"},
		"plain DNS with a TLS name":     {encrypted(settings.CreateUpstream, "2", "b", func(u *settings.Upstream) { u.Protocol = wire.Plain }), problem.Invalid, "tls_name", "dot or doh"},
		"no protocol with a TLS name":   {encrypted(settings.CreateUpstream, "2", "b", func(u *settings.Upstream) { u.Protocol = "" }), problem.Invalid, "tls_name", "dot or doh"},
		"DoT with a path":               {encrypted(settings.CreateUpstream, "2", "b", func(u *settings.Upstream) { u.Path = "/dns-query" }), problem.Invalid, "path", "only doh"},
		"a path without a slash":        {encrypted(settings.CreateUpstream, "2", "b", func(u *settings.Upstream) { u.Protocol, u.Path = wire.DoH, "dns-query" }), problem.Invalid, "path", "start"},
		"a path with a template":        {encrypted(settings.CreateUpstream, "2", "b", func(u *settings.Upstream) { u.Protocol, u.Path = wire.DoH, "/dns-query{?dns}" }), problem.Invalid, "path", "start"},
		"an encrypted one that mixes":   {encrypted(settings.CreateUpstream, "2", "b", func(u *settings.Upstream) { u.MixWithEncrypted = true }), problem.Invalid, "mix_with_encrypted", "only for plain"},
		"another's name":                {upstream(settings.ReplaceUpstream, "other", "taken", "192.0.2.3"), problem.Conflict, "name", `ID "1"`},
		"a taken ID":                    {upstream(settings.CreateUpstream, "1", "new", "192.0.2.2"), problem.Conflict, "", "is taken"},
		"replacing nothing":             {upstream(settings.ReplaceUpstream, "none", "new", "192.0.2.2"), problem.NotFound, "", `ID "none"`},
		"deleting nothing":              {upstream(settings.DeleteUpstream, "none", "", ""), problem.NotFound, "", `ID "none"`},
		"no ranges":                     {allow(), problem.Invalid, "allowed_ranges", "at least one"},
		"a range without a size":        {allow("10.0.0.0/8", "192.0.2.1"), problem.Invalid, "allowed_ranges[1]", "such as"},
		"an address in a range":         {allow("192.0.2.1/24"), problem.Invalid, "allowed_ranges[0]", "192.0.2.0/24"},
		"a mapped range":                {allow("::ffff:192.0.2.0/120"), problem.Invalid, "allowed_ranges[0]", "IPv4"},
		"a range twice":                 {allow("2001:db8::/32", "2001:DB8:0::/32"), problem.Invalid, "allowed_ranges[1]", "more than once"},
	} {
		store := settings.NewStore()
		apply(t, store, upstream(settings.CreateUpstream, "1", "taken", "192.0.2.1"))
		apply(t, store, upstream(settings.CreateUpstream, "other", "other", "192.0.2.3"))
		before := store.Snapshot()
		err := test.change.Check()
		if err == nil {
			_, err = store.Apply(replicated.By(tool), test.change)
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
	explicit := upstream(settings.CreateUpstream, "2", "a", "192.0.2.1")
	explicit.Upstream.Protocol = wire.Plain
	if got := apply(t, store, explicit); got.Upstream.ID != "1" {
		t.Errorf("got %+v, want the upstream that exists", got.Upstream)
	}
}

func TestCreationThatDiffersInOneSettingIsAConflict(t *testing.T) {
	t.Parallel()
	plain := settings.Upstream{ID: "1", Name: "a", Address: "192.0.2.1"}
	doh := settings.Upstream{ID: "1", Name: "a", Address: "192.0.2.1", Protocol: wire.DoH, TLSName: "dns.example", Path: "/joe"}
	for name, test := range map[string]struct {
		existing settings.Upstream
		change   func(*settings.Upstream)
	}{
		"plain to dot":       {plain, func(u *settings.Upstream) { u.Protocol, u.TLSName = wire.DoT, "dns.example" }},
		"doh to plain":       {doh, func(u *settings.Upstream) { u.Protocol, u.TLSName, u.Path = wire.Plain, "", "" }},
		"address":            {doh, func(u *settings.Upstream) { u.Address = "192.0.2.2" }},
		"tls_name":           {doh, func(u *settings.Upstream) { u.TLSName = "other.example" }},
		"path":               {doh, func(u *settings.Upstream) { u.Path = "/other" }},
		"mix_with_encrypted": {plain, func(u *settings.Upstream) { u.MixWithEncrypted = true }},
	} {
		store := settings.NewStore()
		apply(t, store, settings.Change{Operation: settings.CreateUpstream, Upstream: &test.existing})
		before := store.Snapshot()
		wanted := test.existing
		wanted.ID = "2"
		test.change(&wanted)
		_, err := store.Apply(replicated.By(tool), settings.Change{Operation: settings.CreateUpstream, Upstream: &wanted})
		var refused *problem.Problem
		if !errors.As(err, &refused) || refused.Kind != problem.Conflict || refused.Field != "name" {
			t.Errorf("%s: got %v, want a conflict", name, err)
		}
		if after := store.Snapshot(); !reflect.DeepEqual(after, before) {
			t.Errorf("%s: the refused creation left %+v", name, after)
		}
	}
}

func TestStoreAlwaysGivesAProtocol(t *testing.T) {
	t.Parallel()
	store := settings.NewStore()
	for _, operation := range []settings.Operation{settings.CreateUpstream, settings.ReplaceUpstream} {
		if got := apply(t, store, upstream(operation, "1", "a", "192.0.2.1")); got.Upstream.Protocol != wire.Plain {
			t.Errorf("%s gave the protocol %q", operation, got.Upstream.Protocol)
		}
		if got := store.Upstreams()[0].Protocol; got != wire.Plain {
			t.Errorf("after %s the protocol is %q", operation, got)
		}
	}
}

func restore(t *testing.T, store *settings.Store, snapshot settings.Snapshot) {
	t.Helper()
	replace, err := store.PrepareRestore(snapshot, nil)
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
		if _, err := store.Apply(replicated.By(tool), create("192.0.2.0/24")); !errors.As(err, &refused) || refused.Kind != problem.Conflict {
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
