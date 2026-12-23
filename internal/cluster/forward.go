package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/nodes"
)

var errUnseen = fmt.Errorf("%w: the change was made or refused, but this node only got a copy of the state after it; read the object again", ErrUnavailable)

var errOutcomeUnknown = fmt.Errorf("%w: too few nodes answered during the change, which may have been made or not; read the object again", ErrUnavailable)

var errStalled = fmt.Errorf("%w: too few nodes take changes, because others are down or have a full disk", ErrUnavailable)

// proposal is an entry for the log, as the node that makes it sends it to the leader.
type proposal struct {
	Format int             `json:"format"`
	Entry  json.RawMessage `json:"entry"`
}

// newProposal writes the entry in the format that the cluster uses, as far as this node
// knows. Any version that can take part reads one from just before another one started.
func (n *Node) newProposal(entry logEntry) (proposal, error) {
	encoded, err := json.Marshal(entry)
	return proposal{n.state.nodes.Format().Number, encoded}, err
}

// propose puts a change in the log, and returns what applying it gave on this node.
// It waits for the end of an election, which it can because no node has begun with
// the change while there is no leader.
func (n *Node) propose(made proposal) (result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), forwardTimeout)
	defer cancel()
	for {
		if n.isCutOff() {
			return result{}, errNoLeader
		}
		applied, err := n.proposeOnce(ctx, made)
		if !errors.Is(err, errNoLeader) {
			return applied, err
		}
		select {
		case <-time.After(retryInterval):
		case <-ctx.Done():
			return result{}, err
		case <-n.running.Done():
			return result{}, err
		}
	}
}

func (n *Node) proposeOnce(ctx context.Context, made proposal) (result, error) {
	applied, err := n.proposeAsLeader(made)
	if n.link == nil || !errors.Is(err, errNotLeader) {
		return applied, unavailable(err)
	}
	defer n.state.progress.follow()()
	done, err := askLeader[committed](ctx, n, changePath, made)
	if err != nil {
		return result{}, unavailable(err)
	}
	if err := n.waitForChange(ctx, done.Index); err != nil {
		return result{}, fmt.Errorf("%w: the change was made or refused, but this node has not heard which: %w", ErrUnavailable, err)
	}
	applied, ok := n.state.progress.result(done.Index)
	if !ok {
		return result{}, errUnseen
	}
	return applied, nil
}

// proposeAsLeader fails with errNotLeader, and has done nothing, on any other node.
func (n *Node) proposeAsLeader(made proposal) (result, error) {
	future, err := n.logAsLeader(made)
	if err != nil {
		return result{}, err
	}
	return future.Response().(result), nil
}

// leadOrHandOver returns where to ask instead if this node does not lead the cluster. A
// leader whose disk is full starts to hand that over to another node.
func (n *Node) leadOrHandOver() error {
	if n.raft.State() != raft.Leader {
		return n.elsewhere()
	}
	if err := n.store.checkRoom(); err != nil {
		n.log.Warn("this node lets another one lead the cluster", "reason", err)
		handover := n.raft.LeadershipTransfer()
		go func() {
			if err := handover.Error(); err != nil && !isNotLeader(err) {
				n.log.Warn("no other node took over the lead of the cluster", "error", err)
			}
		}()
		return &leaderElsewhere{}
	}
	return nil
}

// serversChanged begins Raft's error for a change of the servers with a prevIndex that is
// no longer that of the latest one. Raft has no value for it.
const serversChanged = "configuration changed since "

// await returns what became of an entry. It gives errNotLeader if nothing did, because
// this node does not lead or no longer knows all changes of the servers. It gives
// errOutcomeUnknown if the node stopped leading before it could know, or after
// applyTimeout.
// Raft only limits how long an entry waits for its turn, and keeps its leader while
// the others answer, even if they have no room for the entry.
func (n *Node) await(entry raft.Future) error {
	done := make(chan error, 1)
	go func() { done <- entry.Error() }()
	select {
	case err := <-done:
		switch {
		case isNotLeader(err):
			return n.elsewhere()
		case errors.Is(err, raft.ErrLeadershipLost):
			return errOutcomeUnknown
		case err != nil && strings.HasPrefix(err.Error(), serversChanged):
			return n.elsewhere()
		}
		return err
	case <-time.After(applyTimeout):
	}
	n.stalled.Add(1)
	go func() {
		<-done
		n.stalled.Add(-1)
	}()
	return errOutcomeUnknown
}

// logAsLeader returns once the change is committed and applied here.
func (n *Node) logAsLeader(made proposal) (raft.ApplyFuture, error) {
	if err := n.leadOrHandOver(); err != nil {
		return nil, err
	}
	if n.stalled.Load() > 0 {
		return nil, errStalled
	}
	future := n.raft.ApplyLog(raft.Log{Data: made.Entry, Extensions: extensionsFor(made.Format)}, applyTimeout)
	if err := n.await(future); err != nil {
		return nil, err
	}
	return future, nil
}

// changeForAnother puts the change of another node in the log. That node gets the
// result from its own state.
func (n *Node) changeForAnother(change proposal) (committed, error) {
	if err := n.leadOrHandOver(); err != nil {
		return committed{}, err
	}
	if err := n.checkLoaded(); err != nil {
		return committed{}, err
	}
	if err := checkChangeForAnother(change, n.state.newest); err != nil {
		return committed{}, errors.New("the leader's version of Cadastre cannot read the change: " + err.Error())
	}
	future, err := n.logAsLeader(change)
	if err != nil {
		return committed{}, err
	}
	return committed{future.Index()}, nil
}

// checkChangeForAnother refuses a change that only a newer version can read, because
// it would stop this node.
func checkChangeForAnother(change proposal, newest int) error {
	if change.Format < nodes.First.Number || change.Format > newest {
		return fmt.Errorf("it is in format %d", change.Format)
	}
	var entry logEntry
	if err := decode(bytes.NewReader(change.Entry), &entry); err != nil {
		return err
	}
	if c := entry.Nodes; c != nil && (c.Operation == nodes.SayVersion || c.Operation == nodes.StartFormat) {
		return fmt.Errorf("only the leader itself makes the change %q", c.Operation)
	}
	return entry.check()
}
