package zones_test

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

var writer = owners.Owner{Kind: owners.APIToken, Name: "tool"}

func zone(id, name string) zones.Change {
	return zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{ID: id, Name: name, SOA: zones.SOA{
		PrimaryServer: name, Mailbox: "nobody.invalid", Refresh: 3600, Retry: 1200, Expire: 604800, NegativeTTL: 300, TTL: 3600,
	}}}
}

func set(zoneID, id, name, recordType string, values ...string) zones.Change {
	return zones.Change{Operation: zones.CreateRecordSet, RecordSet: &zones.RecordSet{
		ID: id, ZoneID: zoneID, Name: name, Type: recordType, TTL: 60, Values: values,
	}}
}

func apply(t *testing.T, store *zones.Store, changes ...zones.Change) {
	t.Helper()
	for _, change := range changes {
		if _, err := store.Apply(replicated.By(writer), change); err != nil {
			t.Fatal(err)
		}
	}
}

func restore(t *testing.T, store *zones.Store, snapshot zones.Snapshot) {
	t.Helper()
	replace, err := store.PrepareRestore(snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	replace()
}

func TestSnapshotRestoresTheSameZones(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store,
		zone("z1", "home.example"), zone("z2", "."),
		set("z1", "s1", "WWW.home.example", "A", "192.0.2.1", "192.0.2.2"),
		set("z1", "s2", `HP\ Printer.home.example.`, "TXT", `"a;b"`),
		set("z2", "s3", "*.lan", "CNAME", "www.home.example."),
	)
	encoded, err := json.Marshal(store.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var decoded zones.Snapshot
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	restored := zones.NewStore()
	apply(t, restored, zone("old", "gone.example"))
	restore(t, restored, decoded)
	if !reflect.DeepEqual(restored.Snapshot(), store.Snapshot()) {
		t.Errorf("restored %+v, want %+v", restored.Snapshot(), store.Snapshot())
	}
	query := wire.Query{Name: "x.lan.", Type: wire.TypeA}
	want, _ := store.Lookup(query)
	if got, _ := restored.Lookup(query); len(got.Answer) != 3 || !reflect.DeepEqual(got, want) {
		t.Errorf("the restored zones answer %+v, want %+v", got, want)
	}
}

func TestSerialWrapsPastZero(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z1", "home.example"))
	snapshot := store.Snapshot()
	snapshot[0].Zone.Serial = math.MaxUint32
	restore(t, store, snapshot)
	apply(t, store, set("z1", "s1", "a.home.example", "A", "192.0.2.1"))
	if z, _ := store.Zone("z1"); z.Serial != 1 {
		t.Errorf("serial %d after the largest one, want 1", z.Serial)
	}
}

func TestRefusedChangeChangesNothing(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z1", "home.example"), set("z1", "s1", "a.home.example", "A", "192.0.2.1"))
	before := store.Snapshot()
	for _, change := range []zones.Change{
		zone("z1", "other.example"),
		set("z1", "s1", "b.home.example", "A", "192.0.2.1"),
		set("z1", "s2", "a.home.example", "CNAME", "b.home.example."),
		{Operation: "rename-zone", Zone: &zones.Zone{ID: "z1"}},
		{Operation: zones.DeleteZone},
	} {
		if _, err := store.Apply(replicated.By(writer), change); err == nil {
			t.Errorf("%+v was accepted", change)
		}
	}
	var refusal *problem.Problem
	if _, err := store.Apply(replicated.By(writer), set("z1", "s2", "elsewhere.example", "A", "192.0.2.1")); !errors.As(err, &refusal) || refusal.Field != "name" {
		t.Errorf("a name outside the zone: %v", err)
	}
	if after := store.Snapshot(); !reflect.DeepEqual(after, before) {
		t.Errorf("zones %+v, want %+v", after, before)
	}
}

func TestMalformedChangeIsRefusedBeforeItIsLogged(t *testing.T) {
	t.Parallel()
	for _, change := range []zones.Change{
		{},
		{Operation: "rename-zone", Zone: &zones.Zone{ID: "z1"}},
		{Operation: zones.CreateZone},
		{Operation: zones.DeleteZone, RecordSet: &zones.RecordSet{ID: "s1"}},
		{Operation: zones.ReplaceRecordSet, Zone: &zones.Zone{ID: "z1"}},
	} {
		if err := change.Check(); err == nil {
			t.Errorf("%+v was accepted", change)
		}
	}
}
