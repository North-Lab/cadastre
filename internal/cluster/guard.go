package cluster

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/raft"
)

const (
	// reachedFor is how long a node counts as reached after an answer, or after the leader's
	// term began. It gets a heartbeat at least five times in that time.
	reachedFor = time.Second
	// storesWithin is how long a node may take to store entries. One whose disk hangs still
	// answers heartbeats.
	storesWithin = 2 * time.Second
)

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

	now func() time.Time

	mu sync.Mutex
	// term is the latest in which this node led, and began is when it first sent something
	// in it.
	term  uint64
	began time.Time
	// answered is when each node last answered.
	answered map[raft.ServerID]time.Time
	// storing is since when a node was sent entries in this term without storing any.
	storing map[raft.ServerID]time.Time
	// refused has the nodes that could not store entries in this term, as with a full disk.
	refused map[raft.ServerID]bool
}

func newGuard(transport raftTransport, self raft.ServerID, servers func() (latestServers, error)) *guard {
	return &guard{raftTransport: transport, self: self, servers: servers, now: time.Now, answered: map[raft.ServerID]time.Time{}}
}

func (g *guard) AppendEntries(id raft.ServerID, address raft.ServerAddress, request *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse) error {
	if err := g.check(id, request); err != nil {
		return err
	}
	g.noteRequest(id, request)
	if err := g.raftTransport.AppendEntries(id, address, request, response); err != nil {
		return err
	}
	g.noteAnswer(id, request, response)
	return nil
}

func (g *guard) AppendEntriesPipeline(id raft.ServerID, address raft.ServerAddress) (raft.AppendPipeline, error) {
	pipeline, err := g.raftTransport.AppendEntriesPipeline(id, address)
	if err != nil {
		return nil, err
	}
	guarded := &guardedPipeline{
		AppendPipeline: pipeline, guard: g, id: id, answers: make(chan raft.AppendFuture), closed: make(chan struct{}),
	}
	go guarded.follow()
	return guarded, nil
}

type guardedPipeline struct {
	raft.AppendPipeline
	guard   *guard
	id      raft.ServerID
	answers chan raft.AppendFuture
	closed  chan struct{}
	once    sync.Once
}

func (p *guardedPipeline) AppendEntries(request *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse) (raft.AppendFuture, error) {
	if err := p.guard.check(p.id, request); err != nil {
		return nil, err
	}
	p.guard.noteRequest(p.id, request)
	return p.AppendPipeline.AppendEntries(request, response)
}

func (p *guardedPipeline) Consumer() <-chan raft.AppendFuture { return p.answers }

func (p *guardedPipeline) Close() error {
	p.once.Do(func() { close(p.closed) })
	return p.AppendPipeline.Close()
}

// follow passes the answers on, and ends the pipeline at the first one that is no success.
// Raft (1.8.0) reads no more of them then, and AppendEntries would block for ever if two
// more requests were under way. The node would get nothing until another one leads.
func (p *guardedPipeline) follow() {
	for {
		select {
		case answer := <-p.AppendPipeline.Consumer():
			if answer.Error() == nil {
				p.guard.noteAnswer(p.id, answer.Request(), answer.Response())
			}
			if answer.Error() != nil || !answer.Response().Success {
				p.AppendPipeline.Close()
			}
			select {
			case p.answers <- answer:
			case <-p.closed:
				return
			}
		case <-p.closed:
			return
		}
	}
}

func (g *guard) check(id raft.ServerID, request *raft.AppendEntriesRequest) error {
	g.follow(request.Term)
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
	if getsVote && found.index > request.LeaderCommitIndex && g.enoughWithout(id, found.latest) {
		return errHeldBack
	}
	return nil
}

func isServers(entry *raft.Log) bool { return entry.Type == raft.LogConfiguration }

func hasVote(servers []raft.Server, id raft.ServerID) bool {
	return slices.ContainsFunc(servers, func(s raft.Server) bool { return s.ID == id && s.Suffrage == raft.Voter })
}

func (g *guard) follow(term uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if term > g.term {
		g.term, g.began = term, g.now()
		g.storing, g.refused = map[raft.ServerID]time.Time{}, map[raft.ServerID]bool{}
	}
}

// enoughWithout reports whether the leader reaches enough voters to commit an entry
// without this one.
func (g *guard) enoughWithout(id raft.ServerID, servers []raft.Server) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	var voters, reached int
	for _, server := range servers {
		if server.Suffrage != raft.Voter {
			continue
		}
		voters++
		if server.ID != id && (server.ID == g.self || g.takesEntries(server.ID)) {
			reached++
		}
	}
	return reached > voters/2
}

// takesEntries needs g.mu. A node that had no time to answer yet counts, or a leader that
// was just elected would take every other node for one that is gone.
func (g *guard) takesEntries(id raft.ServerID) bool {
	heard := g.answered[id]
	if heard.Before(g.began) {
		heard = g.began
	}
	since, storing := g.storing[id]
	return !g.refused[id] && g.now().Sub(heard) < reachedFor && (!storing || g.now().Sub(since) < storesWithin)
}

func (g *guard) noteRequest(id raft.ServerID, request *raft.AppendEntriesRequest) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, storing := g.storing[id]; !storing && len(request.Entries) > 0 && request.Term == g.term {
		g.storing[id] = g.now()
	}
}

func (g *guard) noteAnswer(id raft.ServerID, request *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.answered[id] = g.now()
	if len(request.Entries) == 0 || request.Term != g.term || response.Term > request.Term {
		return
	}
	// With NoRetryBackoff, it only lacks earlier entries.
	g.refused[id] = !response.Success && !response.NoRetryBackoff
	if !g.refused[id] {
		delete(g.storing, id)
	}
}
