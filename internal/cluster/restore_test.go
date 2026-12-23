package cluster

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/nodes"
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

func restored(t *testing.T, state snapshot, takenAt time.Time) *Node {
	t.Helper()
	content, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if err := Restore(RestoreOptions{DataDir: dataDir, ID: "node-1", Secrets: newSecrets(t, 1), TakenAt: takenAt}, bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	node := openReady(t, dataDir)
	t.Cleanup(func() { node.Close() })
	return node
}

func TestSnapshotLeavesTheNodesAndTheirKeysOut(t *testing.T) {
	t.Parallel()
	node := openReady(t, t.TempDir())
	defer node.Close()
	createHome(t, node)
	if err := node.createAuthority(origin); err != nil {
		t.Fatal(err)
	}
	token := nodes.JoinToken{ID: "j", Hash: "hash", ExpiresAt: time.Now().Add(time.Hour)}
	if _, err := node.changeNodes(origin, nodes.Change{Operation: nodes.CreateJoinToken, Token: &token}); err != nil {
		t.Fatal(err)
	}
	held := node.state.current()
	if held.Nodes.Roster.IsZero() || len(held.Nodes.Tokens) != 1 {
		t.Fatal("the cluster has no certificate authority or no join token")
	}
	var written bytes.Buffer
	if err := node.WriteSnapshot(&written); err != nil {
		t.Fatal(err)
	}
	if text := written.String(); strings.Contains(text, "sealed_key") || strings.Contains(text, `"nodes":`) {
		t.Errorf("the snapshot has the nodes: %s", text)
	}

	again := restored(t, held, time.Now())
	if got := again.state.nodes.Snapshot(); !got.Roster.IsZero() || len(got.Tokens) > 0 {
		t.Errorf("from a snapshot with nodes, the new cluster has %+v", got)
	}
	if store, err := again.Zones(); err != nil || len(store.Zones()) != 1 {
		t.Errorf("the zones are gone: %v", err)
	}
}

func TestRestoringRaisesSerialNumbersByTheAgeOfTheSnapshot(t *testing.T) {
	t.Parallel()
	node := openReady(t, t.TempDir())
	defer node.Close()
	createHome(t, node)
	const day = 24 * time.Hour
	for name, test := range map[string]struct {
		serial uint32
		age    time.Duration
		want   uint32
	}{
		"days old":        {1000, 5 * day, 1000 + 5*86400 + 3600},
		"from the future": {1000, -5 * day, 1000 + 3600},
		"wraps to zero":   {math.MaxUint32 - 3599, -day, 1},
		"wraps past zero": {math.MaxUint32, -day, 3599},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			state := node.state.current()
			state.Zones[0].Zone.Serial = test.serial
			store, err := restored(t, state, time.Now().Add(-test.age)).Zones()
			if err != nil {
				t.Fatal(err)
			}
			// The clock goes on between the two calls.
			if got := store.Zones()[0].Serial; got-test.want > 60 {
				t.Errorf("the serial number went from %d to %d, want %d", test.serial, got, test.want)
			}
		})
	}
}

func TestRestoredClusterKeepsTheFormatIfTheVersionStillWritesIt(t *testing.T) {
	t.Parallel()
	old := newUpgradable(t, "node-1")
	old.start(1, "")
	createHome(t, old.Node)
	var written bytes.Buffer
	if err := old.WriteSnapshot(&written); err != nil {
		t.Fatal(err)
	}
	for newest, want := range map[int]int{1: 1, 2: 1, 3: 2} {
		t.Run(fmt.Sprintf("with a version that reads format %d", newest), func(t *testing.T) {
			t.Parallel()
			node := newUpgradable(t, "node-1")
			if err := Restore(RestoreOptions{DataDir: node.dataDir, ID: node.id, Secrets: newSecrets(t, 1), TakenAt: time.Now(), newest: newest}, bytes.NewReader(written.Bytes())); err != nil {
				t.Fatal(err)
			}
			// Without a directory for snapshots, no other format starts.
			node.start(newest, "")
			if got := node.state.nodes.Format().Number; got != want {
				t.Errorf("the restored cluster uses format %d, want %d", got, want)
			}
			if store, err := node.Zones(); err != nil || len(store.Zones()) != 1 {
				t.Errorf("the zones are gone: %v", err)
			}
		})
	}
}
