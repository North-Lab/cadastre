package cluster

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/raft"
)

// reachedFor is how long a node counts as reached after an answer. It gets a heartbeat
// at least five times in that time.
const reachedFor = time.Second

// errHeldBack is for Raft, which then tries again.
var errHeldBack = errors.New("the node must not get this change of the servers before the others")

type raftTransport interface {
	raft.Transport
	raft.WithPreVote
	raft.WithClose
}

// guard keeps the latest list of servers from a node that must not be the only other
// one to have it when the leader is lost (ADR 0019):
//   - from the node that it leaves out, for good;
//   - from the node that it gives a vote, until it is committed or cannot be without
//     that node.
//
// It looks at what is in the log, and not at what the leader is doing, so it also
// holds for a leader that lost its place and leads again.
type guard struct {
	raftTransport
	self    raft.ServerID
	servers func() (latestServers, error)

	mu sync.Mutex
	// answered is when each node last answered.
	answered map[raft.ServerID]time.Time
	// refused has the term in which a node last could not store entries, as with a full disk.
	refused map[raft.ServerID]uint64
}

func newGuard(transport raftTransport, self raft.ServerID, servers func() (latestServers, error)) *guard {
	return &guard{
		raftTransport: transport, self: self, servers: servers,
		answered: map[raft.ServerID]time.Time{}, refused: map[raft.ServerID]uint64{},
	}
}

func (g *guard) AppendEntries(id raft.ServerID, address raft.ServerAddress, request *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse) error {
	if err := g.check(id, request); err != nil {
		return err
	}
	err := g.raftTransport.AppendEntries(id, address, request, response)
	g.note(id, request, response, err)
	return err
}

func (g *guard) AppendEntriesPipeline(id raft.ServerID, address raft.ServerAddress) (raft.AppendPipeline, error) {
	pipeline, err := g.raftTransport.AppendEntriesPipeline(id, address)
	if err != nil {
		return nil, err
	}
	return guardedPipeline{pipeline, g, id}, nil
}

type guardedPipeline struct {
	raft.AppendPipeline
	guard *guard
	id    raft.ServerID
}

func (p guardedPipeline) AppendEntries(request *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse) (raft.AppendFuture, error) {
	if err := p.guard.check(p.id, request); err != nil {
		return nil, err
	}
	return p.AppendPipeline.AppendEntries(request, response)
}

func (g *guard) check(id raft.ServerID, request *raft.AppendEntriesRequest) error {
	if !slices.ContainsFunc(request.Entries, isServers) {
		return nil
	}
	found, err := g.servers()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(request.Entries, func(entry *raft.Log) bool { return entry.Index == found.index }) {
		return nil
	}
	if !slices.ContainsFunc(found.latest, func(s raft.Server) bool { return s.ID == id }) {
		return errHeldBack
	}
	getsVote := hasVote(found.latest, id) && !hasVote(found.before, id)
	if getsVote && found.index > request.LeaderCommitIndex && g.enoughWithout(id, found.latest, request.Term) {
		return errHeldBack
	}
	return nil
}

func isServers(entry *raft.Log) bool { return entry.Type == raft.LogConfiguration }

func hasVote(servers []raft.Server, id raft.ServerID) bool {
	return slices.ContainsFunc(servers, func(s raft.Server) bool { return s.ID == id && s.Suffrage == raft.Voter })
}

// enoughWithout reports whether the leader reaches enough voters to commit an entry
// without this one.
func (g *guard) enoughWithout(id raft.ServerID, servers []raft.Server, term uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	var voters, reached int
	for _, server := range servers {
		if server.Suffrage != raft.Voter {
			continue
		}
		voters++
		takes := time.Since(g.answered[server.ID]) < reachedFor && g.refused[server.ID] != term
		if server.ID != id && (server.ID == g.self || takes) {
			reached++
		}
	}
	return reached > voters/2
}

func (g *guard) note(id raft.ServerID, request *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		delete(g.answered, id)
		return
	}
	g.answered[id] = time.Now()
	switch {
	case len(request.Entries) == 0:
	case response.Success:
		delete(g.refused, id)
	case !response.NoRetryBackoff && response.Term <= request.Term:
		// With NoRetryBackoff, it only lacks earlier entries.
		g.refused[id] = request.Term
	}
}
