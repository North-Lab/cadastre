package cluster

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/problem"
)

// These tests force the orders of steps that TLC finds in model/Nodes.tla when a repair is
// missing. Each names its configuration.

// relay is between Raft and the link of each node in a test. send decides about each
// request with entries or a heartbeat, and calls deliver to let it go on.
type relay struct {
	mu   sync.Mutex
	send func(from, to raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error
}

var errCut = errors.New("cut by the test")

func (r *relay) use(send func(from, to raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.send = send
}

func (r *relay) wrap(from raft.ServerID) func(raftTransport) raftTransport {
	return func(inner raftTransport) raftTransport { return relayed{inner, from, r} }
}

type relayed struct {
	raftTransport
	from  raft.ServerID
	relay *relay
}

func (r relayed) AppendEntries(id raft.ServerID, address raft.ServerAddress, request *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse) error {
	r.relay.mu.Lock()
	send := r.relay.send
	r.relay.mu.Unlock()
	deliver := func() error { return r.raftTransport.AppendEntries(id, address, request, response) }
	if send == nil {
		return deliver()
	}
	return send(r.from, id, request, deliver)
}

// AppendEntriesPipeline leaves AppendEntries as the only way for entries.
func (relayed) AppendEntriesPipeline(raft.ServerID, raft.ServerAddress) (raft.AppendPipeline, error) {
	return nil, raft.ErrPipelineReplicationNotSupported
}

// serversIn returns the last list of servers in the request, or nil.
func serversIn(request *raft.AppendEntriesRequest) (servers []raft.Server) {
	for _, entry := range request.Entries {
		if isServers(entry) {
			servers = raft.DecodeConfiguration(entry.Data).Servers
		}
	}
	return servers
}

func givesVote(request *raft.AppendEntriesRequest, id raft.ServerID) bool {
	return hasVote(serversIn(request), id)
}

func leavesOut(request *raft.AppendEntriesRequest, id raft.ServerID) bool {
	servers := serversIn(request)
	return servers != nil && !hasServer(servers, id)
}

// lastWord makes it certain that a leader tries to send a node its own removal. Raft
// (1.8.0) tries that once, and not at all if the node answers another request after the
// removal was written (CHECK_MORE in replicateTo). So all others with a place in the log
// fail from begin on.
type lastWord struct {
	leader, removed raft.ServerID

	begun  atomic.Bool
	failed chan struct{}
	fail   sync.Once
	// tried closes after the leader has tried it.
	tried chan struct{}
	try   sync.Once
}

func newLastWord(leader, removed raft.ServerID) *lastWord {
	return &lastWord{leader: leader, removed: removed, failed: make(chan struct{}), tried: make(chan struct{})}
}

// begin is for just before the removal. A request that fails shows that the one before it
// has its answer, because Raft sends them one after the other.
func (w *lastWord) begin(t *testing.T) {
	w.begun.Store(true)
	select {
	case <-w.failed:
	case <-time.After(15 * time.Second):
		t.Errorf("%s sends %s nothing before the removal", w.leader, w.removed)
	}
}

func (w *lastWord) send(from, to raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error {
	isHeartbeat := request.PrevLogEntry == 0 && len(request.Entries) == 0
	switch {
	case from != w.leader || to != w.removed || isHeartbeat:
	case leavesOut(request, w.removed):
		defer w.try.Do(func() { close(w.tried) })
	case w.begun.Load():
		w.fail.Do(func() { close(w.failed) })
		return errCut
	}
	return deliver()
}

func openRelayed(t *testing.T, dataDir, id string, relay *relay) *Node {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	node, err := Open(Options{
		DataDir: dataDir, ID: id, Secrets: newSecrets(t, 1), Events: events.NewStream(), Log: slog.New(slog.DiscardHandler),
		Listener: listener, wrapTransport: relay.wrap(raft.ServerID(id)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	return node
}

// join uses a token and does not start the node.
func join(t *testing.T, through *Node, id string) (dataDir string, node link.Identity) {
	t.Helper()
	_, value, err := through.CreateJoinToken(origin, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dataDir = t.TempDir()
	if err := Join(t.Context(), JoinOptions{DataDir: dataDir, ID: id, Secrets: newSecrets(t, 1), Address: through.link.Address(), Token: value}); err != nil {
		t.Fatal(err)
	}
	return dataDir, identityOf(t, through, id)
}

func identityOf(t *testing.T, node *Node, id string) link.Identity {
	t.Helper()
	found, ok := node.state.nodes.Roster().Named(id)
	if !ok {
		t.Fatalf("%s does not have %s on its roster", node.id, id)
	}
	return link.Identity{ID: id, Number: found.Number}
}

func removalOf(node *Node, id string) removal {
	found, _ := node.state.nodes.Roster().Named(id)
	return removal{Origin: origin, NodeID: id, Number: found.Number}
}

// openCluster returns nodes that all vote, the leader first.
func openCluster(t *testing.T, relay *relay, ids ...string) []*Node {
	t.Helper()
	all := []*Node{openRelayed(t, t.TempDir(), ids[0], relay)}
	for _, id := range ids[1:] {
		dataDir, _ := join(t, all[0], id)
		all = append(all, openRelayed(t, dataDir, id, relay))
	}
	return all
}

func eventually(t *testing.T, what string, happens func() bool) {
	t.Helper()
	for start := time.Now(); !happens(); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 15*time.Second {
			t.Fatalf("this does not happen: %s", what)
		}
	}
}

// makeLead returns once the other node leads and knows everything that is committed.
func makeLead(t *testing.T, from, to *Node) {
	t.Helper()
	eventually(t, string(to.id)+" leads", func() bool {
		if from.raft.State() == raft.Leader {
			from.raft.LeadershipTransferToServer(to.id, raft.ServerAddress(to.link.Address())).Error()
		}
		return to.raft.State() == raft.Leader && to.raft.Barrier(applyTimeout).Error() == nil
	})
}

// waitFor fails at once if the removal ends before the test has seen what it waits for.
func waitFor(t *testing.T, what string, happened <-chan struct{}, removed <-chan error) {
	t.Helper()
	select {
	case <-happened:
	case err := <-removed:
		t.Fatalf("the removal ends with %v before this happens: %s", err, what)
	case <-time.After(15 * time.Second):
		t.Fatalf("this does not happen: %s", what)
	}
}

func startRemoval(t *testing.T, through *Node, id raft.ServerID) <-chan error {
	removed := make(chan error, 1)
	go func() { removed <- through.RemoveNode(t.Context(), origin, string(id)) }()
	return removed
}

func requireALeader(t *testing.T, among ...*Node) {
	t.Helper()
	eventually(t, "one of the nodes leads and can make changes", func() bool {
		return slices.ContainsFunc(among, func(n *Node) bool {
			return n.raft.State() == raft.Leader && n.raft.Barrier(applyTimeout).Error() == nil
		})
	})
}

func requireRaftHasOnlyTheRoster(t *testing.T, node *Node) {
	t.Helper()
	roster := node.state.nodes.Roster()
	for _, server := range node.servers() {
		if _, ok := roster.Named(string(server.ID)); !ok {
			t.Errorf("Raft has %+v, which is not on the roster %+v", server, roster.Nodes)
		}
	}
}

// onceAt runs do the first time that the node comes to the step.
func onceAt(node *Node, at step, do func()) {
	var done bool
	node.between = func(s step) {
		if s == at && !done {
			done = true
			do()
		}
	}
}

func isConflict(err error) bool {
	var refusal *problem.Problem
	return errors.As(err, &refusal) && refusal.Kind == problem.Conflict
}

// Nodes-broken-attend.
func TestNodeThatIsRemovedWhileItAttendsStaysOutOfRaft(t *testing.T) {
	t.Parallel()
	for name, asked := range map[string]attendance{
		"without a vote": {Address: "127.0.0.1:1", Reads: nodes.Reads{Format: 1, Count: 2}},
		"with a vote":    {Address: "127.0.0.1:1", CaughtUp: true, Reads: nodes.Reads{Format: 1, Count: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			all := openCluster(t, &relay{}, "node-1", "node-2")
			a, b := all[0], all[1]
			_, c := join(t, a, "node-3")
			onceAt(a, beforeAdding, func() {
				makeLead(t, a, b)
				if err := b.RemoveNode(t.Context(), origin, "node-3"); err != nil {
					t.Fatal(err)
				}
				makeLead(t, b, a)
			})
			if _, err := a.attend(c, asked); !errors.Is(err, errNotLeader) {
				t.Errorf("attending gives %v, want that it is to be asked for again", err)
			}
			requireRaftHasOnlyTheRoster(t, a)
			if _, err := a.attend(c, asked); !errors.Is(err, ErrRemoved) {
				t.Errorf("attending again gives %v, want %v", err, ErrRemoved)
			}
		})
	}
}

// Nodes-broken-voter.
func TestNodeThatVotesAgainDuringItsRemovalIsRemovedFromRaftToo(t *testing.T) {
	t.Parallel()
	all := openCluster(t, &relay{}, "node-1", "node-2", "node-3")
	a, b, c := all[0], all[1], identityOf(t, all[0], "node-3")
	onceAt(a, beforeStriking, func() {
		makeLead(t, a, b)
		if _, err := b.attend(c, attendance{Address: all[2].link.Address(), CaughtUp: true, Reads: nodes.Reads{Format: 1, Count: 2}}); err != nil {
			t.Fatal(err)
		}
		makeLead(t, b, a)
	})
	if err := a.RemoveNode(t.Context(), origin, "node-3"); err != nil {
		t.Errorf("the removal gives %v", err)
	}
	requireRaftHasOnlyTheRoster(t, a)
	if a.hasServer("node-3") {
		t.Error("Raft still has the removed node")
	}
}

// Nodes-broken-quorum. Two of the three others run before the removal, and one of two after
// that of another leader.
func TestRemovalAfterThatOfAnotherLeaderLeavesAQuorum(t *testing.T) {
	t.Parallel()
	all := openCluster(t, &relay{}, "node-1", "node-2", "node-3", "node-4")
	a, b := all[0], all[1]
	if err := all[3].Close(); err != nil {
		t.Fatal(err)
	}
	onceAt(a, beforeDropping, func() {
		makeLead(t, a, b)
		if err := b.RemoveNode(t.Context(), origin, "node-3"); err != nil {
			t.Fatal(err)
		}
		makeLead(t, b, a)
	})
	if err := a.RemoveNode(t.Context(), origin, "node-2"); !isConflict(err) {
		t.Errorf("the removal gives %v, want a conflict", err)
	}
	requireALeader(t, a, b)
}

// Nodes-broken-strike. This also needs the number that RemoveNode keeps while it asks again.
func TestOldRemovalLeavesTheNodeThatJoinedAgain(t *testing.T) {
	t.Parallel()
	all := openCluster(t, &relay{}, "node-1", "node-2")
	a, b := all[0], all[1]
	join(t, a, "node-3")
	var again link.Identity
	onceAt(a, beforeStriking, func() {
		makeLead(t, a, b)
		if err := b.RemoveNode(t.Context(), origin, "node-3"); err != nil {
			t.Fatal(err)
		}
		_, again = join(t, b, "node-3")
		makeLead(t, b, a)
	})
	if err := a.RemoveNode(t.Context(), origin, "node-3"); !isConflict(err) {
		t.Errorf("the removal gives %v, want a conflict", err)
	}
	if got := identityOf(t, a, "node-3"); got != again {
		t.Errorf("the roster has %+v, want %+v", got, again)
	}
	if err := a.RemoveNode(t.Context(), origin, "node-3"); err != nil {
		t.Errorf("asking again gives %v", err)
	}
}

// Nodes-broken-last-word.
func TestRemovedNodeIsNotTheOnlyOneToKnow(t *testing.T) {
	t.Parallel()
	var wires relay
	all := openCluster(t, &wires, "node-1", "node-2", "node-3", "node-4")
	a, d := all[0], all[3].id
	lost, last := make(chan struct{}), newLastWord(a.id, d)
	wires.use(func(from, to raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error {
		if from == a.id && to != d && leavesOut(request, d) {
			<-lost
			return errCut
		}
		return last.send(from, to, request, deliver)
	})
	onceAt(a, beforeDropping, func() { last.begin(t) })
	lose := sync.OnceFunc(func() { close(lost) })
	defer lose()
	removed := startRemoval(t, a, d)
	waitFor(t, "node-1 tries to send node-4 its removal", last.tried, removed)
	lose()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	requireALeader(t, all[1:]...)
}

// Nodes-large-broken-behind. No node is lost.
func TestRemovedLeaderIsNotTheOnlyOneToKnowWhileAnotherIsBehind(t *testing.T) {
	t.Parallel()
	var wires relay
	all := openCluster(t, &wires, "node-1", "node-2")
	a, b := all[0], all[1]
	dataDir, _ := join(t, a, "node-3")
	const c raft.ServerID = "node-3"
	var behind bool
	var mu sync.Mutex
	// node-2 is out of reach from when node-3 gets its vote, so it does not hear of that.
	wires.use(func(from, to raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error {
		mu.Lock()
		behind = behind || givesVote(request, c)
		cut := behind && to == b.id
		mu.Unlock()
		if cut {
			return errCut
		}
		return deliver()
	})
	third := openRelayed(t, dataDir, string(c), &wires)
	makeLead(t, a, third)

	last := newLastWord(c, a.id)
	wires.use(func(from, to raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error {
		if to == b.id {
			return errCut
		}
		return last.send(from, to, request, deliver)
	})
	onceAt(third, beforeDropping, func() { last.begin(t) })
	removed := startRemoval(t, third, a.id)
	waitFor(t, "node-3 tries to send node-1 its removal", last.tried, removed)
	eventually(t, "node-3 stops leading", func() bool { return third.raft.State() != raft.Leader })
	wires.use(nil)
	requireALeader(t, a, b, third)
}

// Nodes-broken-vote.
func TestNodeThatGetsAVoteIsNotTheOnlyOneToKnow(t *testing.T) {
	t.Parallel()
	var wires relay
	all := openCluster(t, &wires, "node-1", "node-2")
	a, b := all[0], all[1]
	dataDir, _ := join(t, a, "node-3")
	const c raft.ServerID = "node-3"
	heldBack, lost := make(chan struct{}), make(chan struct{})
	var once sync.Once
	wires.use(func(from, to raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error {
		if from != a.id || !givesVote(request, c) {
			return deliver()
		}
		if to == b.id {
			select {
			case <-heldBack:
			case <-lost:
				return errCut
			}
		}
		err := deliver()
		if to == c && errors.Is(err, errHeldBack) {
			once.Do(func() { close(heldBack) })
		}
		return err
	})
	third := openRelayed(t, dataDir, string(c), &wires)
	close(lost)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	requireALeader(t, b, third)
}

// The dead node is the first of those that Raft can pick, and had all of the log.
func TestLeaderThatIsRemovedHandsOverToANodeThatRuns(t *testing.T) {
	t.Parallel()
	all := openCluster(t, &relay{}, "node-1", "node-2", "node-3", "node-4")
	a := all[0]
	eventually(t, "node-2 has all of the log", func() bool { return all[1].raft.LastIndex() == a.raft.LastIndex() })
	if err := all[1].Close(); err != nil {
		t.Fatal(err)
	}
	// RemoveNode writes something of its own first, and then asks again elsewhere.
	if _, err := a.removeAsLeader(t.Context(), removalOf(a, "node-1")); !errors.Is(err, errNotLeader) {
		t.Errorf("the leader answers %v, want that another one leads", err)
	}
	requireALeader(t, all[2:]...)
	if err := a.RemoveNode(t.Context(), origin, "node-1"); err != nil {
		t.Errorf("the removal gives %v", err)
	}
}

// node-2 still has the number from before node-3 joined again.
func TestNodeThatIsBehindRemovesTheNodeThatHasTheIDNow(t *testing.T) {
	t.Parallel()
	var wires relay
	all := openCluster(t, &wires, "node-1", "node-2", "node-4")
	a, b := all[0], all[1]
	join(t, a, "node-3")
	eventually(t, "node-2 hears of node-3", func() bool { return removalOf(b, "node-3").Number != 0 })
	open := make(chan struct{})
	var once sync.Once
	wires.use(func(from, to raft.ServerID, request *raft.AppendEntriesRequest, deliver func() error) error {
		if to == b.id && len(request.Entries) > 0 {
			<-open
		}
		return deliver()
	})
	defer once.Do(func() { close(open) })
	if err := a.RemoveNode(t.Context(), origin, "node-3"); err != nil {
		t.Fatal(err)
	}
	join(t, a, "node-3")
	if behind, now := removalOf(b, "node-3").Number, removalOf(a, "node-3").Number; behind == now {
		t.Fatal("node-2 is not behind")
	}
	onceAt(b, beforeHearing, func() { once.Do(func() { close(open) }) })
	if err := b.RemoveNode(t.Context(), origin, "node-3"); err != nil {
		t.Errorf("the removal gives %v", err)
	}
}

// Its removal was interrupted after Raft let go of it, and it is the one that is asked to go on.
func TestNodeThatAsksHowFarTheLogIsStaysOutOfRaft(t *testing.T) {
	t.Parallel()
	all := openCluster(t, &relay{}, "node-1", "node-2", "node-3")
	a, c := all[0], all[2]
	if err := a.raft.RemoveServer(c.id, 0, applyTimeout).Error(); err != nil {
		t.Fatal(err)
	}
	found, err := askLeader[committed](t.Context(), c, committedPath, struct{}{})
	if err != nil || found.Index == 0 {
		t.Errorf("the leader answers %+v, %v", found, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := c.hearOfAll(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a node that Raft sends nothing hears of everything: %v", err)
	}
	if a.hasServer(string(c.id)) {
		t.Error("Raft has the node again")
	}
}
