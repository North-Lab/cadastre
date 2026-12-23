package cluster

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func createHome(t *testing.T, node *Node) {
	t.Helper()
	if _, err := node.ChangeZones(origin, zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}}); err != nil {
		t.Fatal(err)
	}
}

// Each change adds a record set and an audit entry, so a snapshot from between the two
// has one without the other.
func TestSnapshotIsOfOneMoment(t *testing.T) {
	t.Parallel()
	node := openReady(t, t.TempDir())
	defer node.Close()
	createHome(t, node)
	done := make(chan error, 1)
	go func() {
		for i := range 300 {
			if _, err := node.ChangeZones(origin, address(fmt.Sprint(i), fmt.Sprintf("n%d.home.example", i), "192.0.2.1")); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for {
		var written bytes.Buffer
		if err := node.WriteSnapshot(&written); err != nil {
			t.Fatal(err)
		}
		var got snapshot
		if err := json.Unmarshal(written.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if sets, entries := len(got.Zones[0].RecordSets), len(got.Audit.Entries); entries != sets+1 {
			t.Fatalf("a snapshot has %d record sets and %d audit entries", sets, entries)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
	}
}

func TestSlowSnapshotHoldsUpNothing(t *testing.T) {
	t.Parallel()
	node := openReady(t, t.TempDir())
	defer node.Close()
	createHome(t, node)
	// Nothing reads the other end until the change is made.
	from, to := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- node.WriteSnapshot(to) }()
	if _, err := io.ReadFull(from, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := node.ChangeZones(origin, address("1", "www.home.example", "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	store, err := node.Zones()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := store.Lookup(wire.Query{Name: "www.home.example.", Type: wire.TypeA}); len(got.Answer) != 1 {
		t.Errorf("during a snapshot the node answers %+v", got)
	}
	go io.Copy(io.Discard, from)
	if err := <-done; err != nil {
		t.Error(err)
	}
}
