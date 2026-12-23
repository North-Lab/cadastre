package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/zones"
)

func openLeader(t *testing.T) *Node {
	t.Helper()
	return openReachable(t, t.TempDir(), "node-1", newSecrets(t, 1))
}

func openJoined(t *testing.T, leader *Node, id string, secrets *sealed.Box) *Node {
	t.Helper()
	_, value, err := leader.CreateJoinToken(origin, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if err := Join(t.Context(), JoinOptions{DataDir: dataDir, ID: id, Secrets: secrets, Address: leader.link.Address(), Token: value}); err != nil {
		t.Fatal(err)
	}
	return openReachable(t, dataDir, id, secrets)
}

// Either removal alone leaves a quorum of the nodes that run, and both do not.
func TestConcurrentRemovalsLeaveAQuorum(t *testing.T) {
	t.Parallel()
	secrets := newSecrets(t, 1)
	leader := openReachable(t, t.TempDir(), "node-1", secrets)
	openJoined(t, leader, "node-2", secrets)
	openJoined(t, leader, "node-3", secrets)
	if err := openJoined(t, leader, "node-4", secrets).Close(); err != nil {
		t.Fatal(err)
	}

	var removals sync.WaitGroup
	refused := make(chan error, 2)
	for _, id := range []string{"node-2", "node-3"} {
		removals.Go(func() {
			if _, err := leader.removeAsLeader(t.Context(), removalOf(leader, id)); err != nil {
				refused <- err
			}
		})
	}
	removals.Wait()
	close(refused)
	var reasons []error
	for err := range refused {
		reasons = append(reasons, err)
	}
	var refusal *problem.Problem
	if len(reasons) != 1 || !errors.As(reasons[0], &refusal) || refusal.Kind != problem.Conflict {
		t.Errorf("the removals fail with %v, want one conflict", reasons)
	}
	if servers := leader.servers(); len(servers) != 3 {
		t.Errorf("Raft has the servers %+v, want three", servers)
	}
	if _, _, err := leader.CreateJoinToken(origin, time.Hour); err != nil {
		t.Errorf("a change after the removals gives %v", err)
	}
}

func TestLeaderRefusesAnothersChangeThatItCannotRead(t *testing.T) {
	t.Parallel()
	leader := openLeader(t)
	before := leader.raft.LastIndex()
	for name, change := range map[string]string{
		"an unknown field":     `{"future":true}`,
		"an unknown operation": `{"zones":{"operation":"rename-zone","zone":{"id":"z"}}}`,
		"an unknown value":     `{"zones":{"operation":"create-record-set","record_set":{"id":"r","zone_id":"z","name":"a.home.example","type":"FUTURE","ttl":60,"values":["x"]}}}`,
		"a start of a format":  `{"time":"2027-01-01T00:00:00Z","nodes":{"operation":"start-format","format":{"number":2}}}`,
		"another's version":    `{"time":"2027-01-01T00:00:00Z","nodes":{"operation":"say-version","node":{"id":"node-1","number":1,"reads":{"format":1,"count":9}}}}`,
		"no kind of change":    `{"time":"2027-01-01T00:00:00Z"}`,
	} {
		if _, err := leader.changeForAnother(proposal{1, json.RawMessage(change)}); err == nil {
			t.Errorf("a change with %s was accepted", name)
		}
	}
	if _, err := leader.changeForAnother(proposal{2, json.RawMessage(`{"login":{}}`)}); err == nil {
		t.Error("a change in a newer format was accepted")
	}
	if after := leader.raft.LastIndex(); after != before || leader.state.unreadable() != nil {
		t.Errorf("the log went from %d to %d, and the state has the fault %v", before, after, leader.state.unreadable())
	}
}

func TestNodeThatIsNotOnTheRosterCannotTakePart(t *testing.T) {
	t.Parallel()
	leader := openLeader(t)
	if _, _, err := leader.CreateJoinToken(origin, time.Hour); err != nil {
		t.Fatal(err)
	}
	for _, removed := range []link.Identity{{ID: "node-2", Number: 1}, {ID: "node-1", Number: 0}} {
		if _, err := leader.attend(removed, attendance{Address: "127.0.0.1:1", CaughtUp: true}); err == nil {
			t.Errorf("%+v can take part", removed)
		}
	}
	if servers := leader.servers(); len(servers) != 1 {
		t.Errorf("Raft has the servers %+v", servers)
	}
}

// The real binary stops once its node is removed, so only this package can go on with
// the certificate, which is still good.
func TestRemovedNodeCannotSendRequests(t *testing.T) {
	t.Parallel()
	secrets := newSecrets(t, 1)
	leader := openReachable(t, t.TempDir(), "node-1", secrets)
	node := openJoined(t, leader, "node-2", secrets)
	change, err := json.Marshal(logEntry{Origin: origin, Time: time.Now(), Login: &login{}})
	if err != nil {
		t.Fatal(err)
	}
	send := func(path string, in any) error {
		_, err := post[committed](t.Context(), node.requester, leader.link.Address(), path, in)
		return err
	}
	if err := send(changePath, proposal{1, change}); err != nil {
		t.Fatalf("a node of the cluster cannot send a change: %v", err)
	}
	if err := leader.RemoveNode(t.Context(), origin, "node-2"); err != nil {
		t.Fatal(err)
	}
	before := leader.raft.LastIndex()
	if err := send(changePath, proposal{1, change}); !errors.Is(err, ErrRemoved) {
		t.Errorf("a change of the removed node gives %v, want %v", err, ErrRemoved)
	}
	if err := send(removePath, removalOf(leader, "node-1")); !errors.Is(err, ErrRemoved) {
		t.Errorf("a removal by the removed node gives %v, want %v", err, ErrRemoved)
	}
	if after := leader.raft.LastIndex(); after != before {
		t.Errorf("the log went from %d to %d", before, after)
	}
}

func TestNodeMakesNoChangeBeforeItIsReady(t *testing.T) {
	t.Parallel()
	node := open(t, t.TempDir(), 1)
	defer node.Close()
	if _, err := node.ChangeZones(origin, zones.Change{Operation: zones.DeleteZone, Zone: &zones.Zone{ID: "z"}}); !errors.Is(err, errLoading) {
		t.Errorf("a change gives %v, want %v", err, errLoading)
	}
}

func TestStateStopsAtASnapshotItCannotRead(t *testing.T) {
	t.Parallel()
	var logged bytes.Buffer
	state := newReplicatedState(events.NewStream(), slog.New(slog.NewTextHandler(&logged, nil)))
	for _, snapshot := range []string{`{"future":true}`, `{"zones":[{"zone":{"id":"z","name":""}}]}`} {
		if err := state.Restore(io.NopCloser(strings.NewReader(snapshot))); err == nil || state.unreadable() == nil {
			t.Errorf("after the snapshot %s, with the error %v, the state goes on", snapshot, err)
		}
		if err := state.Restore(io.NopCloser(strings.NewReader(`{"zones":[]}`))); err != nil || state.unreadable() != nil {
			t.Errorf("a good snapshot gives %v and %v", err, state.unreadable())
		}
	}
	if !strings.Contains(logged.String(), "the replicated state stopped") {
		t.Errorf("the log is %q", logged.String())
	}
}

func TestResultsAreKeptOnlyForThoseWhoWait(t *testing.T) {
	t.Parallel()
	state := newState()
	at := func(index uint64) { state.Apply(&raft.Log{Index: index, Data: []byte(`{"login":{}}`)}) }
	stopFirst := state.progress.follow()
	at(1)
	at(2)
	stopSecond := state.progress.follow()
	at(3)
	stopFirst()
	if _, ok := state.progress.result(3); !ok {
		t.Error("a result is gone that something waits for")
	}
	if _, ok := state.progress.result(2); ok {
		t.Error("a result is kept from before anything still waited")
	}
	stopSecond()
	at(4)
	for _, index := range []uint64{3, 4} {
		if _, ok := state.progress.result(index); ok {
			t.Errorf("the result of change %d is kept although nothing waits", index)
		}
	}
}
