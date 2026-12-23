package cluster

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/hashicorp/raft"
)

// snapshotPoll is how often a wait looks for a snapshot from the leader, which
// replaces the state without applying a change.
const snapshotPoll = 20 * time.Millisecond

// progress is how far this node has applied the log. While something waits for a
// change, it keeps what applying each change gave: a node that passed a change to
// the leader gets the result from its own state.
type progress struct {
	mu    sync.Mutex
	index uint64
	// waiting has, for each wait, the last change from before it.
	waiting map[*uint64]bool
	results map[uint64]result
	moved   chan struct{}
	// applied has a value after a change that nothing has looked at yet.
	applied chan struct{}
}

func newProgress() *progress {
	return &progress{waiting: map[*uint64]bool{}, results: map[uint64]result{}, moved: make(chan struct{}), applied: make(chan struct{}, 1)}
}

func (p *progress) record(index uint64, applied result) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.index = index
	select {
	case p.applied <- struct{}{}:
	default:
	}
	if len(p.waiting) > 0 {
		p.results[index] = applied
		close(p.moved)
		p.moved = make(chan struct{})
	}
}

// follow keeps the results of later changes until stop is called.
func (p *progress) follow() (stop func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	start := new(p.index)
	p.waiting[start] = true
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.waiting, start)
		oldest := p.index
		for other := range p.waiting {
			oldest = min(oldest, *other)
		}
		maps.DeleteFunc(p.results, func(index uint64, _ result) bool { return index <= oldest })
	}
}

func (p *progress) now() (index uint64, moved <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.index, p.moved
}

func (p *progress) result(index uint64) (result, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	found, ok := p.results[index]
	return found, ok
}

// waitForChange returns once the state has the change with this index. The
// caller follows the progress.
func (n *Node) waitForChange(ctx context.Context, index uint64) error {
	for {
		applied, moved := n.state.progress.now()
		if applied >= index || n.snapshotIndex() >= index {
			return nil
		}
		select {
		case <-moved:
		case <-time.After(snapshotPoll):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// waitForLog returns once the state has everything in the log up to the index,
// where there need not be a change.
func (n *Node) waitForLog(ctx context.Context, index uint64) error {
	defer n.state.progress.follow()()
	for n.raft.AppliedIndex() < index {
		select {
		case <-time.After(snapshotPoll):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Raft counts a change as applied when it hands it to the state, so wait for the
	// last one too.
	for ; index > n.snapshotIndex(); index-- {
		var entry raft.Log
		err := n.store.GetLog(index, &entry)
		if errors.Is(err, raft.ErrLogNotFound) {
			// A snapshot took its place in the meantime, or it was never needed.
			return nil
		}
		if err != nil {
			return err
		}
		if entry.Type == raft.LogCommand {
			return n.waitForChange(ctx, index)
		}
	}
	return nil
}

func (n *Node) snapshotIndex() uint64 {
	index, _ := strconv.ParseUint(n.raft.Stats()["last_snapshot_index"], 10, 64)
	return index
}
