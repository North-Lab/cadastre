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
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"
	bbolterrors "go.etcd.io/bbolt/errors"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/zones"
)

const (
	lockTimeout       = time.Second
	snapshotsRetained = 2
	applyTimeout      = 10 * time.Second
	clockTolerance    = time.Minute
)

var (
	// ErrOtherNode means that the data directory belongs to another node ID.
	ErrOtherNode = errors.New("the data directory belongs to another node")
	// ErrUnavailable means that the cluster cannot take the request now.
	ErrUnavailable = errors.New("the cluster is unavailable")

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
}

type Status struct {
	NodeID string
	// LeaderID is empty while the cluster has no leader.
	LeaderID string
	NodeIDs  []string
}

// Open starts the node on its data directory. An empty directory becomes a new
// cluster of one. Each audit entry that a change makes while the node runs goes
// to the event stream.
func Open(dataDir, id string, secrets *sealed.Box, stream *events.Stream, log *slog.Logger) (*Node, error) {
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
	if err != nil {
		return nil, err
	}
	state := newReplicatedState(stream, log)
	if state.replayedUntil, err = store.LastIndex(); err != nil {
		store.Close()
		return nil, err
	}
	r, err := startRaft(dataDir, raft.ServerID(id), store, state, log)
	if err != nil {
		store.Close()
		return nil, err
	}
	return &Node{id: raft.ServerID(id), raft: r, store: store, state: state, secrets: secrets, log: log}, nil
}

func startRaft(dataDir string, id raft.ServerID, store *raftboltdb.BoltStore, state raft.FSM, log *slog.Logger) (*raft.Raft, error) {
	config := raft.DefaultConfig()
	config.LocalID = id
	config.Logger = raftLogger(log)

	snapshots, err := raft.NewFileSnapshotStoreWithLogger(dataDir, snapshotsRetained, config.Logger)
	if err != nil {
		return nil, err
	}
	// Nodes cannot join each other yet, so Raft opens no port, and the cluster's
	// configuration on disk holds the node ID as a stand-in address. A node opened
	// with a real transport still leads its cluster of one, whatever address is
	// stored, and raft.AddVoter with its own ID then replaces the address. Joining
	// must do that before it adds a second node, which would dial the stand-in.
	address, transport := raft.NewInmemTransport(raft.ServerAddress(id))

	exists, err := raft.HasExistingState(store, store, snapshots)
	if err != nil {
		return nil, err
	}
	if !exists {
		alone := raft.Configuration{Servers: []raft.Server{{ID: id, Address: address}}}
		if err := raft.BootstrapCluster(config, store, store, snapshots, transport, alone); err != nil {
			return nil, fmt.Errorf("creating the cluster: %w", err)
		}
	}
	r, err := raft.NewRaft(config, state, store, store, snapshots, transport)
	if err != nil {
		return nil, err
	}
	if err := checkIdentity(r, dataDir, id); err != nil {
		return nil, errors.Join(err, r.Shutdown().Error())
	}
	return r, nil
}

func checkIdentity(r *raft.Raft, dataDir string, id raft.ServerID) error {
	configuration := r.GetConfiguration()
	if err := configuration.Error(); err != nil {
		return err
	}
	servers := configuration.Configuration().Servers
	if len(servers) == 0 {
		return fmt.Errorf("the first start in %s did not finish; empty the directory and start again", dataDir)
	}
	for _, server := range servers {
		if server.ID == id {
			return nil
		}
	}
	return fmt.Errorf("%w: %s belongs to node %q, not %q", ErrOtherNode, dataDir, servers[0].ID, id)
}

// WaitUntilReady returns once the node has applied every change that was
// committed before it started. Raft names a leader earlier than that, while
// the changes on disk are still missing from the state. Only a leader can
// become ready, which is enough for a cluster of one (ADR 0002). A node that
// cannot read one of the changes never becomes ready, and gets an error, and so
// does one that cannot decrypt a secret.
func (n *Node) WaitUntilReady(ctx context.Context) error {
	changes := make(chan raft.Observation, 1)
	observer := raft.NewObserver(changes, false, func(o *raft.Observation) bool {
		_, ok := o.Data.(raft.LeaderObservation)
		return ok
	})
	n.raft.RegisterObserver(observer)
	defer n.raft.DeregisterObserver(observer)
	for {
		if leader := n.Status().LeaderID; leader != "" {
			err := n.raft.Barrier(0).Error()
			if err == nil {
				if err := n.state.unreadable(); err != nil {
					return err
				}
				if err := n.checkSecrets(); err != nil {
					return err
				}
				n.ready.Store(true)
				return nil
			}
			n.log.Warn("the node cannot load its state yet, and tries again when the leader changes", "leader", leader, "error", err)
		}
		select {
		case <-changes:
		case <-ctx.Done():
			return ctx.Err()
		}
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

func (n *Node) commit(entry logEntry) (any, error) {
	if entry.Writer == (owners.Owner{}) && entry.Update == nil {
		return nil, errors.New("the change has no writer")
	}
	if err := n.state.unreadable(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	entry.Time = time.Now().UTC()
	if latest := n.state.audit.Latest(); latest.Sub(entry.Time) > clockTolerance {
		n.log.Warn("the clock of this node is behind, or that of the node that made an earlier change was ahead, so the audit history has wrong times", "now", entry.Time, "latest_entry", latest)
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	future := n.raft.Apply(encoded, applyTimeout)
	if err := future.Error(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	applied := future.Response().(result)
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
	return errors.Join(n.raft.Shutdown().Error(), n.store.Close())
}
