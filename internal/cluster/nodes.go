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
	hearTimeout   = 5 * time.Second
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
	// Reads is what the node said about its version, or zero.
	Reads nodes.Reads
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
	roster := n.state.nodes.Roster()
	for _, node := range roster.Nodes {
		i := slices.IndexFunc(all, func(i NodeInfo) bool { return i.ID == node.ID })
		if i < 0 {
			i, all = len(all), append(all, NodeInfo{ID: node.ID, State: Joined})
		}
		all[i].Reads = node.Reads
	}
	if roster.IsZero() && len(all) == 1 {
		all[0].Reads = *n.version.Load()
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
		Node:      &nodes.Node{ID: string(n.id), Reads: *n.version.Load()},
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

// step is a place between two steps of taking a node in or out, where a test can act.
type step string

const (
	beforeHearing  step = "before hearing"
	beforeAdding   step = "before adding"
	beforeDropping step = "before dropping"
	beforeStriking step = "before striking"
)

func (n *Node) comeTo(s step) {
	if n.between != nil {
		n.between(s)
	}
}

// RemoveNode takes a node out of the cluster. That node then stops, and needs a
// new token to come back.
func (n *Node) RemoveNode(ctx context.Context, origin audit.Origin, id string) error {
	if err := n.checkTakesChanges(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, removeTimeout)
	defer cancel()
	asked := removal{Origin: origin, NodeID: id, Number: n.numberOf(ctx, id)}
	for {
		if n.isCutOff() {
			return errNoLeader
		}
		index, err := n.removeOnce(ctx, asked)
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

// numberOf returns the number of the node that has the ID now, or 0 if none on the roster
// has it. Without a leader, that is as far as this node has heard.
func (n *Node) numberOf(ctx context.Context, id string) uint64 {
	before, _ := n.state.nodes.Roster().Named(id)
	n.comeTo(beforeHearing)
	if n.isCutOff() || n.hearOfAll(ctx) != nil {
		return before.Number
	}
	now, _ := n.state.nodes.Roster().Named(id)
	return now.Number
}

// hearOfAll returns once this node has every change that is committed now.
func (n *Node) hearOfAll(ctx context.Context) error {
	_, err := n.committedAsLeader()
	if !errors.Is(err, errNotLeader) || n.link == nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, hearTimeout)
	defer cancel()
	found, err := askLeader[committed](ctx, n, committedPath, struct{}{})
	if err != nil {
		return err
	}
	return n.waitForLog(ctx, found.Index)
}

// committedAsLeader returns how far the log is committed. Unlike attend, it takes nobody in.
func (n *Node) committedAsLeader() (committed, error) {
	if err := n.leadOrHandOver(); err != nil {
		return committed{}, err
	}
	if err := n.await(n.raft.Barrier(applyTimeout)); err != nil {
		return committed{}, err
	}
	return committed{n.raft.AppliedIndex()}, nil
}

func (n *Node) removeOnce(ctx context.Context, asked removal) (index uint64, err error) {
	index, err = n.removeAsLeader(ctx, asked)
	if errors.Is(err, errNotLeader) && n.link != nil {
		var done committed
		done, err = askLeader[committed](ctx, n, removePath, asked)
		index = done.Index
	}
	return index, err
}

func (n *Node) removeAsLeader(ctx context.Context, asked removal) (index uint64, err error) {
	if err := n.leadOrHandOver(); err != nil {
		return 0, err
	}
	if err := n.checkLoaded(); err != nil {
		return 0, err
	}
	// Two removals at once could each count on the vote of the node that the other removes.
	n.taking.Lock()
	defer n.taking.Unlock()
	term := n.raft.CurrentTerm()
	// A leader that was just elected can lack the latest changes to the roster. This also
	// keeps it from handing over to a node that is gone: Raft picks the one with the most
	// of the log, and one that is gone lacks this entry.
	if err := n.await(n.raft.Barrier(applyTimeout)); err != nil {
		return 0, err
	}
	if _, err := n.checkRemoval(asked); err != nil {
		return 0, err
	}
	if asked.NodeID == string(n.id) {
		return 0, n.handOverToLeave(ctx)
	}
	return n.removeOther(ctx, asked, term)
}

// handOverToLeave lets another node lead, which can then remove this one. It never
// returns nil. It needs n.taking.
func (n *Node) handOverToLeave(ctx context.Context) error {
	if err := n.checkQuorumWithout(ctx, string(n.id)); err != nil {
		return err
	}
	if err := n.raft.LeadershipTransfer().Error(); err != nil && !isNotLeader(err) {
		return err
	}
	return &leaderElsewhere{}
}

// removeOther needs n.taking. The removal counts only in the term, in which this node led
// before its first check.
func (n *Node) removeOther(ctx context.Context, asked removal, term uint64) (index uint64, err error) {
	fence, err := n.fence()
	if err != nil {
		return 0, err
	}
	listed, err := n.checkRemoval(asked)
	if err != nil {
		return 0, err
	}
	id := asked.NodeID
	if err := n.checkQuorumWithout(ctx, id); err != nil {
		return 0, err
	}
	if n.raft.CurrentTerm() != term {
		return 0, n.elsewhere()
	}
	n.comeTo(beforeDropping)
	// First out of Raft, where the node could still be needed for the quorum, and only
	// then off the roster. The other way around, a leader that stops in between could
	// need the vote of a node that nobody talks to any more. This way the removal can
	// just be asked for again.
	if err := n.dropServer(raft.ServerID(id), fence); err != nil {
		return 0, err
	}
	if !listed {
		// Another leader took it off the roster while this one let it take part.
		return n.raft.AppliedIndex(), nil
	}
	n.comeTo(beforeStriking)
	change := nodes.Change{Operation: nodes.RemoveNode, Node: &nodes.Node{ID: id}, Term: term}
	// Only here, because another leader may be letting the node take part again.
	_, err = n.commitWith(logEntry{Origin: asked.Origin, Nodes: &change}, n.proposeAsLeader)
	if errors.Is(err, nodes.ErrOtherTerm) {
		return 0, n.elsewhere()
	}
	if err != nil {
		return 0, err
	}
	return n.raft.AppliedIndex(), nil
}

// checkRemoval reports whether the roster has the node that is to go. One that only Raft
// has can be removed too.
func (n *Node) checkRemoval(asked removal) (listed bool, err error) {
	roster := n.state.nodes.Roster()
	node, listed := roster.Named(asked.NodeID)
	switch {
	case !listed && !n.hasServer(asked.NodeID):
		return false, nodes.NotFound(asked.NodeID)
	case listed && node.Number != asked.Number:
		return true, nodes.JoinedAgain(asked.NodeID)
	case len(roster.Nodes) <= 1 && (listed || roster.IsZero()):
		return listed, nodes.ErrOnlyNode
	}
	return listed, nil
}

// fence writes the servers that Raft has once more, and returns the index of that entry.
// Raft refuses a change with this index as its prevIndex if there was another one in the
// meantime, which can only be from another leader. Like after a Barrier, everything
// before the entry is applied here.
func (n *Node) fence() (index uint64, err error) {
	servers := n.servers()
	i := slices.IndexFunc(servers, func(s raft.Server) bool { return s.ID == n.id })
	if i < 0 {
		return 0, n.elsewhere()
	}
	address := servers[i].Address
	if n.link != nil {
		// It can have a new one, which announceAddress is about to write.
		address = raft.ServerAddress(n.link.Address())
	}
	written := n.raft.AddVoter(n.id, address, 0, applyTimeout)
	if err := n.await(written); err != nil {
		return 0, err
	}
	return written.Index(), nil
}

// checkQuorumWithout refuses a removal after which too few nodes would be left to
// make changes. Nothing could undo that.
func (n *Node) checkQuorumWithout(ctx context.Context, id string) error {
	if reached, voters := n.reachOthers(ctx, id); reached < voters/2+1 {
		return problem.New(problem.Conflict, "", "without this node, too few of the others can be reached and have room on their disk to make changes; put that right or remove another node first")
	}
	return nil
}

// reachOthers returns how many voters there are without this one, and how many of them can
// be reached and have room on their disk.
func (n *Node) reachOthers(ctx context.Context, id string) (reached, voters int) {
	var mu sync.Mutex
	var pings sync.WaitGroup
	for _, server := range n.servers() {
		if server.Suffrage != raft.Voter || string(server.ID) == id {
			continue
		}
		voters++
		pings.Go(func() {
			if server.ID != n.id {
				if _, err := n.ping(ctx, string(server.Address)); err != nil {
					return
				}
			}
			mu.Lock()
			defer mu.Unlock()
			reached++
		})
	}
	pings.Wait()
	return reached, voters
}

// ping fails if the node cannot be reached or has no room on its disk.
func (n *Node) ping(ctx context.Context, address string) (pong, error) {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	return post[pong](ctx, n.requester, address, pingPath, struct{}{})
}

func (n *Node) hasServer(id string) bool {
	return hasServer(n.servers(), raft.ServerID(id))
}

func (n *Node) dropServer(id raft.ServerID, fence uint64) error {
	if !n.hasServer(string(id)) {
		return nil
	}
	return n.await(n.raft.RemoveServer(id, fence, applyTimeout))
}

// attend lets a node of the cluster take part. It gets a vote only once it has
// caught up, because the others could not make changes without it from then on.
func (n *Node) attend(from link.Identity, asked attendance) (attended, error) {
	if err := n.leadOrHandOver(); err != nil {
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
	voting, err := n.takeIn(from, asked)
	if err == nil {
		err = n.await(n.raft.Barrier(applyTimeout))
	}
	return attended{n.raft.AppliedIndex(), voting}, err
}

// takeIn makes a node on the roster part of Raft. n.taking keeps this leader from
// taking it off in the meantime, and the fence keeps another one from it.
func (n *Node) takeIn(from link.Identity, asked attendance) (voting bool, err error) {
	if err := n.await(n.raft.Barrier(applyTimeout)); err != nil {
		return false, err
	}
	if err := n.hearVersion(from, asked.Reads); err != nil {
		return false, err
	}
	address, caughtUp := raft.ServerAddress(asked.Address), asked.CaughtUp
	voting, takesPart, err := n.partOf(from, address)
	if err != nil || takesPart && (voting || !caughtUp) {
		return voting, err
	}
	fence, err := n.fence()
	if err != nil {
		return false, err
	}
	if voting, _, err = n.partOf(from, address); err != nil {
		return false, err
	}
	n.comeTo(beforeAdding)
	id := raft.ServerID(from.ID)
	if caughtUp {
		return true, n.await(n.raft.AddVoter(id, address, fence, applyTimeout))
	}
	// This keeps the vote of a node that has one.
	return voting, n.await(n.raft.AddNonvoter(id, address, fence, applyTimeout))
}

// partOf returns what part a node on the roster has in Raft. It takes part once Raft has
// it with this address.
func (n *Node) partOf(from link.Identity, address raft.ServerAddress) (voting, takesPart bool, err error) {
	if node, ok := n.state.nodes.Roster().Numbered(from.Number); !ok || node.ID != from.ID {
		return false, false, ErrRemoved
	}
	servers, id := n.servers(), raft.ServerID(from.ID)
	takesPart = slices.ContainsFunc(servers, func(s raft.Server) bool { return s.ID == id && s.Address == address })
	return hasVote(servers, id), takesPart, nil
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
	found, err := askLeader[attended](ctx, n, attendPath, attendance{n.link.Address(), caughtUp, *n.version.Load()})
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
		_, err := n.ping(ctx, address)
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
	change := nodes.Change{Operation: nodes.JoinNode, Node: &nodes.Node{ID: asked.NodeID, Reads: asked.Reads}, Token: &nodes.JoinToken{Hash: token.Hash}}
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
