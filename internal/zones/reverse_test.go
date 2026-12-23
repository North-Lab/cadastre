package zones_test

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func withReverse(c zones.Change) zones.Change {
	c.RecordSet.ReverseRecords = true
	return c
}

func recordSets(t *testing.T, store *zones.Store, zoneID string) []zones.ShownRecordSet {
	t.Helper()
	sets, err := store.RecordSets(zoneID)
	if err != nil {
		t.Fatal(err)
	}
	return sets
}

// requireConflicts wants one conflict of the address for each part of a reason.
func requireConflicts(t *testing.T, set zones.ShownRecordSet, address string, reasons ...string) {
	t.Helper()
	if !slices.EqualFunc(set.ReverseConflicts, reasons, func(c zones.ReverseConflict, reason string) bool {
		return c.Address == address && strings.Contains(c.Reason, reason)
	}) {
		t.Errorf("%s has the conflicts %+v, want %q for %s", set.Name, set.ReverseConflicts, reasons, address)
	}
}

func TestGeneratedRecordsDoNotDependOnTheOrderOfTheChanges(t *testing.T) {
	t.Parallel()
	zoneChanges := []zones.Change{
		zone("home", "home.example"), zone("lab", "lab.home.example"),
		zone("net", "192.in-addr.arpa"), zone("sub", "2.0.192.in-addr.arpa"),
	}
	setChanges := []zones.Change{
		withReverse(set("home", "s1", "www.home.example", "A", "192.0.2.1", "192.0.2.2", "192.0.3.1", "192.0.4.2")),
		withReverse(set("home", "s2", "API.home.example", "A", "192.0.2.1")),
		withReverse(set("home", "s3", "X.lab.home.example", "A", "192.0.2.1", "192.0.4.1")),
		withReverse(set("lab", "s4", "x.lab.home.example", "A", "192.0.2.1")),
		withReverse(set("home", "s5", "far.home.example", "A", "192.0.5.9")),
		set("sub", "s6", "2.2.0.192.in-addr.arpa", "PTR", "hand.example."),
		set("net", "s7", "1.3.0.192.in-addr.arpa", "CNAME", "elsewhere.example."),
		set("net", "s8", "4.0.192.in-addr.arpa", "NS", "ns.example."),
		set("net", "s9", "5.0.192.in-addr.arpa", "DNAME", "moved.example."),
	}
	held := func(store *zones.Store) map[string][]zones.ShownRecordSet {
		sets := map[string][]zones.ShownRecordSet{}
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
	if got := want["home"][2].ReverseConflicts; len(got) != 3 || got[2].Address != "192.0.4.2" || !strings.Contains(got[2].Reason, `delegated to other servers by the NS record set of "4.0.192.in-addr.arpa"`) {
		t.Errorf("the record set with an address below an NS has the conflicts %+v", got)
	}

	random := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		store := zones.NewStore()
		waiting := slices.Concat(zoneChanges, setChanges)
		random.Shuffle(len(waiting), func(i, j int) { waiting[i], waiting[j] = waiting[j], waiting[i] })
		for len(waiting) > 0 {
			next := slices.IndexFunc(waiting, func(c zones.Change) bool {
				if c.Zone != nil {
					return true
				}
				_, err := store.Zone(c.RecordSet.ZoneID)
				return err == nil
			})
			apply(t, store, waiting[next])
			waiting = slices.Delete(waiting, next, next+1)
		}
		if got := held(store); !reflect.DeepEqual(got, want) {
			t.Fatalf("in another order the record sets are %+v, want %+v", got, want)
		}
		again := setChanges[random.IntN(len(setChanges))]
		temporary := again.RecordSet
		apply(t, store, zones.Change{Operation: zones.DeleteRecordSet, RecordSet: temporary}, again)
		if got := held(store); !reflect.DeepEqual(got, want) {
			t.Fatalf("after %s was gone for a while the record sets are %+v, want %+v", temporary.ID, got, want)
		}
	}
}

func TestEveryChangeLeavesWhatARestoreWouldGenerate(t *testing.T) {
	t.Parallel()
	of := func(operation zones.Operation, c zones.Change) zones.Change {
		c.Operation = operation
		return c
	}
	idOfSet := func(operation zones.Operation, zoneID, id string) zones.Change {
		return zones.Change{Operation: operation, RecordSet: &zones.RecordSet{ID: id, ZoneID: zoneID}}
	}
	idOfZone := func(operation zones.Operation, id string) zones.Change {
		return zones.Change{Operation: operation, Zone: &zones.Zone{ID: id}}
	}
	overlay := of(zones.ReplaceZone, zone("home", "home.example"))
	overlay.Zone.Overlay = true
	const reverseName = "1.2.0.192.in-addr.arpa"
	store := zones.NewStore()
	for i, step := range []struct {
		change    zones.Change
		generated int
	}{
		{zone("home", "home.example"), 0},
		{withReverse(set("home", "www", "www.lab.home.example", "A", "192.0.2.1", "192.0.2.2")), 0},
		{zone("net", "192.in-addr.arpa"), 2},
		{overlay, 2},
		{idOfZone(zones.TakeOverZone, "net"), 2},
		{idOfSet(zones.TakeOverRecordSet, "home", "www"), 2},
		{of(zones.ReplaceRecordSet, withReverse(set("home", "www", "www.lab.home.example", "A", "192.0.2.1", "192.0.3.3", "192.0.3.4"))), 3},
		{set("net", "ptr", reverseName, "PTR", "hand.example."), 2},
		{idOfSet(zones.DeleteRecordSet, "net", "ptr"), 3},
		{set("net", "cname", reverseName, "CNAME", "hand.example."), 2},
		{idOfSet(zones.DeleteRecordSet, "net", "cname"), 3},
		{set("net", "ns", "3.0.192.in-addr.arpa", "NS", "ns.example."), 1},
		{idOfSet(zones.DeleteRecordSet, "net", "ns"), 3},
		{set("net", "dname", "0.192.in-addr.arpa", "DNAME", "moved.example."), 0},
		{idOfSet(zones.DeleteRecordSet, "net", "dname"), 3},
		{zone("sub", "3.0.192.in-addr.arpa"), 3},
		{idOfZone(zones.DeleteZone, "sub"), 3},
		{zone("lab", "lab.home.example"), 0},
		{idOfZone(zones.DeleteZone, "lab"), 3},
		{idOfSet(zones.DeleteRecordSet, "home", "www"), 0},
	} {
		apply(t, store, step.change)
		restored := zones.NewStore()
		restore(t, restored, store.Snapshot())
		generated := 0
		for _, z := range store.Zones() {
			got, want := recordSets(t, store, z.ID), recordSets(t, restored, z.ID)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("step %d, %s: %s has %+v, and %+v after a restore", i, step.change.Operation, z.Name, got, want)
			}
			for _, set := range got {
				if set.Generated {
					generated++
				}
			}
		}
		if generated != step.generated {
			t.Errorf("step %d, %s: %d generated record sets, want %d", i, step.change.Operation, generated, step.generated)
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
		var reasons []string
		if set.ID == "100" {
			reasons = []string{"already has 100 names, which is the most that are generated"}
		}
		requireConflicts(t, set, "192.0.2.1", reasons...)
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
	require := func(when string, generated int, reasons ...string) {
		t.Helper()
		if got := recordSets(t, store, "z2"); len(got) != generated {
			t.Errorf("%s: generated %+v, want %d", when, got, generated)
		}
		requireConflicts(t, recordSets(t, store, "z1")[0], "192.0.2.1", reasons...)
	}
	require("alone", 1)
	apply(t, store, zone("z3", "lab.home.example"))
	require("below another zone", 0, `the zone "lab.home.example" answers for this name instead`)
	apply(t, store, zones.Change{Operation: zones.DeleteZone, Zone: &zones.Zone{ID: "z3"}})
	require("alone again", 1)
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
