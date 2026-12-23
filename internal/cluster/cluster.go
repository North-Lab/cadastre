// Package cluster runs this node's part of the cluster: Raft, and its state on
// disk.
package cluster

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/formats"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/virtualips"
	"github.com/North-Lab/cadastre/internal/zones"
)

const (
	lockTimeout       = time.Second
	snapshotsRetained = 2
	applyTimeout      = 10 * time.Second
	clockTolerance    = time.Minute
	transportTimeout  = 10 * time.Second
	loadTimeout       = time.Minute
	forwardTimeout    = 15 * time.Second
	// dialTimeout leaves time to ask another node when one does not answer at all.
	dialTimeout = 3 * time.Second
)

var (
	// ErrOtherNode means that the data directory belongs to another node ID.
	ErrOtherNode = errors.New("the data directory belongs to another node")
	// ErrUnavailable means that the cluster cannot take the request now.
	ErrUnavailable = errors.New("the cluster is unavailable")

	// ErrNoAddress means that a node of a larger cluster has no address for the others.
	ErrNoAddress = errors.New("required, because the node belongs to a cluster with others")

	// ErrNoCluster means that the data directory is empty and must not become a new cluster.
	ErrNoCluster = errors.New("the data directory belongs to no cluster yet")

	errLoading = fmt.Errorf("%w: the node is still loading its state", ErrUnavailable)
)

type Node struct {
	id    raft.ServerID
	raft  *raft.Raft
	store *store
	state *replicatedState
	// secrets encrypts and decrypts the secrets in the state.
	secrets *sealed.Box
	log     *slog.Logger
	now     func() time.Time
	ready   atomic.Bool
	// leaderlessSince is nil while there is a leader.
	leaderlessSince atomic.Pointer[time.Time]
	saveFailed      atomic.Bool
	// stalled counts the entries of this leader that too few nodes took in time, and
	// that Raft still tries to commit.
	stalled atomic.Int32

	// link is nil for a node that others cannot reach.
	link      *link.Link
	requester *http.Client
	server    *http.Server

	// running ends when the node closes, and background is what runs beside Raft until then.
	running    context.Context
	stop       context.CancelFunc
	background sync.WaitGroup

	rosterLock sync.Mutex
	// roster is nil while the cluster has no certificate authority.
	roster      *savedRoster
	removed     chan struct{}
	removedOnce sync.Once
	refused     chan error
	// taking is held while the leader takes a node in or out.
	taking sync.Mutex

	// version is what this node says about itself.
	version atomic.Pointer[nodes.Reads]
	// caughtUp is set once the node has every change from before its start, and the cluster
	// has heard its version. ready can come earlier, without a quorum.
	caughtUp atomic.Bool
	// stuck is whether this node leads with a full disk, and no other can take over.
	stuck    atomic.Bool
	starting formatStart
	// settle, poll and retry are formats.Settle, formats.Poll and snapshotRetry except in tests.
	settle, poll, retry time.Duration

	// wrapTransport and between are nil except in tests. between is called where another
	// leader can come between two steps of taking a node in or out.
	wrapTransport func(raftTransport) raftTransport
	between       func(step)
}

type Status struct {
	NodeID string
	// LeaderID is empty while the cluster has no leader.
	LeaderID string
	// HasQuorum is false while the node reaches no leader, or leads too few others that
	// take changes.
	HasQuorum bool
	NodeIDs   []string
	Format    FormatStatus
}

type Options struct {
	DataDir string
	ID      string
	Secrets *sealed.Box
	Events  *events.Stream
	Log     *slog.Logger
	// Listener is where other nodes reach this one. The node closes it. Without
	// one, the node can only be a cluster of one.
	Listener net.Listener
	// NoNewCluster makes Open return ErrNoCluster for an empty data directory.
	NoNewCluster bool
	// Now is the node's clock. Without one it is time.Now.
	Now func() time.Time
	// Version is what the other nodes show for this one.
	Version string

	// newest, settle and poll replace those of the package formats unless they are 0, and
	// retry replaces snapshotRetry.
	newest              int
	settle, poll, retry time.Duration
	// free replaces how the free space of the disk is found out, unless it is nil.
	free          func(dir string) (uint64, error)
	wrapTransport func(raftTransport) raftTransport
}

// Open starts the node on its data directory. An empty directory becomes a new
// cluster of one. Each audit entry that a change makes while the node runs goes
// to the event stream.
func Open(options Options) (node *Node, err error) {
	n := &Node{
		id: raft.ServerID(options.ID), secrets: options.Secrets, log: options.Log,
		state: newReplicatedState(options.Events, options.Log), removed: make(chan struct{}), refused: make(chan error, 1), now: options.Now,
		wrapTransport: options.wrapTransport,
		starting:      formatStart{copies: make(chan stateBefore, 1)},
		settle:        cmp.Or(options.settle, formats.Settle), poll: cmp.Or(options.poll, formats.Poll), retry: cmp.Or(options.retry, snapshotRetry),
	}
	n.state.newest = cmp.Or(options.newest, formats.Newest)
	if n.now == nil {
		n.now = time.Now
	}
	n.running, n.stop = context.WithCancel(context.Background())
	defer func() {
		if err != nil {
			err = errors.Join(err, n.Close())
		}
	}()
	if options.Listener != nil {
		n.link = link.New(options.Listener, options.Log, n.now)
	}
	if n.store, err = openStore(options.DataDir, options.Log); err != nil {
		return nil, err
	}
	if options.free != nil {
		n.store.free = options.free
	}
	if err := n.useFormats(options.Version); err != nil {
		return nil, err
	}
	if n.roster, err = readRoster(n.store); err != nil {
		return nil, err
	}
	if err := n.useRoster(); err != nil {
		return nil, err
	}
	if err := n.checkRoster(options.DataDir); err != nil {
		return nil, err
	}
	n.state.nodesChanged = n.nodesChanged
	if n.state.events.before, err = n.publishedBefore(); err != nil {
		return nil, err
	}
	if err := n.startRaft(options.DataDir, options.NoNewCluster); err != nil {
		return nil, err
	}
	if n.link != nil {
		n.startRequests()
	}
	n.background.Go(func() { n.followLeader(n.running) })
	n.background.Go(func() { n.followCommitted(n.running) })
	n.background.Go(func() { n.followRoom(n.running) })
	return n, nil
}

func (n *Node) startRaft(dataDir string, noNewCluster bool) error {
	config := raft.DefaultConfig()
	config.LocalID = n.id
	config.Logger = raftLogger(n.log)
	// restoreState does it.
	config.NoSnapshotRestoreOnStart = true

	snapshots, err := raft.NewFileSnapshotStoreWithLogger(dataDir, snapshotsRetained, config.Logger)
	if err != nil {
		return err
	}
	address, transport := n.transport(config.Logger, snapshots)
	// Once Raft runs, it can replace the roster at any time.
	hasRoster := n.roster != nil
	if !hasRoster {
		if err := n.store.forgetUnfinishedStart(snapshots); err != nil {
			return err
		}
	}
	exists, err := raft.HasExistingState(n.store, n.store, snapshots)
	if err != nil {
		return err
	}
	// A node that has just joined waits for the leader to send it everything.
	if !exists && !hasRoster {
		if noNewCluster {
			return ErrNoCluster
		}
		alone := raft.Configuration{Servers: []raft.Server{{ID: n.id, Address: address}}}
		create := func() error {
			return raft.BootstrapCluster(config, n.store, n.store, snapshots, transport, alone)
		}
		if n.state.newest > nodes.First.Number {
			// There is nobody whom a newer format could leave behind.
			create = func() error {
				return createFrom(snapshot{Format: nodes.Format{Number: n.state.newest}}, snapshots, transport, alone)
			}
		}
		if err := create(); err != nil {
			return fmt.Errorf("creating the cluster: %w", err)
		}
	}
	if err := n.restoreState(snapshots); err != nil {
		return err
	}
	if n.raft, err = raft.NewRaft(config, n.state, n.store, n.store, snapshots, transport); err != nil {
		return err
	}
	if hasRoster {
		return nil
	}
	return n.checkServers(dataDir)
}

// transport opens no port for a node that others cannot reach. Its ID stands in for
// the address then, which gives way to a real one once the node has that.
func (n *Node) transport(log hclog.Logger, snapshots raft.SnapshotStore) (raft.ServerAddress, raft.Transport) {
	if n.link == nil {
		return raft.NewInmemTransport(raft.ServerAddress(n.id))
	}
	network := raft.NewNetworkTransportWithConfig(&raft.NetworkTransportConfig{
		Stream: raftStream{n.link.Raft(), n.link}, MaxPool: 3, Timeout: transportTimeout, Logger: log, MsgpackUseNewTimeFormat: true,
	})
	var guarded raftTransport = newGuard(network, n.id, func() (serverLists, error) { return n.store.latestServers(snapshots) })
	if n.wrapTransport != nil {
		guarded = n.wrapTransport(guarded)
	}
	return raft.ServerAddress(n.link.Address()), guarded
}

type raftStream struct {
	net.Listener
	link *link.Link
}

func (s raftStream) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return s.link.Dial(ctx, link.Raft, string(address))
}

func (n *Node) startRequests() {
	n.requester = newRequester(func(ctx context.Context, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, dialTimeout)
		defer cancel()
		return n.link.Dial(ctx, link.Requests, address)
	})
	n.server = n.serveRequests()
	n.background.Go(func() { n.watch(n.running) })
}

// checkRoster finds out from the saved roster whether this node can start here.
func (n *Node) checkRoster(dataDir string) error {
	if n.roster == nil {
		return nil
	}
	if self, ok := n.roster.Numbered(n.roster.Self); ok && self.ID != string(n.id) {
		return otherNode(dataDir, self.ID, n.id)
	}
	if n.link == nil && len(n.roster.Nodes) > 1 {
		return ErrNoAddress
	}
	return nil
}

// checkServers does the same for a node without a roster, from what Raft has.
func (n *Node) checkServers(dataDir string) error {
	servers := n.servers()
	if len(servers) == 0 {
		return fmt.Errorf("the first start in %s did not finish; empty the directory and start again", dataDir)
	}
	for _, server := range servers {
		if server.ID == n.id {
			return nil
		}
	}
	return otherNode(dataDir, string(servers[0].ID), n.id)
}

func otherNode(dataDir, owner string, id raft.ServerID) error {
	return fmt.Errorf("%w: %s belongs to node %q, not %q", ErrOtherNode, dataDir, owner, id)
}

// announceAddress replaces the address that a node had when it started its cluster,
// before another node dials that.
func (n *Node) announceAddress() error {
	if n.link == nil {
		return nil
	}
	for _, server := range n.servers() {
		if server.ID == n.id && string(server.Address) != n.link.Address() {
			return n.await(n.raft.AddVoter(n.id, raft.ServerAddress(n.link.Address()), 0, applyTimeout))
		}
	}
	return nil
}

// Removed is closed once the node knows that it was removed from the cluster.
func (n *Node) Removed() <-chan struct{} { return n.removed }

// Refused has an ErrWrongFormat once this node knows that its version cannot take part,
// which can be after it became ready without a leader.
func (n *Node) Refused() <-chan error { return n.refused }

func (n *Node) isRemoved() bool {
	select {
	case <-n.removed:
		return true
	default:
		return false
	}
}

// Zones returns the zones as this node knows them.
func (n *Node) Zones() (zones.Reader, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	return n.state.zones, nil
}

// Settings returns the settings as this node knows them.
func (n *Node) Settings() (settings.Reader, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	return n.state.settings, nil
}

// Networks returns the networks and client groups as this node knows them.
func (n *Node) Networks() (networks.Reader, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	return n.state.networks, nil
}

// Filtering returns the filtering policies as this node knows them.
func (n *Node) Filtering() (filtering.Reader, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	return n.state.filtering, nil
}

// VirtualIPs returns the virtual IPs as this node knows them.
func (n *Node) VirtualIPs() (virtualips.Reader, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	return n.state.virtualIPs, nil
}

// LastVirtualIPs also works once the state has stopped, because the node still takes
// part in the elections for the virtual IPs that it knew then.
func (n *Node) LastVirtualIPs() (virtualips.Reader, error) {
	if !n.ready.Load() {
		return nil, errLoading
	}
	return n.state.virtualIPs, nil
}

// StateFault returns the change or snapshot at which the replicated state stopped
// (ADR 0002), or nil while it works. A node without quorum has none.
func (n *Node) StateFault() error { return n.state.unreadable() }

// Tokens returns the API tokens as this node knows them.
func (n *Node) Tokens() (tokens.Reader, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	return n.state.tokens, nil
}

// AuditHistory returns the latest entries that match, latest first, and whether
// there are older ones. It leaves out the entries that are too old to keep, which
// the next change removes.
func (n *Node) AuditHistory(q audit.Query) (entries []audit.Entry, more bool, err error) {
	if err := n.checkLoaded(); err != nil {
		return nil, false, err
	}
	if oldest := n.now().Add(-n.state.settings.AuditRetention().MaxAge()); q.Since.Before(oldest) {
		q.Since = oldest
	}
	entries, more = n.state.audit.Find(q)
	return entries, more, nil
}

// Identity returns the identity provider and the sessions as this node knows them.
func (n *Node) Identity() (identity.Reader, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	return n.state.identity, nil
}

func (n *Node) checkLoaded() error {
	if err := n.state.unreadable(); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if !n.ready.Load() {
		return errLoading
	}
	return nil
}

func (n *Node) checkTakesChanges() error {
	if err := n.checkLoaded(); err != nil {
		return err
	}
	return unavailable(n.store.checkRoom())
}

// ChangeZones returns once the change is committed and this node has applied
// it. A refusal is a *problem.Problem.
func (n *Node) ChangeZones(origin audit.Origin, change zones.Change) (zones.Applied, error) {
	if err := change.Check(); err != nil {
		return zones.Applied{}, err
	}
	return apply[zones.Applied](n, logEntry{Origin: origin, Zones: &change})
}

// ChangeSettings does for the settings what ChangeZones does for the zones.
func (n *Node) ChangeSettings(origin audit.Origin, change settings.Change) (settings.Change, error) {
	if err := change.Check(); err != nil {
		return settings.Change{}, err
	}
	return apply[settings.Change](n, logEntry{Origin: origin, Settings: &change})
}

// ChangeNetworks does for the networks and client groups what ChangeZones does
// for the zones.
func (n *Node) ChangeNetworks(origin audit.Origin, change networks.Change) (networks.Change, error) {
	if err := change.Check(); err != nil {
		return networks.Change{}, err
	}
	return apply[networks.Change](n, logEntry{Origin: origin, Networks: &change})
}

// ChangeFiltering does for the filtering policies what ChangeZones does for the
// zones.
func (n *Node) ChangeFiltering(origin audit.Origin, change filtering.Change) (filtering.Change, error) {
	if err := change.Check(); err != nil {
		return filtering.Change{}, err
	}
	return apply[filtering.Change](n, logEntry{Origin: origin, Filtering: &change})
}

// ChangeVirtualIPs does for the virtual IPs what ChangeZones does for the zones.
func (n *Node) ChangeVirtualIPs(origin audit.Origin, change virtualips.Change) (virtualips.Change, error) {
	if err := change.Check(); err != nil {
		return virtualips.Change{}, err
	}
	return apply[virtualips.Change](n, logEntry{Origin: origin, VirtualIPs: &change})
}

// ChangeTokens does for the API tokens what ChangeZones does for the zones. It
// also refuses a new or changed expiry that has passed, which a node that
// applies the change later cannot check.
func (n *Node) ChangeTokens(origin audit.Origin, change tokens.Change) (tokens.Change, error) {
	if err := change.Check(); err != nil {
		return tokens.Change{}, err
	}
	if err := n.checkNewExpiry(change); err != nil {
		return tokens.Change{}, err
	}
	return apply[tokens.Change](n, logEntry{Origin: origin, Tokens: &change})
}

func (n *Node) checkNewExpiry(change tokens.Change) error {
	switch change.Operation {
	case tokens.DeleteToken, tokens.TakeOverToken:
		return nil
	case tokens.ReplaceToken:
		store, err := n.Tokens()
		if err != nil {
			return err
		}
		existing, err := store.Token(change.Token.ID)
		if err != nil {
			return err
		}
		if change.Token.ExpiresAt == existing.ExpiresAt {
			return nil
		}
	}
	return tokens.CheckExpiry(change.Token.ExpiresAt, n.now())
}

// RecordLogin adds a login to the audit history. It does not wait for a node
// that is still loading its state.
func (n *Node) RecordLogin(origin audit.Origin) error {
	if !n.ready.Load() {
		return errLoading
	}
	_, err := n.commit(logEntry{Origin: origin, Login: &login{}})
	return err
}

// ChangeIdentity does for the identity provider and the sessions what
// ChangeZones does for the zones.
func (n *Node) ChangeIdentity(origin audit.Origin, change identity.Change) (identity.Change, error) {
	if err := change.Check(); err != nil {
		return identity.Change{}, err
	}
	return apply[identity.Change](n, logEntry{Origin: origin, Identity: &change})
}

// apply returns what the store of the entry's change returned on this node. C is
// that type.
func apply[C any](n *Node, entry logEntry) (C, error) {
	change, err := n.commit(entry)
	if err != nil {
		var none C
		return none, err
	}
	return change.(C), nil
}

func (n *Node) commit(entry logEntry) (any, error) { return n.commitWith(entry, n.propose) }

func (n *Node) commitWith(entry logEntry, propose func(proposal) (result, error)) (any, error) {
	if entry.Writer == (owners.Owner{}) && entry.Update == nil {
		return nil, errors.New("the change has no writer")
	}
	if err := n.checkTakesChanges(); err != nil {
		return nil, err
	}
	entry.Time = n.now().UTC()
	if latest := n.state.audit.Latest(); latest.Sub(entry.Time) > clockTolerance {
		n.log.Warn("the clock of this node is behind, or that of the node that made an earlier change was ahead, so the audit history has wrong times", "now", entry.Time, "latest_entry", latest)
	}
	made, err := n.newProposal(entry)
	if err != nil {
		return nil, err
	}
	applied, err := propose(made)
	if err != nil {
		return nil, err
	}
	n.saveCommitted()
	return applied.change, applied.err
}

// NewID returns an ID for a new object.
func NewID() string { return strings.ToLower(rand.Text()) }

func (n *Node) Status() Status {
	_, leader := n.raft.LeaderWithID()
	status := Status{NodeID: string(n.id), LeaderID: string(leader), HasQuorum: n.hasQuorum(), Format: n.formatStatus()}
	configuration := n.raft.GetConfiguration()
	for _, server := range configuration.Configuration().Servers {
		status.NodeIDs = append(status.NodeIDs, string(server.ID))
	}
	return status
}

// States returns every state that Health can have.
func States() []string {
	return []string{stateName(raft.Follower), stateName(raft.Candidate), stateName(raft.Leader), stateName(raft.Shutdown)}
}

func stateName(s raft.RaftState) string { return strings.ToLower(s.String()) }

// Health is how well the node takes part in the cluster.
type Health struct {
	// State is one of States.
	State     string
	HasLeader bool
	// HasQuorum is that of Status.
	HasQuorum bool
	NodeCount int
	Term      uint64
	// CommitIndex and AppliedIndex are of the last change that the cluster
	// committed, as far as the node knows, and that the node applied.
	CommitIndex, AppliedIndex uint64
	Ready                     bool
	// Stopped is whether the node met a change that it cannot read.
	Stopped bool
}

func (n *Node) Health() Health {
	status := n.Status()
	return Health{
		State:     stateName(n.raft.State()),
		HasLeader: status.LeaderID != "", HasQuorum: status.HasQuorum, NodeCount: len(status.NodeIDs), Term: n.raft.CurrentTerm(),
		CommitIndex: n.raft.CommitIndex(), AppliedIndex: n.raft.AppliedIndex(),
		Ready: n.ready.Load(), Stopped: n.state.unreadable() != nil,
	}
}

func (n *Node) Close() error {
	n.stop()
	if n.server != nil {
		n.server.Close()
	}
	n.background.Wait()
	var failed []error
	if n.raft != nil {
		failed = append(failed, n.raft.Shutdown().Error())
	}
	if n.link != nil {
		failed = append(failed, n.link.Close())
	}
	if n.store != nil {
		failed = append(failed, n.store.Close())
	}
	return errors.Join(failed...)
}
