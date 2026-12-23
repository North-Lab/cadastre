// Package cluster runs this node's part of the cluster: Raft, and its state on
// disk.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"
	bbolterrors "go.etcd.io/bbolt/errors"
)

const (
	lockTimeout       = time.Second
	snapshotsRetained = 2
)

type Node struct {
	id    raft.ServerID
	raft  *raft.Raft
	store *raftboltdb.BoltStore
}

type Status struct {
	NodeID string
	// LeaderID is empty while the cluster has no leader.
	LeaderID string
	NodeIDs  []string
}

// Open starts the node on its data directory. An empty directory becomes a new
// cluster of one.
func Open(dataDir, id string, log *slog.Logger) (*Node, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
	}
	store, err := raftboltdb.New(raftboltdb.Options{
		Path:                    filepath.Join(dataDir, "raft.db"),
		BoltOptions:             &bbolt.Options{Timeout: lockTimeout},
		MsgpackUseNewTimeFormat: true,
	})
	if errors.Is(err, bbolterrors.ErrTimeout) {
		return nil, fmt.Errorf("data_dir: %s is in use by another process", dataDir)
	}
	if err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
	}
	r, err := startRaft(dataDir, raft.ServerID(id), store, log)
	if err != nil {
		store.Close()
		return nil, err
	}
	return &Node{id: raft.ServerID(id), raft: r, store: store}, nil
}

func startRaft(dataDir string, id raft.ServerID, store *raftboltdb.BoltStore, log *slog.Logger) (*raft.Raft, error) {
	config := raft.DefaultConfig()
	config.LocalID = id
	config.Logger = raftLogger(log)

	snapshots, err := raft.NewFileSnapshotStoreWithLogger(dataDir, snapshotsRetained, config.Logger)
	if err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
	}
	// Nodes cannot join each other yet, so Raft opens no port, and the cluster's
	// configuration on disk holds the node ID as a stand-in address. A node opened
	// with a real transport still leads its cluster of one, whatever address is
	// stored, and raft.AddVoter with its own ID then replaces the address. Joining
	// must do that before it adds a second node, which would dial the stand-in.
	address, transport := raft.NewInmemTransport(raft.ServerAddress(id))

	exists, err := raft.HasExistingState(store, store, snapshots)
	if err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
	}
	if !exists {
		alone := raft.Configuration{Servers: []raft.Server{{ID: id, Address: address}}}
		if err := raft.BootstrapCluster(config, store, store, snapshots, transport, alone); err != nil {
			return nil, fmt.Errorf("data_dir: creating the cluster: %w", err)
		}
	}
	r, err := raft.NewRaft(config, replicatedState{}, store, store, snapshots, transport)
	if err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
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
		return fmt.Errorf("data_dir: the first start in %s did not finish; empty the directory and start again", dataDir)
	}
	for _, server := range servers {
		if server.ID == id {
			return nil
		}
	}
	return fmt.Errorf("node.id: %s belongs to node %q, not %q", dataDir, servers[0].ID, id)
}

func (n *Node) WaitForLeader(ctx context.Context) error {
	changes := make(chan raft.Observation, 1)
	observer := raft.NewObserver(changes, false, func(o *raft.Observation) bool {
		_, ok := o.Data.(raft.LeaderObservation)
		return ok
	})
	n.raft.RegisterObserver(observer)
	defer n.raft.DeregisterObserver(observer)
	for n.Status().LeaderID == "" {
		select {
		case <-changes:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (n *Node) Status() Status {
	_, leader := n.raft.LeaderWithID()
	status := Status{NodeID: string(n.id), LeaderID: string(leader)}
	configuration := n.raft.GetConfiguration()
	for _, server := range configuration.Configuration().Servers {
		status.NodeIDs = append(status.NodeIDs, string(server.ID))
	}
	return status
}

func (n *Node) Close() error {
	return errors.Join(n.raft.Shutdown().Error(), n.store.Close())
}

// replicatedState is empty until the first kind of object exists.
type replicatedState struct{}

func (replicatedState) Apply(entry *raft.Log) any {
	return fmt.Errorf("unknown change in log entry %d", entry.Index)
}

func (replicatedState) Snapshot() (raft.FSMSnapshot, error) { return emptySnapshot{}, nil }

func (replicatedState) Restore(snapshot io.ReadCloser) error { return snapshot.Close() }

type emptySnapshot struct{}

func (emptySnapshot) Persist(sink raft.SnapshotSink) error { return sink.Close() }

func (emptySnapshot) Release() {}
