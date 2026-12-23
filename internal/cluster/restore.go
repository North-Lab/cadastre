package cluster

import (
	"errors"
	"fmt"

	"github.com/hashicorp/raft"
)

// restoreState brings the state to the last change that this node knows was committed,
// before Raft runs. Raft applies those changes only once there is a leader, and its
// own option for this, RestoreCommittedLogs, forgets which nodes are in the cluster
// (in v1.8.0) and hangs on a long log.
func (n *Node) restoreState(snapshots raft.SnapshotStore) error {
	taken, err := snapshots.List()
	if err != nil {
		return err
	}
	var restored uint64
	committed := n.store.lastCommitted()
	if len(taken) > 0 {
		// What is in a snapshot was committed, also if only an older one can be read.
		committed = max(committed, taken[0].Index)
		if restored, err = n.restoreNewest(snapshots, taken); err != nil {
			return err
		}
	}
	var last uint64
	for index := restored + 1; index <= committed; index++ {
		var entry raft.Log
		if err := n.store.GetLog(index, &entry); err != nil {
			return fmt.Errorf("reading the committed change %d: %w", index, err)
		}
		if entry.Type == raft.LogCommand {
			n.state.Apply(&entry)
			last = index
		}
	}
	// Raft starts after the newest snapshot, also if the state came from an older one.
	if len(taken) == 0 || last > taken[0].Index {
		n.state.restoredTo = last
	}
	return nil
}

func (n *Node) restoreNewest(snapshots raft.SnapshotStore, taken []*raft.SnapshotMeta) (index uint64, err error) {
	var failed []error
	for _, meta := range taken {
		_, content, err := snapshots.Open(meta.ID)
		if err == nil {
			err = n.state.restore(content)
		}
		if err == nil {
			if len(failed) > 0 {
				n.log.Warn("the node starts from an older snapshot and its log, because it cannot read a newer one", "snapshot", meta.ID, "error", errors.Join(failed...))
			}
			return meta.Index, nil
		}
		failed = append(failed, fmt.Errorf("the snapshot %s: %w", meta.ID, err))
	}
	err = unreadableSnapshot(errors.Join(failed...))
	n.state.stop(err)
	return 0, err
}
