package cluster

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/problem"
)

const (
	watchInterval = 2 * time.Second
	// removeTimeout includes the election of another leader.
	removeTimeout = 20 * time.Second
	retryInterval = 200 * time.Millisecond
)

// NodeState is how far a node has come with joining.
type NodeState string

const (
	// Joined nodes have used their token, and have not started since.
	Joined     NodeState = "joined"
	CatchingUp NodeState = "catching-up"
	Active     NodeState = "active"
)

// NodeInfo is a node as another one sees it.
type NodeInfo struct {
	ID string
	// Address is empty for a node that has not started since it joined, or that
	// has no address for others.
	Address string
	State   NodeState
}

// Nodes lists the nodes of the cluster, as this node knows them.
func (n *Node) Nodes() ([]NodeInfo, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	var all []NodeInfo
	servers := n.servers()
	for _, server := range servers {
		info := NodeInfo{ID: string(server.ID), Address: string(server.Address), State: Active}
		if server.Suffrage != raft.Voter {
			info.State = CatchingUp
		}
		if _, err := netip.ParseAddrPort(info.Address); err != nil {
			info.Address = ""
		}
		all = append(all, info)
	}
	for _, node := range n.state.nodes.Roster().Nodes {
		if !slices.ContainsFunc(all, func(i NodeInfo) bool { return i.ID == node.ID }) {
			all = append(all, NodeInfo{ID: node.ID, State: Joined})
		}
	}
	slices.SortFunc(all, func(a, b NodeInfo) int { return strings.Compare(a.ID, b.ID) })
	return all, nil
}

// JoinTokens lists the join tokens that still work.
func (n *Node) JoinTokens() ([]nodes.JoinToken, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	return n.state.nodes.JoinTokens(n.now()), nil
}

// CreateJoinToken returns a new token and its value. The first one also gives the
// cluster its certificate authority.
func (n *Node) CreateJoinToken(origin audit.Origin, validFor time.Duration) (nodes.JoinToken, string, error) {
	if n.link == nil {
		return nodes.JoinToken{}, "", problem.New(problem.Conflict, "", "other nodes cannot reach this one, because its bootstrap file has no cluster.address")
	}
	if err := n.checkLoaded(); err != nil {
		return nodes.JoinToken{}, "", err
	}
	if n.state.nodes.Roster().IsZero() {
		if err := n.createAuthority(origin); err != nil {
			return nodes.JoinToken{}, "", err
		}
	}
	value := nodes.NewTokenValue(n.state.nodes.Roster().Authority.Certificate)
	token := nodes.JoinToken{ID: NewID(), Hash: access.Hash(value), ExpiresAt: n.now().Add(validFor).UTC().Truncate(time.Second)}
	_, err := n.changeNodes(origin, nodes.Change{Operation: nodes.CreateJoinToken, Token: &token})
	return token, value, err
}

func (n *Node) createAuthority(origin audit.Origin) error {
	certificate, key, err := link.NewAuthority()
	if err != nil {
		return err
	}
	_, err = n.changeNodes(origin, nodes.Change{
		Operation: nodes.CreateAuthority,
		Authority: &nodes.Authority{Certificate: certificate, SealedKey: n.secrets.Seal(authorityKeySecret, key)},
		Node:      &nodes.Node{ID: string(n.id)},
	})
	return err
}

func (n *Node) DeleteJoinToken(origin audit.Origin, id string) error {
	_, err := n.changeNodes(origin, nodes.Change{Operation: nodes.DeleteJoinToken, Token: &nodes.JoinToken{ID: id}})
	return err
}

func (n *Node) changeNodes(origin audit.Origin, change nodes.Change) (nodes.Change, error) {
	if err := change.Check(); err != nil {
		return nodes.Change{}, err
	}
	return apply[nodes.Change](n, logEntry{Origin: origin, Nodes: &change})
}

// RemoveNode takes a node out of the cluster. That node then stops, and needs a
// new token to come back.
func (n *Node) RemoveNode(ctx context.Context, origin audit.Origin, id string) error {
	if err := n.checkTakesChanges(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, removeTimeout)
	defer cancel()
	for {
		if n.isCutOff() {
			return errNoLeader
		}
		index, err := n.removeAsLeader(ctx, origin, id)
		if errors.Is(err, errNotLeader) && n.link != nil {
			var done committed
			done, err = askLeader[committed](ctx, n, removePath, removal{origin, id})
			index = done.Index
		}
		switch {
		case err == nil && id != string(n.id):
			return unavailable(n.waitForLog(ctx, index))
		case err == nil:
			// The others may have stopped talking to this node before it heard.
			n.markRemoved()
			return nil
		case !errors.Is(err, errNotLeader) && !errors.Is(err, errNoLeader):
			return unavailable(err)
		}
		// The leader gives up its place before it is removed.
		select {
		case <-time.After(retryInterval):
		case <-ctx.Done():
			return errNoLeader
		}
	}
}

func (n *Node) removeAsLeader(ctx context.Context, origin audit.Origin, id string) (index uint64, err error) {
	if err := n.checkLeads(); err != nil {
		return 0, err
	}
	if err := n.checkLoaded(); err != nil {
		return 0, err
	}
	// Two removals at once could each count on the vote of the node that the other removes.
	n.taking.Lock()
	defer n.taking.Unlock()
	// A leader that was just elected can lack the latest changes to the roster.
	if err := n.await(n.raft.Barrier(applyTimeout)); isNotLeader(err) {
		return 0, n.elsewhere()
	} else if err != nil {
		return 0, err
	}
	term := n.raft.CurrentTerm()
	roster := n.state.nodes.Roster()
	_, listed := roster.Named(id)
	switch {
	case !listed && !n.hasServer(id):
		return 0, nodes.NotFound(id)
	case len(roster.Nodes) <= 1 && (listed || roster.IsZero()):
		return 0, nodes.ErrOnlyNode
	}
	if err := n.checkQuorumWithout(ctx, id); err != nil {
		return 0, err
	}
	// Another leader can have removed a node during the check.
	if n.raft.CurrentTerm() != term {
		return 0, n.elsewhere()
	}
	if id == string(n.id) {
		if err := n.raft.LeadershipTransfer().Error(); err != nil {
			return 0, err
		}
		return 0, &leaderElsewhere{}
	}
	// First out of Raft, where the node could still be needed for the quorum, and only
	// then off the roster. The other way around, a leader that stops in between could
	// need the vote of a node that nobody talks to any more. This way the removal can
	// just be asked for again.
	if err := n.dropServer(raft.ServerID(id)); isNotLeader(err) {
		return 0, n.elsewhere()
	} else if err != nil {
		return 0, err
	}
	if !listed {
		// Another leader took it off the roster while this one let it take part.
		return n.raft.AppliedIndex(), nil
	}
	change := nodes.Change{Operation: nodes.RemoveNode, Node: &nodes.Node{ID: id}}
	// Only here, because another leader may be letting the node take part again.
	if _, err := n.commitWith(logEntry{Origin: origin, Nodes: &change}, n.proposeAsLeader); err != nil {
		return 0, err
	}
	return n.raft.AppliedIndex(), nil
}

// checkQuorumWithout refuses a removal after which too few nodes would be left to
// make changes. Nothing could undo that.
func (n *Node) checkQuorumWithout(ctx context.Context, id string) error {
	var reached, voters int
	var mu sync.Mutex
	var pings sync.WaitGroup
	for _, server := range n.servers() {
		if server.Suffrage != raft.Voter || string(server.ID) == id {
			continue
		}
		voters++
		pings.Go(func() {
			if server.ID != n.id {
				ctx, cancel := context.WithTimeout(ctx, pingTimeout)
				defer cancel()
				if _, err := post[struct{}](ctx, n.requester, string(server.Address), pingPath, struct{}{}); err != nil {
					return
				}
			}
			mu.Lock()
			defer mu.Unlock()
			reached++
		})
	}
	pings.Wait()
	if reached < voters/2+1 {
		return problem.New(problem.Conflict, "", "without this node, too few of the others can be reached and have room on their disk to make changes; put that right or remove another node first")
	}
	return nil
}

func (n *Node) hasServer(id string) bool {
	return slices.ContainsFunc(n.servers(), func(s raft.Server) bool { return string(s.ID) == id })
}

func (n *Node) dropServer(id raft.ServerID) error {
	if !n.hasServer(string(id)) {
		return nil
	}
	return n.await(n.raft.RemoveServer(id, 0, applyTimeout))
}

// attend lets a node of the cluster take part. It gets a vote only once it has
// caught up, because the others could not make changes without it from then on.
func (n *Node) attend(from link.Identity, asked attendance) (attended, error) {
	if err := n.checkLeads(); err != nil {
		return attended{}, err
	}
	if err := n.checkLoaded(); err != nil {
		return attended{}, err
	}
	if _, err := netip.ParseAddrPort(asked.Address); err != nil {
		return attended{}, err
	}
	n.taking.Lock()
	defer n.taking.Unlock()
	voting, err := n.takeIn(from, raft.ServerAddress(asked.Address), asked.CaughtUp)
	if err == nil {
		err = n.await(n.raft.Barrier(applyTimeout))
	}
	if isNotLeader(err) {
		return attended{}, n.elsewhere()
	}
	return attended{n.raft.AppliedIndex(), voting}, err
}

// takeIn makes a node on the roster part of Raft. n.taking keeps this leader from
// taking it off in the meantime.
func (n *Node) takeIn(from link.Identity, address raft.ServerAddress, caughtUp bool) (voting bool, err error) {
	if err := n.await(n.raft.Barrier(applyTimeout)); err != nil {
		return false, err
	}
	if node, ok := n.state.nodes.Roster().Numbered(from.Number); !ok || node.ID != from.ID {
		return false, ErrRemoved
	}
	id, servers := raft.ServerID(from.ID), n.servers()
	i := slices.IndexFunc(servers, func(s raft.Server) bool { return s.ID == id })
	voting = i >= 0 && servers[i].Suffrage == raft.Voter
	switch {
	case !voting && caughtUp:
		return true, n.await(n.raft.AddVoter(id, address, 0, applyTimeout))
	case i < 0 || servers[i].Address != address:
		// This keeps the vote of a node that has one.
		return voting, n.await(n.raft.AddNonvoter(id, address, 0, applyTimeout))
	}
	return voting, nil
}

// catchUp returns once this node has every change that the leader had when it was
// asked, and a vote.
func (n *Node) catchUp(ctx context.Context) error {
	voting, err := n.attendAndWait(ctx, false)
	if err != nil || voting {
		return err
	}
	_, err = n.attendAndWait(ctx, true)
	return err
}

// attendAndWait asks the leader to let this node take part, with a vote if it has
// caught up. It returns once the node has every change from before the answer.
func (n *Node) attendAndWait(ctx context.Context, caughtUp bool) (voting bool, err error) {
	found, err := askLeader[attended](ctx, n, attendPath, attendance{n.link.Address(), caughtUp})
	if err != nil {
		return false, err
	}
	if err := n.waitForLog(ctx, found.Index); err != nil {
		return false, err
	}
	return found.Voting, n.state.unreadable()
}

// watch finds out whether this node was removed while it could not hear of it.
func (n *Node) watch(ctx context.Context) {
	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
		if _, leader := n.raft.LeaderWithID(); leader == "" {
			n.askWhetherRemoved(ctx)
		}
	}
}

func (n *Node) askWhetherRemoved(ctx context.Context) {
	for _, address := range n.addresses() {
		ctx, cancel := context.WithTimeout(ctx, pingTimeout)
		_, err := post[struct{}](ctx, n.requester, address, pingPath, struct{}{})
		cancel()
		if errors.Is(err, ErrRemoved) {
			n.markRemoved()
			return
		}
	}
}

// admit lets the node join that sent a token.
func (n *Node) admit(r *http.Request, asked joinRequest) (joinAnswer, error) {
	if err := n.checkLoaded(); err != nil {
		return joinAnswer{}, err
	}
	token, err := n.state.nodes.UsableToken(asked.Token, n.now())
	if err != nil {
		return joinAnswer{}, err
	}
	if proof, err := n.secrets.Open(joinProof, asked.Proof); err != nil || string(proof) != asked.Token {
		return joinAnswer{}, problem.New(problem.Conflict, "", "the encryption key of the new node is not that of the cluster")
	}
	servers := n.servers()
	if n.hasServer(asked.NodeID) {
		return joinAnswer{}, nodes.AlreadyExists(asked.NodeID)
	}
	client, _ := netip.ParseAddrPort(r.RemoteAddr)
	change := nodes.Change{Operation: nodes.JoinNode, Node: &nodes.Node{ID: asked.NodeID}, Token: &nodes.JoinToken{Hash: token.Hash}}
	applied, err := n.changeNodes(audit.Origin{
		Writer: joinTokenWriter(token), Route: audit.Join, Client: client.Addr().Unmap().String(),
	}, change)
	if err != nil {
		return joinAnswer{}, err
	}
	joined := savedRoster{Self: applied.Node.Number, Roster: n.state.nodes.Roster()}
	for _, server := range servers {
		joined.Addresses = append(joined.Addresses, string(server.Address))
	}
	n.log.Info("a node joined the cluster", "joined", asked.NodeID)
	return joinAnswer{joined}, nil
}
