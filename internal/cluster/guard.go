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
	servers func() (serverLists, error)

	now func() time.Time

	mu sync.Mutex
	// term is the latest in which this node led, and began is when it first sent something
	// in it.
	term   uint64
	began  time.Time
	others map[raft.ServerID]nodeHealth
}

// nodeHealth is what the leader has seen of another node.
type nodeHealth struct {
	// answered is when it last answered, also in an earlier term.
	answered time.Time
	inTerm   storage
}

// storage is what became of the entries that a node was sent in this term.
type storage struct {
	// waitingSince is zero unless the node was sent entries and has not stored any since.
	waitingSince time.Time
	// refused is whether it could not store the last ones, as with a full disk.
	refused bool
}

// takesEntries counts a node that had no time to answer yet, or a leader that was just
// elected would take every other node for one that is gone.
func (h nodeHealth) takesEntries(now, termBegan time.Time) bool {
	heard := h.answered
	if heard.Before(termBegan) {
		heard = termBegan
	}
	hangs := !h.inTerm.waitingSince.IsZero() && now.Sub(h.inTerm.waitingSince) >= storesWithin
	return !h.inTerm.refused && !hangs && now.Sub(heard) < reachedFor
}

func newGuard(transport raftTransport, self raft.ServerID, servers func() (serverLists, error)) *guard {
	return &guard{raftTransport: transport, self: self, servers: servers, now: time.Now, others: map[raft.ServerID]nodeHealth{}}
}

func (g *guard) AppendEntries(id raft.ServerID, address raft.ServerAddress, request *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse) error {
	g.noteTerm(request.Term)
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
	p.guard.noteTerm(request.Term)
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
	if !hasServer(found.latest, id) {
		return errHeldBack
	}
	getsVote := hasVote(found.latest, id) && !hasVote(found.before, id)
	if getsVote && found.index > request.LeaderCommitIndex && g.enoughWithout(id, found.latest) {
		return errHeldBack
	}
	return nil
}

func isServers(entry *raft.Log) bool { return entry.Type == raft.LogConfiguration }

func hasServer(servers []raft.Server, id raft.ServerID) bool {
	return slices.ContainsFunc(servers, func(s raft.Server) bool { return s.ID == id })
}

func hasVote(servers []raft.Server, id raft.ServerID) bool {
	return slices.ContainsFunc(servers, func(s raft.Server) bool { return s.ID == id && s.Suffrage == raft.Voter })
}

func (g *guard) noteTerm(term uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if term > g.term {
		g.term, g.began = term, g.now()
		for id, h := range g.others {
			h.inTerm = storage{}
			g.others[id] = h
		}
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
		if server.ID != id && (server.ID == g.self || g.others[server.ID].takesEntries(g.now(), g.began)) {
			reached++
		}
	}
	return reached > voters/2
}

func (g *guard) noteRequest(id raft.ServerID, request *raft.AppendEntriesRequest) {
	g.mu.Lock()
	defer g.mu.Unlock()
	h := g.others[id]
	if len(request.Entries) == 0 || request.Term != g.term || !h.inTerm.waitingSince.IsZero() {
		return
	}
	h.inTerm.waitingSince = g.now()
	g.others[id] = h
}

func (g *guard) noteAnswer(id raft.ServerID, request *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse) {
	g.mu.Lock()
	defer g.mu.Unlock()
	h := g.others[id]
	h.answered = g.now()
	if len(request.Entries) > 0 && request.Term == g.term && response.Term <= request.Term {
		// With NoRetryBackoff, it only lacks earlier entries.
		h.inTerm.refused = !response.Success && !response.NoRetryBackoff
		if !h.inTerm.refused {
			h.inTerm.waitingSince = time.Time{}
		}
	}
	g.others[id] = h
}
