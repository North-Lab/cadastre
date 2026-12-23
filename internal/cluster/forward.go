package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hashicorp/raft"
)

var errUnseen = fmt.Errorf("%w: the change was made or refused, but this node only got a copy of the state after it; read the object again", ErrUnavailable)

// propose puts a change in the log, and returns what applying it gave on this node.
func (n *Node) propose(encoded []byte) (result, error) {
	applied, err := n.proposeAsLeader(encoded)
	if n.link == nil || !errors.Is(err, errNotLeader) {
		return applied, unavailable(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), forwardTimeout)
	defer cancel()
	defer n.state.progress.follow()()
	done, err := askLeader[committed](ctx, n, changePath, json.RawMessage(encoded))
	if err != nil {
		return result{}, err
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

// logAsLeader returns once the change is committed and applied here.
func (n *Node) logAsLeader(encoded []byte) (raft.ApplyFuture, error) {
	if n.raft.State() != raft.Leader {
		return nil, n.elsewhere()
	}
	future := n.raft.Apply(encoded, applyTimeout)
	if err := future.Error(); isNotLeader(err) {
		return nil, n.elsewhere()
	} else if err != nil {
		return nil, unavailable(err)
	}
	return future, nil
}

// changeForAnother puts the change of another node in the log. That node gets the
// result from its own state.
func (n *Node) changeForAnother(change json.RawMessage) (committed, error) {
	if n.raft.State() != raft.Leader {
		return committed{}, n.elsewhere()
	}
	if err := n.checkLoaded(); err != nil {
		return committed{}, err
	}
	if err := checkChangeForAnother(change); err != nil {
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
func checkChangeForAnother(change json.RawMessage) error {
	var entry logEntry
	if err := decode(bytes.NewReader(change), &entry); err != nil {
		return err
	}
	return entry.check()
}
