package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/sealed"
)

// ErrUnreadable means that this version cannot read a snapshot.
var ErrUnreadable = errors.New("this version of Cadastre cannot read it")

// WriteSnapshot writes the state of one moment as one line. Changes wait only while it
// is copied in memory, and queries do not wait.
func (n *Node) WriteSnapshot(to io.Writer) error {
	if err := n.checkLoaded(); err != nil {
		return err
	}
	n.state.changing.Lock()
	state := n.state.current()
	n.state.changing.Unlock()
	return json.NewEncoder(to).Encode(state)
}

// RestoreOptions say which node the new cluster starts with.
type RestoreOptions struct {
	DataDir string
	ID      string
	Secrets *sealed.Box
}

// Restore makes an empty data directory that of the only node of a new cluster, with a
// state that WriteSnapshot wrote. It checks everything before it writes anything.
//
// The new cluster has no roster, join tokens or certificate authority. Its first join
// token makes another authority, so no node of the old cluster can connect to it.
func Restore(options RestoreOptions, from io.Reader) error {
	state := newReplicatedState(events.NewStream(), slog.New(slog.DiscardHandler))
	if err := state.restore(io.NopCloser(from)); err != nil {
		return fmt.Errorf("%w: %w", ErrUnreadable, err)
	}
	forgetNodes, err := state.nodes.PrepareRestore(nodes.Snapshot{})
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
	// Closing the sink puts the whole state in place at once. Until then the directory
	// counts as empty, so a restore that was interrupted can be repeated.
	sink, err := snapshots.Create(raft.SnapshotVersionMax, 1, 1, alone, 1, transport)
	if err != nil {
		return err
	}
	return state.current().Persist(sink)
}

// openEmpty refuses a data directory that already belongs to a node.
func openEmpty(dataDir string) (*raftboltdb.BoltStore, *raft.FileSnapshotStore, error) {
	store, err := openStore(dataDir)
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
