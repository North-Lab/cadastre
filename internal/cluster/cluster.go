// Package cluster runs this node's part of the cluster: Raft, and its state on
// disk.
package cluster

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"
	bbolterrors "go.etcd.io/bbolt/errors"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/networks"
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
)

var (
	// ErrOtherNode means that the data directory belongs to another node ID.
	ErrOtherNode = errors.New("the data directory belongs to another node")
	// ErrUnavailable means that the cluster cannot take the request now.
	ErrUnavailable = errors.New("the cluster is unavailable")

	// ErrNoAddress means that a node of a larger cluster has no address for the others.
	ErrNoAddress = errors.New("required, because the node belongs to a cluster with others")

	errLoading = fmt.Errorf("%w: the node is still loading its state", ErrUnavailable)
)

type Node struct {
	id    raft.ServerID
	raft  *raft.Raft
	store *raftboltdb.BoltStore
	state *replicatedState
	// secrets encrypts and decrypts the secrets in the state.
	secrets *sealed.Box
	log     *slog.Logger
	ready   atomic.Bool

	// link is nil for a node that others cannot reach.
	link      *link.Link
	requester *http.Client
	// stop ends what runs beside Raft.
	stop func()

	rosterLock sync.Mutex
	// roster is nil while the cluster has no certificate authority.
	roster      *savedRoster
	removed     chan struct{}
	removedOnce sync.Once
	// taking is held while the leader takes a node in or out.
	taking sync.Mutex
}

type Status struct {
	NodeID string
	// LeaderID is empty while the cluster has no leader.
	LeaderID string
	NodeIDs  []string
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
}

// Open starts the node on its data directory. An empty directory becomes a new
// cluster of one. Each audit entry that a change makes while the node runs goes
// to the event stream.
func Open(options Options) (node *Node, err error) {
	n := &Node{
		id: raft.ServerID(options.ID), secrets: options.Secrets, log: options.Log,
		state: newReplicatedState(options.Events, options.Log), removed: make(chan struct{}), stop: func() {},
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, n.Close())
		}
	}()
	if options.Listener != nil {
		n.link = link.New(options.Listener, options.Log)
	}
	if n.store, err = openStore(options.DataDir); err != nil {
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
	if n.state.replayedUntil, err = n.store.LastIndex(); err != nil {
		return nil, err
	}
	if err := n.startRaft(options.DataDir); err != nil {
		return nil, err
	}
	if n.link != nil {
		n.startRequests()
	}
	return n, nil
}

func openStore(dataDir string) (*raftboltdb.BoltStore, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	store, err := raftboltdb.New(raftboltdb.Options{
		Path:                    filepath.Join(dataDir, "raft.db"),
		BoltOptions:             &bbolt.Options{Timeout: lockTimeout},
		MsgpackUseNewTimeFormat: true,
	})
	if errors.Is(err, bbolterrors.ErrTimeout) {
		return nil, fmt.Errorf("%s is in use by another process", dataDir)
	}
	return store, err
}

func (n *Node) startRaft(dataDir string) error {
	config := raft.DefaultConfig()
	config.LocalID = n.id
	config.Logger = raftLogger(n.log)

	snapshots, err := raft.NewFileSnapshotStoreWithLogger(dataDir, snapshotsRetained, config.Logger)
	if err != nil {
		return err
	}
	address, transport := n.transport(config.Logger)
	exists, err := raft.HasExistingState(n.store, n.store, snapshots)
	if err != nil {
		return err
	}
	// Once Raft runs, it can replace the roster at any time.
	hasRoster := n.roster != nil
	// A node that has just joined waits for the leader to send it everything.
	if !exists && !hasRoster {
		alone := raft.Configuration{Servers: []raft.Server{{ID: n.id, Address: address}}}
		if err := raft.BootstrapCluster(config, n.store, n.store, snapshots, transport, alone); err != nil {
			return fmt.Errorf("creating the cluster: %w", err)
		}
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
func (n *Node) transport(log hclog.Logger) (raft.ServerAddress, raft.Transport) {
	if n.link == nil {
		return raft.NewInmemTransport(raft.ServerAddress(n.id))
	}
	transport := raft.NewNetworkTransportWithConfig(&raft.NetworkTransportConfig{
		Stream: raftStream{n.link.Raft(), n.link}, MaxPool: 3, Timeout: transportTimeout, Logger: log, MsgpackUseNewTimeFormat: true,
	})
	return raft.ServerAddress(n.link.Address()), transport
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
		return n.link.Dial(ctx, link.Requests, address)
	})
	server := n.serveRequests()
	ctx, cancel := context.WithCancel(context.Background())
	var watching sync.WaitGroup
	watching.Go(func() { n.watch(ctx) })
	n.stop = func() {
		cancel()
		server.Close()
		watching.Wait()
		n.requester.CloseIdleConnections()
	}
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

// WaitUntilReady returns once the node has applied every change that was
// committed before it started. Raft names a leader earlier than that, while
// the changes on disk are still missing from the state. Any other node asks the
// leader how far it has to come, because it cannot know that itself (ADR 0002).
// A node that cannot read one of the changes never becomes ready, and gets an
// error, and so does one that cannot decrypt a secret or was removed.
func (n *Node) WaitUntilReady(ctx context.Context) error {
	changes := make(chan raft.Observation, 1)
	observer := raft.NewObserver(changes, false, func(o *raft.Observation) bool {
		_, ok := o.Data.(raft.LeaderObservation)
		return ok
	})
	n.raft.RegisterObserver(observer)
	defer n.raft.DeregisterObserver(observer)
	var last string
	for {
		err := n.load(ctx)
		if unreadable := n.state.unreadable(); unreadable != nil {
			return unreadable
		}
		if err == nil {
			if err := n.state.checkSecrets(n.secrets); err != nil {
				return err
			}
			n.ready.Store(true)
			return nil
		}
		if errors.Is(err, ErrRemoved) || n.isRemoved() {
			return ErrRemoved
		}
		if text := err.Error(); text != last && ctx.Err() == nil && !errors.Is(err, errNoLeader) {
			n.log.Warn("the node cannot load its state yet, and tries again", "error", err)
			last = text
		}
		var again <-chan time.Time
		if n.link != nil {
			again = time.After(retryInterval)
		}
		select {
		case <-changes:
		case <-again:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// load returns once the state has every change that is committed now.
func (n *Node) load(ctx context.Context) error {
	if n.raft.State() == raft.Leader {
		if err := n.raft.Barrier(0).Error(); err != nil {
			return err
		}
		return n.announceAddress()
	}
	if n.link == nil {
		return errNoLeader
	}
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()
	return n.catchUp(ctx)
}

// announceAddress replaces the address that a node had when it started its cluster,
// before another node dials that.
func (n *Node) announceAddress() error {
	if n.link == nil {
		return nil
	}
	for _, server := range n.servers() {
		if server.ID == n.id && string(server.Address) != n.link.Address() {
			return n.raft.AddVoter(n.id, raft.ServerAddress(n.link.Address()), 0, applyTimeout).Error()
		}
	}
	return nil
}

// Removed is closed once the node knows that it was removed from the cluster.
func (n *Node) Removed() <-chan struct{} { return n.removed }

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
	if oldest := time.Now().Add(-n.state.settings.AuditRetention().MaxAge()); q.Since.Before(oldest) {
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
	return tokens.CheckExpiry(change.Token.ExpiresAt, time.Now())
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

func (n *Node) commitWith(entry logEntry, propose func(encoded []byte) (result, error)) (any, error) {
	if entry.Writer == (owners.Owner{}) && entry.Update == nil {
		return nil, errors.New("the change has no writer")
	}
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	entry.Time = time.Now().UTC()
	if latest := n.state.audit.Latest(); latest.Sub(entry.Time) > clockTolerance {
		n.log.Warn("the clock of this node is behind, or that of the node that made an earlier change was ahead, so the audit history has wrong times", "now", entry.Time, "latest_entry", latest)
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	applied, err := propose(encoded)
	if err != nil {
		return nil, err
	}
	return applied.change, applied.err
}

// NewID returns an ID for a new object.
func NewID() string { return strings.ToLower(rand.Text()) }

func (n *Node) Status() Status {
	_, leader := n.raft.LeaderWithID()
	status := Status{NodeID: string(n.id), LeaderID: string(leader)}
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
		HasLeader: status.LeaderID != "", NodeCount: len(status.NodeIDs), Term: n.raft.CurrentTerm(),
		CommitIndex: n.raft.CommitIndex(), AppliedIndex: n.raft.AppliedIndex(),
		Ready: n.ready.Load(), Stopped: n.state.unreadable() != nil,
	}
}

func (n *Node) Close() error {
	n.stop()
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
