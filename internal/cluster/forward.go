package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hashicorp/raft"
)

var errUnseen = fmt.Errorf("%w: the change was made or refused, but this node only got a copy of the state after it; read the object again", ErrUnavailable)

var errOutcomeUnknown = fmt.Errorf("%w: the leader lost its quorum during the change, which may have been made or not; read the object again", ErrUnavailable)

// propose puts a change in the log, and returns what applying it gave on this node.
// It waits for the end of an election, which it can because no node has begun with
// the change while there is no leader.
func (n *Node) propose(encoded []byte) (result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), forwardTimeout)
	defer cancel()
	for {
		applied, err := n.proposeOnce(ctx, encoded)
		if !errors.Is(err, errNoLeader) || n.leaderless() >= leaderPatience {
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

func (n *Node) proposeOnce(ctx context.Context, encoded []byte) (result, error) {
	applied, err := n.proposeAsLeader(encoded)
	if n.link == nil || !errors.Is(err, errNotLeader) {
		return applied, unavailable(err)
	}
	defer n.state.progress.follow()()
	done, err := askLeader[committed](ctx, n, changePath, json.RawMessage(encoded))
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
func (n *Node) proposeAsLeader(encoded []byte) (result, error) {
	future, err := n.logAsLeader(encoded)
	if err != nil {
		return result{}, err
	}
	return future.Response().(result), nil
}

// checkLeads returns where to ask instead if this node does not lead the cluster. A
// leader whose disk is full passes that on to another node.
func (n *Node) checkLeads() error {
	if n.raft.State() != raft.Leader {
		return n.elsewhere()
	}
	if err := n.store.checkRoom(); err != nil {
		n.log.Warn("this node lets another one lead the cluster", "reason", err)
		n.raft.LeadershipTransfer()
		return &leaderElsewhere{}
	}
	return nil
}

// logAsLeader returns once the change is committed and applied here.
func (n *Node) logAsLeader(encoded []byte) (raft.ApplyFuture, error) {
	if err := n.checkLeads(); err != nil {
		return nil, err
	}
	future := n.raft.Apply(encoded, applyTimeout)
	if err := future.Error(); isNotLeader(err) {
		return nil, n.elsewhere()
	} else if errors.Is(err, raft.ErrLeadershipLost) {
		return nil, errOutcomeUnknown
	} else if err != nil {
		return nil, unavailable(err)
	}
	return future, nil
}

// changeForAnother puts the change of another node in the log. That node gets the
// result from its own state.
func (n *Node) changeForAnother(change json.RawMessage) (committed, error) {
	if err := n.checkLeads(); err != nil {
		return committed{}, err
	}
	if err := n.checkLoaded(); err != nil {
		return committed{}, err
	}
	// A change that only a newer version can read would stop this node.
	var entry logEntry
	err := decode(bytes.NewReader(change), &entry)
	if err == nil {
		err = entry.check()
	}
	if err != nil {
		return committed{}, errors.New("the leader's version of Cadastre cannot read the change: " + err.Error())
	}
	future, err := n.logAsLeader(change)
	if err != nil {
		return committed{}, err
	}
	return committed{future.Index()}, nil
}
