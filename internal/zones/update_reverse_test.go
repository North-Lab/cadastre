package zones_test

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

var updateKey = owners.Owner{Kind: owners.UpdateKey, Name: "k"}

func add(name, recordType, value string, ttl uint32) zones.Step {
	return zones.Step{Action: wire.AddValue, Name: name, Type: recordType, TTL: ttl, Value: value, ID: "new-" + recordType + "-" + name}
}

func update(t *testing.T, store *zones.Store, zone string, steps ...zones.Step) (zones.Outcome, []zones.ChangedSet) {
	t.Helper()
	outcome, changed, err := store.ApplyUpdate(updateKey, noLimits{}, zones.Update{Zone: zone, Steps: steps})
	if err != nil {
		t.Fatal(err)
	}
	return outcome, changed
}

func describeSets(sets []zones.ShownRecordSet) []string {
	var lines []string
	for _, set := range sets {
		lines = append(lines, fmt.Sprintf("%s %d %s %s", set.Name, set.TTL, set.Type, strings.Join(set.Values, ",")))
	}
	return lines
}

func serialOf(t *testing.T, store *zones.Store, id string) uint32 {
	t.Helper()
	zone, err := store.Zone(id)
	if err != nil {
		t.Fatal(err)
	}
	return zone.Serial
}

// requireSameAfterRestore finds a generated record set that does not fit what is stored.
func requireSameAfterRestore(t *testing.T, what string, store *zones.Store, ids ...string) {
	t.Helper()
	restored := zones.NewStore()
	restore(t, restored, store.Snapshot())
	for _, id := range ids {
		if got, want := recordSets(t, store, id), recordSets(t, restored, id); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %s has %+v, and after a restore %+v", what, id, got, want)
		}
	}
}

func TestUpdateOfAnAddressChangesItsReverseRecords(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("home", "home.example"), zone("net", "2.0.192.in-addr.arpa"))
	if _, err := store.Apply(replicated.By(updateKey), withReverse(set("home", "www", "www.home.example", "A", "192.0.2.1"))); err != nil {
		t.Fatal(err)
	}
	const www = "www.home.example"
	deleteWWW := zones.Step{Action: wire.DeleteSet, Name: www, Type: "A"}
	for _, test := range []struct {
		what  string
		steps []zones.Step
		code  wire.Code
		want  []string
	}{
		{"another address", []zones.Step{add(www, "A", "192.0.2.2", 60)}, wire.Success,
			[]string{"1.2.0.192.in-addr.arpa. 60 PTR www.home.example.", "2.2.0.192.in-addr.arpa. 60 PTR www.home.example."}},
		{"one address less", []zones.Step{{Action: wire.DeleteValue, Name: www, Type: "A", Value: "192.0.2.1"}}, wire.Success,
			[]string{"2.2.0.192.in-addr.arpa. 60 PTR www.home.example."}},
		{"another TTL", []zones.Step{add(www, "A", "192.0.2.2", 90)}, wire.Success,
			[]string{"2.2.0.192.in-addr.arpa. 90 PTR www.home.example."}},
		{"deleted and added again", []zones.Step{deleteWWW, add(www, "A", "192.0.2.3", 90)}, wire.Success,
			[]string{"3.2.0.192.in-addr.arpa. 90 PTR www.home.example."}},
		{"refused at its second step", []zones.Step{deleteWWW, add("a.www.home.example", "DNAME", "x.example.", 60), add("b.a.www.home.example", "A", "192.0.2.4", 60)}, wire.Refused,
			[]string{"3.2.0.192.in-addr.arpa. 90 PTR www.home.example."}},
		{"nothing new", []zones.Step{deleteWWW, add(www, "A", "192.0.2.3", 90)}, wire.Success,
			[]string{"3.2.0.192.in-addr.arpa. 90 PTR www.home.example."}},
		{"a new record set", []zones.Step{add("api.home.example", "A", "192.0.2.9", 60)}, wire.Success,
			[]string{"3.2.0.192.in-addr.arpa. 90 PTR www.home.example."}},
		{"the name deleted", []zones.Step{{Action: wire.DeleteName, Name: www}}, wire.Success, nil},
	} {
		before, serial := describeSets(recordSets(t, store, "net")), serialOf(t, store, "net")
		outcome, _ := update(t, store, "home.example", test.steps...)
		if outcome.Code != test.code {
			t.Fatalf("%s gave %+v", test.what, outcome)
		}
		got := describeSets(recordSets(t, store, "net"))
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: the reverse zone has %q, want %q", test.what, got, test.want)
		}
		if !slices.Equal(got, before) {
			serial++
		}
		if now := serialOf(t, store, "net"); now != serial {
			t.Errorf("%s: the reverse zone has the serial %d, want %d", test.what, now, serial)
		}
		requireSameAfterRestore(t, test.what, store, "home", "net")
	}
}

func TestUpdateOfAGeneratedRecordSetIsRefused(t *testing.T) {
	t.Parallel()
	const ptr = "1.2.0.192.in-addr.arpa"
	open := func() *zones.Store {
		store := zones.NewStore()
		apply(t, store, zone("home", "home.example"), zone("net", "2.0.192.in-addr.arpa"),
			withReverse(set("home", "www", "www.home.example", "A", "192.0.2.1")))
		return store
	}
	store := open()
	before, serial := recordSets(t, store, "net"), serialOf(t, store, "net")
	for what, step := range map[string]zones.Step{
		"adding a value":     add(ptr, "PTR", "hand.example.", 60),
		"deleting its value": {Action: wire.DeleteValue, Name: ptr, Type: "PTR", Value: "www.home.example."},
		"deleting the set":   {Action: wire.DeleteSet, Name: ptr, Type: "PTR"},
		"deleting the name":  {Action: wire.DeleteName, Name: ptr},
	} {
		// The first step must be undone.
		got, changed := update(t, store, "2.0.192.in-addr.arpa", add("8.2.0.192.in-addr.arpa", "PTR", "x.example.", 60), step)
		if got.Code != wire.Refused || !strings.Contains(got.Reason, "generated from the addresses of www.home.example.") || got.NotOwned != nil || changed != nil {
			t.Errorf("%s gave %+v and changed %+v", what, got, changed)
		}
		if now := recordSets(t, store, "net"); !reflect.DeepEqual(now, before) || serialOf(t, store, "net") != serial {
			t.Errorf("%s left %+v, want %+v", what, now, before)
		}
	}

	for what, test := range map[string]struct {
		step zones.Step
		want []string
	}{
		"a TXT beside it":  {add(ptr, "TXT", `"x"`, 60), []string{ptr + ". 60 PTR www.home.example.", ptr + ` 60 TXT "x"`}},
		"a CNAME in place": {add(ptr, "CNAME", "elsewhere.example.", 60), []string{ptr + " 60 CNAME elsewhere.example."}},
		"a DNAME above":    {add("2.0.192.in-addr.arpa", "DNAME", "elsewhere.example.", 60), []string{"2.0.192.in-addr.arpa 60 DNAME elsewhere.example."}},
	} {
		store := open()
		serial := serialOf(t, store, "net")
		got, changed := update(t, store, "2.0.192.in-addr.arpa", test.step)
		if got.Code != wire.Success || len(changed) != 1 || changed[0].Before != nil || changed[0].After.Type != test.step.Type {
			t.Errorf("%s gave %+v and changed %+v", what, got, changed)
		}
		sets := describeSets(recordSets(t, store, "net"))
		slices.Sort(sets)
		slices.Sort(test.want)
		if !slices.Equal(sets, test.want) {
			t.Errorf("%s: the zone has %q, want %q", what, sets, test.want)
		}
		if now := serialOf(t, store, "net"); now != serial+1 {
			t.Errorf("%s: the serial went from %d to %d", what, serial, now)
		}
		requireSameAfterRestore(t, what, store, "home", "net")
	}
}
