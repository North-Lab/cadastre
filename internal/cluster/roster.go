package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"

	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/sealed"
)

const authorityKeySecret = "cluster-ca-key"

var rosterKey = []byte("cadastre-roster")

// savedRoster is what a node keeps on disk about the others beside the log. After
// a start it needs this to let the leader connect, before it can know which
// changes in its log are committed.
type savedRoster struct {
	// Self is this node's number.
	Self uint64 `json:"self"`
	nodes.Roster
	// Addresses are where a node that has just joined finds the others. Later it
	// has them from Raft.
	Addresses []string `json:"addresses,omitempty"`
}

// readRoster returns nil if the cluster has never had an authority.
func readRoster(store *raftboltdb.BoltStore) (*savedRoster, error) {
	encoded, err := store.Get(rosterKey)
	if errors.Is(err, raftboltdb.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var saved savedRoster
	if err := json.Unmarshal(encoded, &saved); err != nil {
		return nil, fmt.Errorf("reading the nodes of the cluster: %w", err)
	}
	return &saved, nil
}

func (r *savedRoster) write(store *raftboltdb.BoltStore) error {
	encoded, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return store.Set(rosterKey, encoded)
}

func authorityKey(authority nodes.Authority, secrets *sealed.Box) ([]byte, error) {
	key, err := secrets.Open(authorityKeySecret, authority.SealedKey)
	if err != nil {
		return nil, fmt.Errorf("the key of the cluster's certificate authority: %w", err)
	}
	return key, nil
}

// forLink opens the authority's key, which fails with another encryption key.
func (r *savedRoster) forLink(id string, secrets *sealed.Box) (link.Roster, error) {
	key, err := authorityKey(r.Authority, secrets)
	if err != nil {
		return link.Roster{}, err
	}
	authority, err := link.ReadAuthority(r.Authority.Certificate, key)
	if err != nil {
		return link.Roster{}, err
	}
	all := map[link.Identity]bool{}
	for _, node := range r.Nodes {
		all[link.Identity{ID: node.ID, Number: node.Number}] = true
	}
	return link.Roster{Authority: authority, Self: link.Identity{ID: id, Number: r.Self}, Nodes: all, Revision: r.Revision}, nil
}

func (r *savedRoster) hasSelf() bool {
	_, ok := r.Numbered(r.Self)
	return ok
}

// nodesChanged follows the replicated state. After a start that first goes through
// older rosters again, and trusting one of those could shut the leader out.
func (n *Node) nodesChanged() {
	n.rosterLock.Lock()
	defer n.rosterLock.Unlock()
	latest := n.state.nodes.Roster()
	if latest.IsZero() || n.roster != nil && latest.Revision <= n.roster.Revision {
		return
	}
	changed := savedRoster{Roster: latest}
	if n.roster != nil {
		changed.Self, changed.Addresses = n.roster.Self, n.roster.Addresses
	} else if first, ok := latest.Named(string(n.id)); ok {
		changed.Self = first.Number
	}
	n.roster = &changed
	if err := changed.write(n.store); err != nil {
		n.log.Error("the nodes of the cluster could not be saved", "error", err)
	}
	if err := n.useRoster(); err != nil {
		n.log.Error("the node cannot connect to the others", "error", err)
	}
	if !changed.hasSelf() {
		n.markRemoved()
	}
}

func (n *Node) useRoster() error {
	if n.link == nil || n.roster == nil {
		return nil
	}
	roster, err := n.roster.forLink(string(n.id), n.secrets)
	if err != nil {
		return err
	}
	n.link.Update(roster)
	return nil
}

// addresses returns where the other nodes are, the leader first.
func (n *Node) addresses() []string {
	leader, _ := n.raft.LeaderWithID()
	all := []string{string(leader)}
	for _, server := range n.servers() {
		all = append(all, string(server.Address))
	}
	n.rosterLock.Lock()
	if n.roster != nil {
		all = append(all, n.roster.Addresses...)
	}
	n.rosterLock.Unlock()
	var others []string
	for _, address := range all {
		if address != "" && address != n.link.Address() && !slices.Contains(others, address) {
			others = append(others, address)
		}
	}
	return others
}

func (n *Node) servers() []raft.Server {
	configuration := n.raft.GetConfiguration()
	return configuration.Configuration().Servers
}

func (n *Node) markRemoved() {
	n.removedOnce.Do(func() {
		n.log.Error("this node was removed from the cluster")
		close(n.removed)
	})
}
