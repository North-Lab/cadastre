package zones_test

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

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
	if want := []string{"1.2.0.192.in-addr.arpa.[API.home.example. www.home.example. X.lab.home.example.]"}; !slices.Equal(generated, want) {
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
