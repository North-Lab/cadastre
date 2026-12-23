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
	if n.raft.State() == raft.Leader || n.link == nil {
		future := n.raft.Apply(encoded, applyTimeout)
		err := future.Error()
		if err == nil {
			return future.Response().(result), nil
		}
		if !isNotLeader(err) || n.link == nil {
			return result{}, unavailable(err)
		}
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

// changeForAnother puts the change of another node in the log. That node gets the
// result from its own state.
func (n *Node) changeForAnother(change json.RawMessage) (committed, error) {
	if n.raft.State() != raft.Leader {
		return committed{}, n.elsewhere()
	}
	if err := n.state.unreadable(); err != nil {
		return committed{}, err
	}
	// A change that only a newer version can read would stop this node.
	if err := decode(bytes.NewReader(change), new(logEntry)); err != nil {
		return committed{}, errors.New("the leader's version of Cadastre cannot read the change: " + err.Error())
	}
	future := n.raft.Apply(change, applyTimeout)
	if err := future.Error(); isNotLeader(err) {
		return committed{}, n.elsewhere()
	} else if err != nil {
		return committed{}, err
	}
	return committed{future.Index()}, nil
}
