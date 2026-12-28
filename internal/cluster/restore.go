package cluster

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/sealed"
)

// ErrUnreadable means that this version cannot read a snapshot.
var ErrUnreadable = errors.New("this version of Cadastre cannot read it")

// WriteSnapshot writes the state of one moment as one line. Changes wait only while it
// is copied in memory, and queries do not wait. The roster, the join tokens and the
// certificate authority are left out, because they are only for the nodes of this cluster.
func (n *Node) WriteSnapshot(to io.Writer) error {
	if err := n.checkLoaded(); err != nil {
		return err
	}
	n.state.changing.Lock()
	state := n.state.current()
	n.state.changing.Unlock()
	return state.writeFile(to)
}

// writeFile writes what a snapshot file has of the state.
func (s snapshot) writeFile(to io.Writer) error {
	s.Nodes = nodes.Snapshot{}
	return json.NewEncoder(to).Encode(s)
}

// RestoreOptions say which node the new cluster starts with.
type RestoreOptions struct {
	DataDir string
	ID      string
	Secrets *sealed.Box
	// TakenAt is when WriteSnapshot wrote the state.
	TakenAt time.Time

	newest int
}

// serialsRaised is more than the changes that a zone had since the snapshot, at one a
// second and with an hour's worth to spare. Other servers may have copied the zone since,
// and take a lower serial number for an older version. RFC 1982 allows steps below 2^31.
func serialsRaised(since time.Duration) uint32 {
	return uint32(min(max(since, 0)+time.Hour, (1<<31-1)*time.Second) / time.Second)
}

// Restore makes an empty data directory that of the only node of a new cluster, with a
// state that WriteSnapshot wrote. It checks everything before it writes anything.
//
// The new cluster has no roster, join tokens or certificate authority. Its first join
// token makes another authority, so no node of the old cluster can connect to it. Its
// zones have higher serial numbers.
func Restore(options RestoreOptions, from io.Reader) error {
	state := newReplicatedState(events.NewStream(), slog.New(slog.DiscardHandler))
	state.newest = cmp.Or(options.newest, state.newest)
	if err := state.restore(io.NopCloser(from)); err != nil {
		return fmt.Errorf("%w: %w", ErrUnreadable, err)
	}
	withFormat := snapshot{Format: formatOfNewCluster(state)}
	forgetNodes, err := state.nodes.PrepareRestore(withFormat.Nodes, state.othersIn(&withFormat))
	if err != nil {
		return err
	}
	forgetNodes()
	if err := state.checkSecrets(options.Secrets); err != nil {
		return err
	}

	store, snapshots, err := openEmpty(options.DataDir)
	if err != nil {
		return err
	}
	defer store.Close()
	// The ID stands in for the address until the node starts and knows that.
	address, transport := raft.NewInmemTransport(raft.ServerAddress(options.ID))
	alone := raft.Configuration{Servers: []raft.Server{{ID: raft.ServerID(options.ID), Address: address}}}
	restored := state.current()
	restored.Zones.RaiseSerials(serialsRaised(time.Since(options.TakenAt)))
	return createFrom(restored, snapshots, transport, alone)
}

// createFrom makes a cluster that begins with this state, as its first Raft snapshot.
// Closing the sink puts the whole state in place at once. Until then the directory counts
// as empty, so what was interrupted can be repeated.
func createFrom(state snapshot, snapshots raft.SnapshotStore, transport raft.Transport, alone raft.Configuration) error {
	sink, err := snapshots.Create(raft.SnapshotVersionMax, 1, 1, alone, 1, transport)
	if err != nil {
		return err
	}
	return state.Persist(sink)
}

// formatOfNewCluster keeps the format of a snapshot, so that the version before this one
// can still take over the new cluster, unless this version no longer writes that format.
func formatOfNewCluster(state *replicatedState) nodes.Format {
	return nodes.Format{Number: max(state.nodes.Format().Number, state.newest-1)}
}

// openEmpty refuses a data directory that already belongs to a node.
func openEmpty(dataDir string) (*store, *raft.FileSnapshotStore, error) {
	store, err := openStore(dataDir, slog.New(slog.DiscardHandler))
	if err != nil {
		return nil, nil, err
	}
	snapshots, err := raft.NewFileSnapshotStoreWithLogger(dataDir, snapshotsRetained, raftLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		return nil, nil, errors.Join(err, store.Close())
	}
	exists, err := raft.HasExistingState(store, store, snapshots)
	if err != nil {
		return nil, nil, errors.Join(err, store.Close())
	}
	saved, err := readRoster(store)
	if err == nil && (exists || saved != nil) {
		err = ErrNotEmpty
	}
	if err != nil {
		return nil, nil, errors.Join(err, store.Close())
	}
	return store, snapshots, nil
}
