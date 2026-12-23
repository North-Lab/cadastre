package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/zones"
)

func openTestStore(t *testing.T, dataDir string) *store {
	t.Helper()
	s, err := openStore(dataDir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func entries(term uint64, indexes ...uint64) []*raft.Log {
	var all []*raft.Log
	for _, index := range indexes {
		all = append(all, &raft.Log{Index: index, Term: term, Type: raft.LogCommand})
	}
	return all
}

func TestStorePromisesNothingWhileTheDiskIsFull(t *testing.T) {
	t.Parallel()
	s := openTestStore(t, t.TempDir())
	if err := s.StoreLogs(entries(1, 1, 2, 3)); err != nil {
		t.Fatal(err)
	}
	var free atomic.Uint64
	s.free = func(string) (uint64, error) { return free.Load(), nil }
	free.Store(minFree - 1)
	promises := map[string]func() error{
		"an entry":                func() error { return s.StoreLogs(entries(1, 4)) },
		"the term of a vote":      func() error { return s.SetUint64([]byte(voteTermKey), 2) },
		"the candidate of a vote": func() error { return s.Set([]byte(voteCandidateKey), []byte("node-2")) },
		"removing the end":        func() error { return s.DeleteRange(3, 3) },
	}
	for name, do := range promises {
		if err := do(); !errors.Is(err, errNoRoom) {
			t.Errorf("%s gives %v on a full disk", name, err)
		}
	}
	// These make room, or are needed to stay in the cluster.
	if err := s.DeleteRange(1, 1); err != nil {
		t.Errorf("removing the start gives %v", err)
	}
	if err := s.SetUint64([]byte(termKey), 2); err != nil {
		t.Errorf("a term gives %v", err)
	}
	if last, err := s.LastIndex(); last != 3 || err != nil {
		t.Errorf("the log ends at %d, %v, want 3", last, err)
	}
	free.Store(minFree)
	for name, do := range promises {
		if err := do(); err != nil {
			t.Errorf("%s gives %v with room again", name, err)
		}
	}
}

// Raft would go on as if the end of the log were still there.
func TestWhatReplacesTheEndOfTheLogIsAlwaysStored(t *testing.T) {
	t.Parallel()
	s := openTestStore(t, t.TempDir())
	free := uint64(minFree)
	s.free = func(string) (uint64, error) { return free, nil }
	if err := errors.Join(s.StoreLogs(entries(1, 1, 2, 3)), s.DeleteRange(2, 3)); err != nil {
		t.Fatal(err)
	}
	free--
	if err := s.StoreLogs(entries(2, 2)); err != nil {
		t.Errorf("what takes the place of the end gives %v", err)
	}
	if err := s.StoreLogs(entries(2, 3)); !errors.Is(err, errNoRoom) {
		t.Errorf("the entry after that gives %v", err)
	}
}

func TestDamagedSnapshotIsMadeUpForByTheLog(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	node := openReady(t, dataDir)
	change := func(node *Node, c zones.Change) {
		t.Helper()
		if _, err := node.ChangeZones(origin, c); err != nil {
			t.Fatal(err)
		}
	}
	change(node, zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}})
	for _, id := range []string{"1", "2"} {
		change(node, address(id, "n"+id+".home.example", "192.0.2.1"))
		if err := node.raft.Snapshot().Error(); err != nil {
			t.Fatal(err)
		}
	}
	want := node.state.current()
	if err := node.Close(); err != nil {
		t.Fatal(err)
	}
	taken, err := filepath.Glob(filepath.Join(dataDir, "snapshots", "*", "state.bin"))
	if err != nil || len(taken) != 2 {
		t.Fatalf("the snapshots are %q, %v", taken, err)
	}
	slices.Sort(taken)
	if err := os.WriteFile(taken[1], []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}

	var logged bytes.Buffer
	node, err = Open(Options{DataDir: dataDir, ID: "node-1", Secrets: newSecrets(t, 1), Events: events.NewStream(), Log: slog.New(slog.NewTextHandler(&logged, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := node.state.current(); !reflect.DeepEqual(got, want) {
		t.Errorf("the state is %+v, want %+v", got, want)
	}
	change(node, address("3", "n3.home.example", "192.0.2.1"))
	if err := node.raft.Snapshot().Error(); err != nil {
		t.Errorf("a new snapshot gives %v", err)
	}
	if err := node.Close(); err != nil {
		t.Fatal(err)
	}
	newest, older := filepath.Base(filepath.Dir(taken[1])), filepath.Base(filepath.Dir(taken[0]))
	if text := logged.String(); !strings.Contains(text, "starts from an older snapshot") || !strings.Contains(text, newest) || !strings.Contains(text, older) || strings.Contains(text, "the replicated state stopped") {
		t.Errorf("the log has %s", text)
	}
}

func TestSnapshotOfANewerVersionIsPassedOverForAnOlderOne(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	node := openReady(t, dataDir)
	if _, err := node.ChangeZones(origin, zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := node.raft.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	want := node.state.current()
	configuration := node.raft.GetConfiguration().Configuration()
	if err := node.Close(); err != nil {
		t.Fatal(err)
	}
	snapshots, err := raft.NewFileSnapshotStore(dataDir, snapshotsRetained, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	taken, err := snapshots.List()
	if err != nil || len(taken) != 1 {
		t.Fatalf("the snapshots are %+v, %v", taken, err)
	}
	_, transport := raft.NewInmemTransport("")
	newer, err := snapshots.Create(raft.SnapshotVersionMax, taken[0].Index, taken[0].Term+1, configuration, taken[0].ConfigurationIndex, transport)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(newer, `{"from_a_newer_version":{}}`); err != nil {
		t.Fatal(err)
	}
	if err := newer.Close(); err != nil {
		t.Fatal(err)
	}

	var logged bytes.Buffer
	node, err = Open(Options{DataDir: dataDir, ID: "node-1", Secrets: newSecrets(t, 1), Events: events.NewStream(), Log: slog.New(slog.NewTextHandler(&logged, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if got := node.state.current(); !reflect.DeepEqual(got, want) {
		t.Errorf("the state is %+v, want %+v", got, want)
	}
	if err := node.Close(); err != nil {
		t.Fatal(err)
	}
	if text := logged.String(); !strings.Contains(text, "starts from an older snapshot") || !strings.Contains(text, "from_a_newer_version") || strings.Contains(text, "the replicated state stopped") {
		t.Errorf("the log has %s", text)
	}
}

func TestStorePromisesNothingInATermThatIsNotOnDisk(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	s := openTestStore(t, dataDir)
	// Every write to a closed store fails, as on a disk without any room.
	if err := s.BoltStore.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUint64([]byte(termKey), 7); err != nil {
		t.Errorf("a term that cannot be saved gives %v, at which Raft would panic", err)
	}
	for name, do := range map[string]func() error{
		"an entry": func() error { return s.StoreLogs(entries(7, 1)) },
		"a vote":   func() error { return s.SetUint64([]byte(voteTermKey), 7) },
	} {
		if err := do(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}

	again := openTestStore(t, dataDir)
	s.BoltStore = again.BoltStore
	if err := s.SetUint64([]byte(voteTermKey), 7); err != nil {
		t.Fatal(err)
	}
	if term, err := again.GetUint64([]byte(termKey)); term != 7 || err != nil {
		t.Errorf("after a vote, the term on disk is %d, %v, want 7", term, err)
	}
}

// A state can only be restored once from the log: Raft hands the same changes to it
// again, and a snapshot from in between would be labelled with the wrong one.
func TestRestoredChangesAreAppliedOnce(t *testing.T) {
	t.Parallel()
	state := newState()
	entry := func(index uint64) *raft.Log {
		return &raft.Log{Index: index, Data: fmt.Appendf(nil, `{"login":{},"writer":{"kind":"api-token","name":"tool"},"route":"api","time":"2027-01-01T00:00:0%dZ"}`, index)}
	}
	for index := range uint64(3) {
		state.Apply(entry(index + 1))
	}
	state.restoredTo = 3
	want := state.current()
	for index := range uint64(3) {
		if _, err := state.Snapshot(); err == nil {
			t.Errorf("there is a snapshot although Raft is only at change %d", index)
		}
		state.Apply(entry(index + 1))
	}
	if got := state.current(); !reflect.DeepEqual(got, want) {
		t.Errorf("applying the changes again gives %+v, want %+v", got, want)
	}
	if _, err := state.Snapshot(); err != nil {
		t.Errorf("once Raft has come as far, a snapshot gives %v", err)
	}
	state.Apply(entry(4))
	if got := state.current(); reflect.DeepEqual(got, want) {
		t.Error("a new change was left out")
	}
}

// Raft's own way to restore the log hangs from 8192 changes on.
func TestLongLogIsRestored(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	node := openReady(t, dataDir)
	first := node.raft.LastIndex() + 1
	node.Close()
	s := openTestStore(t, dataDir)
	const changes, uncommitted = 10_000, 3
	var all []*raft.Log
	for i := range uint64(changes + uncommitted) {
		writer := "tool"
		if i >= changes {
			writer = "uncommitted"
		}
		all = append(all, &raft.Log{Index: first + i, Term: 2, Type: raft.LogCommand, Data: fmt.Appendf(nil, `{"login":{},"writer":{"kind":"api-token","name":%q},"route":"api","time":"2027-01-01T00:00:00Z"}`, writer)})
	}
	if err := errors.Join(s.StoreLogs(all), s.saveCommitted(func() uint64 { return first + changes - 1 }), s.Close()); err != nil {
		t.Fatal(err)
	}
	node = open(t, dataDir, 1)
	defer node.Close()
	hasUncommitted := func() bool {
		return slices.Contains(objectNames(node.state), "uncommitted")
	}
	// Nobody agreed on the changes after the recorded one, as far as the node knows.
	if applied, _ := node.state.progress.now(); applied != first+changes-1 || hasUncommitted() {
		t.Errorf("before there is a leader, the state is at change %d, want %d", applied, first+changes-1)
	}
	if servers := node.servers(); len(servers) != 1 {
		t.Errorf("Raft has the servers %+v", servers)
	}
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !hasUncommitted() {
		t.Error("once the node leads, the changes after the recorded one are missing")
	}
}

func TestStartThatWasKilledWhileItCreatedTheClusterCanBeRepeated(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	s := openTestStore(t, dataDir)
	// Raft writes this before the first entry.
	if err := errors.Join(s.SetUint64([]byte(termKey), 1), s.Close()); err != nil {
		t.Fatal(err)
	}
	node := openReady(t, dataDir)
	defer node.Close()
	if servers := node.servers(); len(servers) != 1 {
		t.Errorf("Raft has the servers %+v", servers)
	}
}

func TestOnlyANodeThatNoOtherHasBegunWithIsPassedOver(t *testing.T) {
	t.Parallel()
	node := openLeader(t)
	if _, _, err := node.CreateJoinToken(origin, time.Hour); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		io.WriteString(w, `{"index":5}`)
	}))
	defer other.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		panic(http.ErrAbortHandler)
	}))
	defer broken.Close()
	node.requester = newRequester(func(ctx context.Context, address string) (net.Conn, error) {
		if address == "127.0.0.1:1" {
			return nil, syscall.ECONNREFUSED
		}
		return new(net.Dialer).DialContext(ctx, "tcp", address)
	})
	ask := func(first string) error {
		node.rosterLock.Lock()
		node.roster.Addresses = []string{first, other.Listener.Addr().String()}
		node.rosterLock.Unlock()
		_, err := askLeader[committed](t.Context(), node, changePath, struct{}{})
		return err
	}
	if err := ask(broken.Listener.Addr().String()); !errors.Is(err, ErrUnavailable) || !errors.Is(err, errNoAnswer) || asked.Load() != 0 {
		t.Errorf("after a node took the request and gave no answer, the next one was asked %d times, with the error %v", asked.Load(), err)
	}
	if err := ask("127.0.0.1:1"); err != nil || asked.Load() != 1 {
		t.Errorf("after a node that cannot be reached, the next one was asked %d times, with the error %v", asked.Load(), err)
	}
}

func TestChangeOfANodeThatWasJustRemovedIsUnavailable(t *testing.T) {
	t.Parallel()
	leader := openLeader(t)
	node := openJoined(t, leader, "node-2", newSecrets(t, 1))
	node.requester = &http.Client{Transport: goneTransport{}}
	if _, err := node.ChangeZones(origin, zones.Change{Operation: zones.DeleteZone, Zone: &zones.Zone{ID: "z"}}); !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrRemoved) {
		t.Errorf("a change gives %v, want %v", err, ErrRemoved)
	}
}

// goneTransport answers as nodes do that have removed the one that asks.
type goneTransport struct{}

func (goneTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusGone, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"reason":"gone"}`))}, nil
}

func TestNodeThatIsOnlyInRaftCanBeRemoved(t *testing.T) {
	t.Parallel()
	leader := openLeader(t)
	if _, _, err := leader.CreateJoinToken(origin, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := leader.raft.AddNonvoter("ghost", "127.0.0.1:1", 0, applyTimeout).Error(); err != nil {
		t.Fatal(err)
	}
	if err := leader.RemoveNode(t.Context(), origin, "ghost"); err != nil {
		t.Errorf("removing it gives %v", err)
	}
	if servers := leader.servers(); len(servers) != 1 {
		t.Errorf("Raft has the servers %+v", servers)
	}
	if err := leader.RemoveNode(t.Context(), origin, "ghost"); err == nil {
		t.Error("it can be removed twice")
	}
}

// A real node takes its clock from the machine, so only this package can run nodes
// whose clocks differ.
func TestClocksThatDifferLoseNoChange(t *testing.T) {
	t.Parallel()
	secrets := newSecrets(t, 1)
	const day = 24 * time.Hour
	clock := func(ahead time.Duration) func() time.Time {
		return func() time.Time { return time.Now().Add(ahead) }
	}
	leader := openWithClock(t, t.TempDir(), "node-1", secrets, clock(0))
	all := []*Node{leader}
	for id, ahead := range map[string]time.Duration{"node-2": 10 * day, "node-3": -10 * day} {
		// The token is good for longer than the clocks differ.
		_, value, err := leader.CreateJoinToken(origin, 20*day)
		if err != nil {
			t.Fatal(err)
		}
		dataDir := t.TempDir()
		if err := Join(t.Context(), JoinOptions{DataDir: dataDir, ID: id, Secrets: secrets, Address: leader.link.Address(), Token: value}); err != nil {
			t.Fatal(err)
		}
		all = append(all, openWithClock(t, dataDir, id, secrets, clock(ahead)))
	}
	if _, err := leader.ChangeZones(origin, zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}}); err != nil {
		t.Fatal(err)
	}
	changed := 0
	changeThroughEach := func(nodes []*Node) {
		t.Helper()
		for range 3 {
			for _, node := range nodes {
				changed++
				// The first change can meet a node that has not heard of the zone.
				if _, err := node.ChangeZones(origin, address(fmt.Sprint(changed), fmt.Sprintf("n%d.home.example", changed), "192.0.2.1")); err != nil {
					t.Fatalf("change %d through %s: %v", changed, node.id, err)
				}
			}
		}
	}
	requireSame := func(nodes []*Node) {
		t.Helper()
		for _, node := range nodes[1:] {
			for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
				got, want := node.state.current(), nodes[0].state.current()
				if reflect.DeepEqual(got, want) {
					break
				}
				if time.Since(start) > 10*time.Second {
					t.Fatalf("%s has %+v\n%s has %+v", node.id, got, nodes[0].id, want)
				}
			}
		}
	}
	changeThroughEach(all)
	requireSame(all)

	// Whichever of the other two leads next is ten days off.
	leader.Close()
	rest := all[1:]
	changeThroughEach(rest)
	requireSame(rest)
	if got := rest[0].state.current().Zones; len(got) != 1 || len(got[0].RecordSets) != changed {
		t.Errorf("the zones are %+v, want one with %d record sets", got, changed)
	}
	entries, _, err := rest[0].AuditHistory(audit.Query{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if made := slices.DeleteFunc(entries, func(e audit.Entry) bool { return e.Action != string(zones.CreateRecordSet) }); len(made) != changed {
		t.Errorf("the audit history has %d of the %d changes", len(made), changed)
	}
}
