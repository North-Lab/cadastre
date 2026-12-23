package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/zones"
)

func openLeader(t *testing.T) *Node {
	t.Helper()
	secrets, err := sealed.NewBox(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return openReachable(t, t.TempDir(), "node-1", secrets)
}

func TestLeaderRefusesAnothersChangeThatItCannotRead(t *testing.T) {
	t.Parallel()
	leader := openLeader(t)
	before := leader.raft.LastIndex()
	for name, change := range map[string]string{
		"an unknown field":     `{"future":true}`,
		"an unknown operation": `{"zones":{"operation":"rename-zone","zone":{"id":"z"}}}`,
		"an unknown value":     `{"zones":{"operation":"create-record-set","record_set":{"id":"r","zone_id":"z","name":"a.home.example","type":"FUTURE","ttl":60,"values":["x"]}}}`,
		"no kind of change":    `{"time":"2027-01-01T00:00:00Z"}`,
	} {
		if _, err := leader.changeForAnother(json.RawMessage(change)); err == nil {
			t.Errorf("a change with %s was accepted", name)
		}
	}
	if after := leader.raft.LastIndex(); after != before || leader.state.unreadable() != nil {
		t.Errorf("the log went from %d to %d, and the state has the fault %v", before, after, leader.state.unreadable())
	}
}

func TestNodeThatIsNotOnTheListCannotTakePart(t *testing.T) {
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
	state := newReplicatedState(slog.New(slog.NewTextHandler(&logged, nil)))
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
	if len(state.progress.results) != 0 {
		t.Errorf("without anything waiting, the results are %+v", state.progress.results)
	}
}
