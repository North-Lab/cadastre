package virtualips_test

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/virtualips"
)

var joe = owners.Owner{Kind: owners.APIToken, Name: "joe"}

func lan() virtualips.VirtualIP {
	return virtualips.VirtualIP{ID: "a", Name: "lan", Address: "192.168.1.53", RouterID: 53, TakeBackAfter: 300}
}

func create(t *testing.T, store *virtualips.Store, wanted virtualips.VirtualIP) error {
	t.Helper()
	_, err := store.Apply(replicated.By(joe), virtualips.Change{Operation: virtualips.Create, VirtualIP: &wanted})
	return err
}

func TestCheckNamesTheFieldAtFault(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(*virtualips.VirtualIP)
		field  string
	}{
		"IPv4 with multicast": {func(*virtualips.VirtualIP) {}, ""},
		"IPv6 with node addresses": {func(v *virtualips.VirtualIP) {
			v.Address, v.NodeAddresses = "fd00::53", []string{"fd00::1", "fd00::2"}
		}, ""},
		"preferred nodes":        {func(v *virtualips.VirtualIP) { v.PreferredNodes = []string{"dns-1", "dns-2"} }, ""},
		"bad name":               {func(v *virtualips.VirtualIP) { v.Name = "a b" }, "name"},
		"no address":             {func(v *virtualips.VirtualIP) { v.Address = "" }, "address"},
		"a range":                {func(v *virtualips.VirtualIP) { v.Address = "192.168.1.53/24" }, "address"},
		"multicast address":      {func(v *virtualips.VirtualIP) { v.Address = "224.0.0.18" }, "address"},
		"loopback":               {func(v *virtualips.VirtualIP) { v.Address = "127.0.0.1" }, "address"},
		"link-local":             {func(v *virtualips.VirtualIP) { v.Address = "fe80::1" }, "address"},
		"IPv4 written as IPv6":   {func(v *virtualips.VirtualIP) { v.Address = "::ffff:192.168.1.53" }, "address"},
		"no router ID":           {func(v *virtualips.VirtualIP) { v.RouterID = 0 }, "virtual_router_id"},
		"large router ID":        {func(v *virtualips.VirtualIP) { v.RouterID = 256 }, "virtual_router_id"},
		"no wait":                {func(v *virtualips.VirtualIP) { v.TakeBackAfter = 0 }, "take_back_after"},
		"a wait of over a day":   {func(v *virtualips.VirtualIP) { v.TakeBackAfter = 86401 }, "take_back_after"},
		"node of another family": {func(v *virtualips.VirtualIP) { v.NodeAddresses = []string{"192.168.1.1", "fd00::1"} }, "node_addresses[1]"},
		"node address twice":     {func(v *virtualips.VirtualIP) { v.NodeAddresses = []string{"192.168.1.1", "192.168.1.1"} }, "node_addresses[1]"},
		"itself as a node":       {func(v *virtualips.VirtualIP) { v.NodeAddresses = []string{"192.168.1.53"} }, "node_addresses[0]"},
		"too many node addresses": {func(v *virtualips.VirtualIP) {
			for i := range 33 {
				v.NodeAddresses = append(v.NodeAddresses, fmt.Sprintf("192.168.2.%d", i+1))
			}
		}, "node_addresses"},
		"bad node ID":    {func(v *virtualips.VirtualIP) { v.PreferredNodes = []string{"dns-1", "-"} }, "preferred_nodes[1]"},
		"node twice":     {func(v *virtualips.VirtualIP) { v.PreferredNodes = []string{"dns-1", "dns-1"} }, "preferred_nodes[1]"},
		"too many nodes": {func(v *virtualips.VirtualIP) { v.PreferredNodes = strings.Split("a b c d e f g h i j k", " ") }, "preferred_nodes"},
	} {
		wanted := lan()
		test.change(&wanted)
		err := wanted.Check()
		var refusal *problem.Problem
		if errors.As(err, &refusal); (err == nil) != (test.field == "") || err != nil && (refusal == nil || refusal.Field != test.field) {
			t.Errorf("%s: %v (%+v), want a fault in %q", name, err, refusal, test.field)
		}
	}
}

func TestTwoVirtualIPsCannotShareAnAddressOrARouterID(t *testing.T) {
	t.Parallel()
	store := virtualips.NewStore()
	first := lan()
	first.Address = "fd00::53"
	if err := create(t, store, first); err != nil {
		t.Fatal(err)
	}
	for field, address := range map[string]string{"address": "FD00:0::53", "virtual_router_id": "fd00::54"} {
		second := lan()
		second.ID, second.Name, second.Address = "b", "other", address
		if field == "address" {
			second.RouterID = 54
		}
		var refusal *problem.Problem
		if err := create(t, store, second); !errors.As(err, &refusal) || refusal.Kind != problem.Conflict || refusal.Field != field {
			t.Errorf("the same %s: %v", field, err)
		}
	}
	// VRRP for IPv4 and for IPv6 have nothing to do with each other.
	second := lan()
	second.ID, second.Name = "b", "lan-v4"
	if err := create(t, store, second); err != nil {
		t.Errorf("the same router ID for the other family: %v", err)
	}
	second.Address = "fd00::53"
	if _, err := store.Apply(replicated.By(joe), virtualips.Change{Operation: virtualips.Replace, VirtualIP: &second}); err == nil {
		t.Error("a replacement took the address of another one")
	}
	if got := store.VirtualIPs(); len(got) != 2 || got[1].Address != "192.168.1.53" {
		t.Errorf("after refusals there are %+v", got)
	}
}

func TestEveryChangeAndRestoreTellsWhoFollows(t *testing.T) {
	t.Parallel()
	store := virtualips.NewStore()
	_, changed := store.Follow()
	requireChanged := func(what string) {
		t.Helper()
		select {
		case <-changed:
		default:
			t.Errorf("%s was not told", what)
		}
		_, changed = store.Follow()
	}
	wanted := lan()
	wanted.NodeAddresses, wanted.PreferredNodes = []string{"192.168.1.1"}, []string{"dns-1"}
	if err := create(t, store, wanted); err != nil {
		t.Fatal(err)
	}
	requireChanged("a creation")

	restored := virtualips.NewStore()
	_, changed = restored.Follow()
	replace, err := restored.PrepareRestore(store.Snapshot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	replace()
	requireChanged("a restore")
	wanted.Owner = joe
	if got := restored.VirtualIPs(); !slices.EqualFunc(got, []virtualips.VirtualIP{wanted}, func(a, b virtualips.VirtualIP) bool { return reflect.DeepEqual(a, b) }) {
		t.Errorf("restored %+v, want %+v", got, wanted)
	}
	clash := wanted
	clash.ID, clash.Name = "b", "b"
	if _, err := restored.PrepareRestore(virtualips.Snapshot{wanted, clash}, nil); err == nil {
		t.Error("a snapshot with one address twice was read")
	}
}
