package cluster

import (
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func openReachable(t *testing.T, dataDir, id string, secrets *sealed.Box) *Node {
	t.Helper()
	return openWithClock(t, dataDir, id, secrets, nil)
}

func openWithClock(t *testing.T, dataDir, id string, secrets *sealed.Box, now func() time.Time) *Node {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	node, err := Open(Options{DataDir: dataDir, ID: id, Secrets: secrets, Events: events.NewStream(), Log: slog.New(slog.DiscardHandler), Listener: listener, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	return node
}

// The log that a new node needs can be gone, and it then gets a snapshot. Only this
// package can remove the log without thousands of changes.
func TestNewNodeCatchesUpFromASnapshot(t *testing.T) {
	t.Parallel()
	secrets := newSecrets(t, 1)
	first := openReachable(t, t.TempDir(), "node-1", secrets)
	change := func(c zones.Change) {
		t.Helper()
		if _, err := first.ChangeZones(origin, c); err != nil {
			t.Fatal(err)
		}
	}
	change(zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}})
	change(address("1", "www.home.example", "192.0.2.1"))
	_, value, err := first.CreateJoinToken(origin, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if err := Join(t.Context(), JoinOptions{DataDir: dataDir, ID: "node-2", Secrets: secrets, Address: first.link.Address(), Token: value}); err != nil {
		t.Fatal(err)
	}
	if err := first.raft.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	oldest, err := first.store.FirstIndex()
	if err != nil {
		t.Fatal(err)
	}
	if err := first.store.DeleteRange(oldest, first.raft.AppliedIndex()); err != nil {
		t.Fatal(err)
	}

	second := openReachable(t, dataDir, "node-2", secrets)
	store, err := second.Zones()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := store.Lookup(wire.Query{Name: "www.home.example.", Type: wire.TypeA}); len(got.Answer) != 1 {
		t.Errorf("the new node answers %+v", got)
	}
	if second.snapshotIndex() == 0 {
		t.Error("the new node got no snapshot, so this tested nothing")
	}
	if _, err := second.ChangeZones(origin, address("2", "new.home.example", "192.0.2.2")); err != nil {
		t.Errorf("a change on the new node gives %v", err)
	}
}
