package cluster

import (
	"context"
	"errors"
	"time"

	"github.com/hashicorp/raft"
)

// leaderPatience is how long a node expects a leader to appear. An election takes
// less, unless too few nodes can reach each other.
const leaderPatience = 5 * time.Second

const (
	leaderPoll = 200 * time.Millisecond
	roomPoll   = time.Second
)

// leaderChanges has a value after the leader changed, until stop is called.
func (n *Node) leaderChanges() (changes <-chan raft.Observation, stop func()) {
	observed := make(chan raft.Observation, 1)
	observer := raft.NewObserver(observed, false, func(o *raft.Observation) bool {
		_, ok := o.Data.(raft.LeaderObservation)
		return ok
	})
	n.raft.RegisterObserver(observer)
	return observed, func() { n.raft.DeregisterObserver(observer) }
}

// hasQuorum reports whether the cluster can make changes, as far as this node knows.
func (n *Node) hasQuorum() bool {
	_, leader := n.raft.LeaderWithID()
	return leader != "" && n.stalled.Load() == 0 && !n.stuck.Load()
}

// followRoom finds out whether the cluster has a quorum while this node leads it with a
// full disk. Another node with room can take over, but only if it finds enough others.
func (n *Node) followRoom(ctx context.Context) {
	ticker := time.NewTicker(roomPoll)
	defer ticker.Stop()
	for {
		stuck := n.raft.State() == raft.Leader && n.store.checkRoom() != nil
		if stuck {
			// This node votes too, but cannot take a change.
			reached, others := n.reachOthers(ctx, string(n.id))
			stuck = reached < (others+1)/2+1
		}
		n.stuck.Store(stuck)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// followLeader keeps track of how long this node has had no leader, and logs when it
// loses its quorum and has one again. An election is no loss yet.
func (n *Node) followLeader(ctx context.Context) {
	changes, stop := n.leaderChanges()
	defer stop()
	ticker := time.NewTicker(leaderPoll)
	defer ticker.Stop()
	var reported bool
	for {
		if _, leader := n.raft.LeaderWithID(); leader != "" {
			n.leaderlessSince.Store(nil)
		} else {
			n.leaderlessSince.CompareAndSwap(nil, new(time.Now()))
		}
		switch hasQuorum := n.hasQuorum(); {
		case hasQuorum && reported:
			n.log.Info("this node has a quorum again")
			reported = false
		case hasQuorum || reported:
		case n.leaderless() >= leaderPatience:
			n.log.Warn("this node has no quorum, so it takes no changes", "reason", "it reaches no leader")
			reported = true
		case n.stuck.Load():
			n.log.Warn("this node has no quorum, so it takes no changes", "reason", "it leads the cluster and its disk is full, and no other node can take over")
			reported = true
		case n.stalled.Load() > 0:
			n.log.Warn("this node has no quorum, so it takes no changes", "reason", "it leads the cluster, but too few nodes take its changes")
			reported = true
		}
		select {
		case <-changes:
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// leaderless returns for how long this node has had no leader, and 0 if it has one.
func (n *Node) leaderless() time.Duration {
	since := n.leaderlessSince.Load()
	if since == nil {
		return 0
	}
	return max(time.Since(*since), 1)
}

// isCutOff reports whether waiting for a leader has no point.
func (n *Node) isCutOff() bool {
	return n.raft.State() != raft.Leader && n.leaderless() >= leaderPatience
}

// WaitUntilReady returns once the node may answer. That is when it has applied every
// change that was committed before it started, or when it cannot get that far, because
// no leader appears or its disk is full. It then has the last state that it knows was
// committed, and catches up in the background as soon as it can (ADR 0023).
// A node that cannot read one of the changes never becomes ready, and gets an
// error, and so does one that cannot decrypt a secret or was removed.
func (n *Node) WaitUntilReady(ctx context.Context) error {
	loading, stop := context.WithCancel(n.running)
	loaded := make(chan error, 1)
	n.background.Go(func() {
		defer stop()
		err := n.loadAll(loading)
		n.caughtUp.Store(err == nil)
		loaded <- err
	})
	started := time.Now()
	ticker := time.NewTicker(leaderPoll)
	defer ticker.Stop()
	for {
		select {
		case err := <-loaded:
			if err != nil {
				return err
			}
			return n.becomeReady()
		case <-ctx.Done():
			stop()
			<-loaded
			return ctx.Err()
		case <-ticker.C:
		}
		var reason error
		if n.leaderless() >= leaderPatience {
			reason = errNoLeader
		} else if time.Since(started) >= leaderPatience {
			reason = n.store.checkRoom()
		}
		if reason == nil || !n.hasLastState() {
			continue
		}
		if err := n.becomeReady(); err != nil {
			stop()
			<-loaded
			return err
		}
		n.log.Warn("the node cannot catch up with the cluster yet, and answers from its last known state", "reason", reason)
		return nil
	}
}

func (n *Node) becomeReady() error {
	if err := n.state.unreadable(); err != nil {
		return err
	}
	if err := n.state.checkSecrets(n.secrets); err != nil {
		return err
	}
	n.ready.Store(true)
	n.saveCommitted()
	return nil
}

// hasLastState reports whether this node was ready before, so that restoreState has
// brought back a state from which it may answer. Another one may have half of the zones.
func (n *Node) hasLastState() bool { return n.store.lastCommitted() > 0 }

// loadAll returns once the state has every change from before the start. Raft names a
// leader earlier than that, while the changes on disk are still missing from the
// state. Any other node asks the leader how far it has to come, because it cannot
// know that itself (ADR 0002).
func (n *Node) loadAll(ctx context.Context) error {
	changes, stop := n.leaderChanges()
	defer stop()
	var last string
	for {
		err := n.load(ctx)
		if unreadable := n.state.unreadable(); unreadable != nil {
			// The node can have found the start of the format in its own log, before anyone
			// refused it.
			if errors.Is(unreadable, ErrWrongFormat) {
				n.refused <- unreadable
			}
			return unreadable
		}
		if err == nil {
			return nil
		}
		if wrong := wrongFormat(err); wrong != nil {
			n.state.stop(wrong)
			n.refused <- wrong
			return wrong
		}
		if isOldCount(err) {
			if err = n.countOn(); err == nil {
				continue
			}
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
		// Raft waits without a limit while the others answer but have no room.
		reached := make(chan error, 1)
		go func() { reached <- n.raft.Barrier(0).Error() }()
		select {
		case err := <-reached:
			if err != nil {
				return err
			}
			if err := n.announceAddress(); err != nil {
				return err
			}
			return n.sayVersion()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if n.link == nil {
		return errNoLeader
	}
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()
	return n.catchUp(ctx)
}

// followCommitted records on disk what others have committed.
func (n *Node) followCommitted(ctx context.Context) {
	for {
		select {
		case <-n.state.progress.applied:
			if n.ready.Load() {
				n.saveCommitted()
			}
		case <-ctx.Done():
			return
		}
	}
}

// saveCommitted records how far the log is committed, so that this node can answer
// from that state if it starts without a quorum, and publishes what waited for that. If
// it fails, such a start only knows an older state.
func (n *Node) saveCommitted() {
	err := n.store.saveCommitted(n.lastApplied)
	if err == nil {
		n.state.events.publish(n.store.lastCommitted())
		n.saveFailed.Store(false)
		return
	}
	if alreadyLogged := n.saveFailed.Swap(true); !alreadyLogged {
		n.log.Error("the node could not record which changes are committed, so without a quorum it would start from an older state", "error", err)
	}
}

// lastApplied returns the last change that the state has. Raft counts one as applied as
// soon as it hands it to the state, so that only serves a node without any change.
func (n *Node) lastApplied() uint64 {
	if applied, _ := n.state.progress.now(); applied > 0 {
		return applied
	}
	if snapshot := n.snapshotIndex(); snapshot > 0 {
		return snapshot
	}
	return n.raft.AppliedIndex()
}

// publishedBefore returns the last change that this node may have published before it
// started. A node that never recorded one can have published any on its disk, because
// versions before ADR 0023 recorded none.
func (n *Node) publishedBefore() (uint64, error) {
	if recorded := n.store.lastCommitted(); recorded > 0 {
		return recorded, nil
	}
	return n.store.LastIndex()
}
