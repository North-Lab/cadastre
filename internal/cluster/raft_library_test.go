package cluster

import (
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

// These tests are about hashicorp/raft itself. The repairs in ADR 0019 rest on what they
// check, so an upgrade that breaks one must be noticed (model/README.md).

type countingState struct {
	mu      sync.Mutex
	applied int
}

func (c *countingState) Apply(*raft.Log) any {
	time.Sleep(time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.applied++
	return nil
}
func (c *countingState) Snapshot() (raft.FSMSnapshot, error) { return snapshot{}, nil }
func (c *countingState) Restore(from io.ReadCloser) error    { return from.Close() }
func (c *countingState) count() int                          { c.mu.Lock(); defer c.mu.Unlock(); return c.applied }

type plainRaft struct {
	*raft.Raft
	id    raft.ServerID
	state *countingState
	log   *raft.InmemStore
}

func startPlainRaft(t *testing.T, id raft.ServerID, relay *relay, others map[raft.ServerID]*raft.InmemTransport, first bool) plainRaft {
	t.Helper()
	config := raft.DefaultConfig()
	config.LocalID, config.LogOutput = id, io.Discard
	address, transport := raft.NewInmemTransport(raft.ServerAddress(id))
	for _, other := range others {
		other.Connect(address, transport)
		transport.Connect(other.LocalAddr(), other)
	}
	others[id] = transport
	node := plainRaft{id: id, state: &countingState{}, log: raft.NewInmemStore()}
	snapshots := raft.NewInmemSnapshotStore()
	if first {
		alone := raft.Configuration{Servers: []raft.Server{{ID: id, Address: address}}}
		if err := raft.BootstrapCluster(config, node.log, node.log, snapshots, transport, alone); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if node.Raft, err = raft.NewRaft(config, node.state, node.log, node.log, snapshots, relay.wrap(id)(transport)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Shutdown().Error() })
	return node
}

// startPlainCluster returns nodes that all vote, the leader first.
func startPlainCluster(t *testing.T, relay *relay, ids ...raft.ServerID) []plainRaft {
	t.Helper()
	others := map[raft.ServerID]*raft.InmemTransport{}
	all := []plainRaft{startPlainRaft(t, ids[0], relay, others, true)}
	eventually(t, "the first node leads", func() bool { return all[0].State() == raft.Leader })
	for _, id := range ids[1:] {
		all = append(all, startPlainRaft(t, id, relay, others, false))
		if err := all[0].AddVoter(id, raft.ServerAddress(id), 0, applyTimeout).Error(); err != nil {
			t.Fatal(err)
		}
	}
	return all
}

func serversOf(node plainRaft) []raft.Server { return node.GetConfiguration().Configuration().Servers }

func TestRaftWritesTheSameServersAgainForTheLeader(t *testing.T) {
	t.Parallel()
	leader := startPlainCluster(t, &relay{}, "a", "b")[0]
	before, term := serversOf(leader), leader.CurrentTerm()
	for range 20 {
		leader.Apply(nil, 0)
	}
	fence := leader.AddVoter("a", "a", 0, applyTimeout)
	if err := fence.Error(); err != nil {
		t.Fatal(err)
	}
	if got := leader.state.count(); got != 20 {
		t.Errorf("%d of 20 earlier changes are applied when the entry is done", got)
	}
	if got := serversOf(leader); !reflect.DeepEqual(got, before) {
		t.Errorf("the servers are %+v, want %+v", got, before)
	}
	var entry raft.Log
	if err := leader.log.GetLog(fence.Index(), &entry); err != nil || entry.Type != raft.LogConfiguration {
		t.Errorf("the entry with the index of the future is %+v, %v", entry, err)
	}
	if leader.State() != raft.Leader || leader.CurrentTerm() != term {
		t.Error("the node does not lead in the same term any more")
	}
}

func TestRaftComparesPrevIndexWithTheLatestServers(t *testing.T) {
	t.Parallel()
	leader := startPlainCluster(t, &relay{}, "a", "b", "d")[0]
	index := func(future raft.IndexFuture) uint64 {
		t.Helper()
		if err := future.Error(); err != nil {
			t.Fatal(err)
		}
		return future.Index()
	}
	first := index(leader.AddVoter("a", "a", 0, applyTimeout))
	if err := leader.Apply(nil, applyTimeout).Error(); err != nil {
		t.Fatal(err)
	}
	second := index(leader.AddVoter("a", "a", first, applyTimeout))
	for name, change := range map[string]raft.IndexFuture{
		"AddVoter":     leader.AddVoter("c", "c", first, applyTimeout),
		"AddNonvoter":  leader.AddNonvoter("c", "c", first, applyTimeout),
		"RemoveServer": leader.RemoveServer("d", first, applyTimeout),
	} {
		if err := change.Error(); err == nil || !strings.HasPrefix(err.Error(), serversChanged) {
			t.Errorf("%s with an old prevIndex gives %v, want an error that begins with %q", name, err, serversChanged)
		}
	}
	if got := serversOf(leader); len(got) != 3 {
		t.Errorf("the servers are %+v, want three", got)
	}
	third := index(leader.AddNonvoter("d", "elsewhere", second, applyTimeout))
	if got := serversOf(leader)[2]; got.Suffrage != raft.Voter || got.Address != "elsewhere" {
		t.Errorf("AddNonvoter makes a voter %+v, want one with the new address", got)
	}
	index(leader.RemoveServer("d", third, applyTimeout))
}

// The guard takes only the latest list in the log for one that may not be committed.
func TestRaftHasOneOpenChangeOfTheServersThatCountsAtOnce(t *testing.T) {
	t.Parallel()
	var wires relay
	leader := startPlainCluster(t, &wires, "a", "b")[0]
	open := make(chan struct{})
	wires.use(func(_, _ raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error {
		if len(request.Entries) > 0 {
			<-open
		}
		return deliver()
	})
	first := leader.AddNonvoter("c", "c", 0, applyTimeout)
	eventually(t, "the change counts before it is committed", func() bool { return len(serversOf(leader)) == 3 })
	if err := leader.AddNonvoter("d", "d", 0, 100*time.Millisecond).Error(); err != raft.ErrEnqueueTimeout {
		t.Errorf("a second change gives %v, want %v", err, raft.ErrEnqueueTimeout)
	}
	close(open)
	if err := first.Error(); err != nil {
		t.Fatal(err)
	}
	if err := leader.AddNonvoter("d", "d", 0, applyTimeout).Error(); err != nil {
		t.Errorf("once the first is committed, the second gives %v", err)
	}
}

func TestRaftSendsARemovalAlsoToTheRemovedNode(t *testing.T) {
	t.Parallel()
	var wires relay
	all := startPlainCluster(t, &wires, "a", "b", "c")
	leader := all[0]
	eventually(t, "c has all of the log", func() bool { return all[2].LastIndex() == leader.LastIndex() })
	sent := make(chan struct{})
	var once sync.Once
	wires.use(func(_, to raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error {
		if to == "c" && leavesOut(request, "c") {
			once.Do(func() { close(sent) })
		}
		return deliver()
	})
	if err := leader.RemoveServer("c", 0, applyTimeout).Error(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sent:
	case <-time.After(applyTimeout):
		t.Error("the removed node is not sent the entry, so the guard has nothing to do there any more")
	}
}

// failingLog cannot store entries, as on a full disk.
type failingLog struct{ *raft.InmemStore }

func (failingLog) StoreLogs([]*raft.Log) error { return errNoRoom }

func TestRaftTellsANodeThatCannotStoreFromOneThatIsBehind(t *testing.T) {
	t.Parallel()
	config := raft.DefaultConfig()
	config.LocalID, config.LogOutput = "b", io.Discard
	address, transport := raft.NewInmemTransport("b")
	stable := raft.NewInmemStore()
	node, err := raft.NewRaft(config, &countingState{}, failingLog{stable}, stable, raft.NewInmemSnapshotStore(), transport)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Shutdown().Error() })
	_, leader := raft.NewInmemTransport("a")
	leader.Connect(address, transport)
	header := raft.RPCHeader{ProtocolVersion: raft.ProtocolVersionMax, ID: []byte("a"), Addr: []byte("a")}
	for name, test := range map[string]struct {
		before uint64
		behind bool
	}{"cannot store": {0, false}, "is behind": {5, true}} {
		var response raft.AppendEntriesResponse
		request := &raft.AppendEntriesRequest{RPCHeader: header, Term: 1, PrevLogEntry: test.before, PrevLogTerm: min(test.before, 1), Entries: []*raft.Log{{Index: test.before + 1, Term: 1}}}
		if err := leader.AppendEntries("b", address, request, &response); err != nil {
			t.Fatal(err)
		}
		if response.Success || response.NoRetryBackoff != test.behind {
			t.Errorf("a node that %s answers %+v", name, response)
		}
	}
}

func TestRaftUndoesAChangeOfTheServersThatIsReplaced(t *testing.T) {
	t.Parallel()
	config := raft.DefaultConfig()
	config.LocalID, config.LogOutput = "b", io.Discard
	// It must not stand for election while the test speaks for the leaders.
	config.HeartbeatTimeout, config.ElectionTimeout = time.Minute, time.Minute
	address, transport := raft.NewInmemTransport("b")
	log := raft.NewInmemStore()
	node, err := raft.NewRaft(config, &countingState{}, log, log, raft.NewInmemSnapshotStore(), transport)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Shutdown().Error() })
	_, leader := raft.NewInmemTransport("a")
	leader.Connect(address, transport)
	send := func(term, before, committed uint64, entry *raft.Log) {
		t.Helper()
		entry.Index, entry.Term = before+1, term
		request := &raft.AppendEntriesRequest{
			RPCHeader: raft.RPCHeader{ProtocolVersion: raft.ProtocolVersionMax, ID: []byte("a"), Addr: []byte("a")},
			Term:      term, PrevLogEntry: before, PrevLogTerm: min(before, 1), LeaderCommitIndex: committed, Entries: []*raft.Log{entry},
		}
		var response raft.AppendEntriesResponse
		if err := leader.AppendEntries("b", address, request, &response); err != nil || !response.Success {
			t.Fatalf("the node answers %+v, %v", response, err)
		}
	}
	list := func(ids ...raft.ServerID) *raft.Log {
		return &raft.Log{Type: raft.LogConfiguration, Data: raft.EncodeConfiguration(raft.Configuration{Servers: voters(ids...)})}
	}
	servers := func() []raft.Server { return node.GetConfiguration().Configuration().Servers }
	send(1, 0, 1, list("a", "b"))
	send(1, 1, 1, list("a", "b", "c"))
	if got := servers(); !reflect.DeepEqual(got, voters("a", "b", "c")) {
		t.Errorf("with the change in its log, the node has %+v", got)
	}
	send(2, 1, 1, &raft.Log{Type: raft.LogNoop})
	if got := servers(); !reflect.DeepEqual(got, voters("a", "b")) {
		t.Errorf("after another leader replaced the change, the node has %+v", got)
	}
}

func TestRaftLetsANewLeaderChangeTheServersOnlyAfterAnEntryOfItsOwn(t *testing.T) {
	t.Parallel()
	var wires relay
	all := startPlainCluster(t, &wires, "a", "b")
	a, b := all[0], all[1]
	eventually(t, "b knows that everything is committed", func() bool { return b.CommitIndex() == a.LastIndex() })
	open := make(chan struct{})
	release := sync.OnceFunc(func() { close(open) })
	defer release()
	wires.use(func(from, _ raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error {
		if from == b.id && len(request.Entries) > 0 {
			<-open
		}
		return deliver()
	})
	a.LeadershipTransferToServer(b.id, "b")
	eventually(t, "b leads", func() bool { return b.State() == raft.Leader })
	refused := make(chan error, 1)
	go func() { refused <- b.AddNonvoter("c", "c", 0, 200*time.Millisecond).Error() }()
	select {
	case err := <-refused:
		if err != raft.ErrEnqueueTimeout {
			t.Errorf("before anything of its term is committed, a change gives %v, want %v", err, raft.ErrEnqueueTimeout)
		}
	case <-time.After(applyTimeout):
		t.Error("the leader takes a change before anything of its term is committed")
	}
	release()
	if err := b.AddNonvoter("c", "c", 0, applyTimeout).Error(); err != nil {
		t.Errorf("after that, a change gives %v", err)
	}
}
