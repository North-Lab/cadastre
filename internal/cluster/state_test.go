package cluster

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"reflect"
	"testing"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func newState() *replicatedState {
	return &replicatedState{zones: zones.NewStore(), settings: settings.NewStore(), log: slog.New(slog.DiscardHandler)}
}

func openReady(t *testing.T, dataDir string) *Node {
	t.Helper()
	node, err := Open(dataDir, "node-1", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	return node
}

func address(id, name, value string) zones.Change {
	return zones.Change{Operation: zones.CreateRecordSet, RecordSet: &zones.RecordSet{
		ID: id, ZoneID: "z", Name: name, Type: "A", TTL: 60, Values: []string{value},
	}}
}

func TestZonesSurviveARaftSnapshotAndTheLogAfterIt(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	node := openReady(t, dataDir)
	change := func(c zones.Change) {
		t.Helper()
		if _, err := node.ChangeZones(c); err != nil {
			t.Fatal(err)
		}
	}
	change(zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}})
	change(address("1", "before.home.example", "192.0.2.1"))
	if err := node.raft.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	// Without the log that the snapshot covers, only the snapshot can bring it back.
	first, err := node.store.FirstIndex()
	if err != nil {
		t.Fatal(err)
	}
	covered := node.raft.AppliedIndex()
	change(address("2", "after.home.example", "192.0.2.2"))
	want := node.state.zones.Snapshot()
	if err := node.raft.Shutdown().Error(); err != nil {
		t.Fatal(err)
	}
	if err := node.store.DeleteRange(first, covered); err != nil {
		t.Fatal(err)
	}
	if err := node.store.Close(); err != nil {
		t.Fatal(err)
	}

	node = openReady(t, dataDir)
	defer node.Close()
	store, err := node.Zones()
	if err != nil {
		t.Fatal(err)
	}
	if got := node.state.zones.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Errorf("zones %+v, want %+v", got, want)
	}
	for _, name := range []wire.Name{"before.home.example.", "after.home.example."} {
		if got, _ := store.Lookup(wire.Query{Name: name, Type: wire.TypeA}); len(got.Answer) != 1 {
			t.Errorf("%s answers %+v", name, got)
		}
	}
}

// The files in testdata are in the formats that nodes have written. A node must always
// be able to load what it accepted before, whatever an upgrade of the DNS
// library changes, so add to them and never regenerate them.
func TestStoredLogAndSnapshotStillLoad(t *testing.T) {
	t.Parallel()
	log, err := os.ReadFile("testdata/log.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile("testdata/snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	var want snapshot
	if err := json.Unmarshal(stored, &want); err != nil {
		t.Fatal(err)
	}

	replayed := newState()
	for i, line := range bytes.Split(bytes.TrimSpace(log), []byte("\n")) {
		if applied := replayed.Apply(&raft.Log{Index: uint64(i + 1), Data: line}).(result); applied.err != nil {
			t.Errorf("log entry %d: %v", i+1, applied.err)
		}
	}
	restored := newState()
	if err := restored.Restore(io.NopCloser(bytes.NewReader(stored))); err != nil {
		t.Fatal(err)
	}
	for from, state := range map[string]*replicatedState{"log": replayed, "snapshot": restored} {
		if got := state.zones.Snapshot(); !reflect.DeepEqual(got, want.Zones) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Zones)
		}
		if got := state.settings.Snapshot(); !reflect.DeepEqual(got, want.Settings) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Settings)
		}
		checkStoredAnswers(t, from, state.zones)
	}
}
