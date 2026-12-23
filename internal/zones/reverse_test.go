package zones_test

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func withReverse(c zones.Change) zones.Change {
	c.RecordSet.ReverseRecords = true
	return c
}

func recordSets(t *testing.T, store *zones.Store, zoneID string) []zones.RecordSet {
	t.Helper()
	sets, err := store.RecordSets(zoneID)
	if err != nil {
		t.Fatal(err)
	}
	return sets
}

func TestGeneratedRecordsDoNotDependOnTheOrderOfTheChanges(t *testing.T) {
	t.Parallel()
	zoneChanges := []zones.Change{
		zone("home", "home.example"), zone("lab", "lab.home.example"),
		zone("net", "192.in-addr.arpa"), zone("sub", "2.0.192.in-addr.arpa"),
	}
	setChanges := []zones.Change{
		withReverse(set("home", "s1", "www.home.example", "A", "192.0.2.1", "192.0.2.2", "192.0.3.1")),
		withReverse(set("home", "s2", "API.home.example", "A", "192.0.2.1")),
		withReverse(set("home", "s3", "X.lab.home.example", "A", "192.0.2.1", "192.0.4.1")),
		withReverse(set("lab", "s4", "x.lab.home.example", "A", "192.0.2.1")),
		withReverse(set("home", "s5", "far.home.example", "A", "192.0.5.9")),
		set("sub", "s6", "2.2.0.192.in-addr.arpa", "PTR", "hand.example."),
		set("net", "s7", "1.3.0.192.in-addr.arpa", "CNAME", "elsewhere.example."),
		set("net", "s8", "4.0.192.in-addr.arpa", "NS", "ns.example."),
		set("net", "s9", "5.0.192.in-addr.arpa", "DNAME", "moved.example."),
	}
	held := func(store *zones.Store) map[string][]zones.RecordSet {
		sets := map[string][]zones.RecordSet{}
		for _, id := range []string{"home", "lab", "net", "sub"} {
			sets[id] = recordSets(t, store, id)
		}
		return sets
	}
	first := zones.NewStore()
	apply(t, first, slices.Concat(zoneChanges, setChanges)...)
	want := held(first)
	var generated []string
	for _, id := range []string{"net", "sub"} {
		for _, set := range want[id] {
			if set.Generated {
				generated = append(generated, fmt.Sprint(set.Name, set.Values))
			}
		}
	}
	if want := []string{"1.2.0.192.in-addr.arpa.[API.home.example. www.home.example. x.lab.home.example.]"}; !slices.Equal(generated, want) {
		t.Fatalf("generated %q, want %q", generated, want)
	}
	if got := want["home"]; len(got[1].ReverseConflicts) != 1 {
		t.Errorf("the record set below a DNAME has the conflicts %+v", got[1].ReverseConflicts)
	}

	random := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		random.Shuffle(len(zoneChanges), func(i, j int) { zoneChanges[i], zoneChanges[j] = zoneChanges[j], zoneChanges[i] })
		random.Shuffle(len(setChanges), func(i, j int) { setChanges[i], setChanges[j] = setChanges[j], setChanges[i] })
		store := zones.NewStore()
		apply(t, store, zoneChanges...)
		apply(t, store, setChanges...)
		if got := held(store); !reflect.DeepEqual(got, want) {
			t.Fatalf("in another order the record sets are %+v, want %+v", got, want)
		}
		temporary := setChanges[0].RecordSet
		apply(t, store, zones.Change{Operation: zones.DeleteRecordSet, RecordSet: temporary}, setChanges[0])
		if got := held(store); !reflect.DeepEqual(got, want) {
			t.Fatalf("after %s was gone for a while the record sets are %+v, want %+v", temporary.ID, got, want)
		}
	}
}

func TestSnapshotLeavesOutGeneratedRecordsAndRestoresThem(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z1", "home.example"), zone("z2", "2.0.192.in-addr.arpa"),
		withReverse(set("z1", "s1", "www.home.example", "A", "192.0.2.1")))
	encoded, err := json.Marshal(store.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var decoded zones.Snapshot
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded[1].RecordSets; len(got) != 0 {
		t.Errorf("the snapshot has %+v", got)
	}
	restored := zones.NewStore()
	restore(t, restored, decoded)
	if got, want := recordSets(t, restored, "z2"), recordSets(t, store, "z2"); len(got) != 1 || !reflect.DeepEqual(got, want) {
		t.Errorf("restored %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(restored.Zones(), store.Zones()) {
		t.Errorf("restored %+v, want %+v", restored.Zones(), store.Zones())
	}
	apply(t, restored, zones.Change{Operation: zones.DeleteRecordSet, RecordSet: &zones.RecordSet{ID: "s1", ZoneID: "z1"}})
	if got := recordSets(t, restored, "z2"); len(got) != 0 {
		t.Errorf("after a restore, deleting the address leaves %+v", got)
	}
}

func TestAnAddressWithVeryManyNamesGetsTheFirstOnes(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z1", "home.example"), zone("z2", "2.0.192.in-addr.arpa"))
	for i := 100; i >= 0; i-- {
		apply(t, store, withReverse(set("z1", fmt.Sprint(i), fmt.Sprintf("n%03d.home.example", i), "A", "192.0.2.1")))
	}
	generated := recordSets(t, store, "z2")
	if len(generated) != 1 || len(generated[0].Values) != 100 || generated[0].Values[99] != "n099.home.example." {
		t.Errorf("generated %+v", generated)
	}
	for _, set := range recordSets(t, store, "z1") {
		if want := set.ID == "100"; (len(set.ReverseConflicts) == 1) != want {
			t.Errorf("%s has the conflicts %+v", set.Name, set.ReverseConflicts)
		}
	}
}

func TestNamesWithEscapesGetTheirOwnReverseRecord(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z1", "home.example"), zone("z2", "2.0.192.in-addr.arpa"),
		withReverse(set("z1", "s1", `caf\195\169.home.example`, "A", "192.0.2.1")),
		withReverse(set("z1", "s2", `a\092b.home.example`, "A", "192.0.2.1")),
		withReverse(set("z1", "s3", "HP Printer.home.example", "A", "192.0.2.1")),
	)
	want := []string{`HP\032Printer.home.example.`, `a\092b.home.example.`, `caf\195\169.home.example.`}
	generated := recordSets(t, store, "z2")
	if len(generated) != 1 {
		t.Fatalf("generated %+v", generated)
	}
	got := slices.Sorted(slices.Values(generated[0].Values))
	if !slices.Equal(got, want) {
		t.Errorf("generated %q, want %q", got, want)
	}
	for _, set := range recordSets(t, store, "z1") {
		if len(set.ReverseConflicts) != 0 {
			t.Errorf("%s has the conflicts %+v", set.Name, set.ReverseConflicts)
		}
	}
}

func TestNameThatAMoreSpecificZoneHidesHasNoReverseRecord(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	hidden := withReverse(set("z1", "s1", "x.lab.home.example", "A", "192.0.2.1"))
	apply(t, store, zone("z1", "home.example"), zone("z2", "2.0.192.in-addr.arpa"), hidden)
	require := func(when string, generated, conflicts int) {
		t.Helper()
		if got := recordSets(t, store, "z2"); len(got) != generated {
			t.Errorf("%s: generated %+v, want %d", when, got, generated)
		}
		if got := recordSets(t, store, "z1")[0].ReverseConflicts; len(got) != conflicts {
			t.Errorf("%s: conflicts %+v, want %d", when, got, conflicts)
		}
	}
	require("alone", 1, 0)
	apply(t, store, zone("z3", "lab.home.example"))
	require("below another zone", 0, 1)
	apply(t, store, zones.Change{Operation: zones.DeleteZone, Zone: &zones.Zone{ID: "z3"}})
	require("alone again", 1, 0)
}

func TestGeneratedRecordTakesNamesOutOfAWildcardAsAnyOtherDoes(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z1", "home.example"), zone("z2", "10.in-addr.arpa"),
		set("z2", "w", "*.10.in-addr.arpa", "PTR", "wild.example."),
		withReverse(set("z1", "s1", "www.home.example", "A", "10.0.0.5")))
	for name, want := range map[wire.Name]int{
		"5.0.0.10.in-addr.arpa.": 1, "6.0.0.10.in-addr.arpa.": 0, "1.9.0.10.in-addr.arpa.": 0, "1.0.1.10.in-addr.arpa.": 1,
	} {
		if got, _ := store.Lookup(wire.Query{Name: name, Type: wire.TypePTR}); len(got.Answer) != want {
			t.Errorf("%s answers %+v, want %d records", name, got.Answer, want)
		}
	}
}
