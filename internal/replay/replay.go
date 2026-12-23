package replay

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/wire"
)

type Servers struct {
	Old, New netip.AddrPort
	// Rate is how many questions each server gets in a second at most.
	Rate    int
	Timeout time.Duration
}

const (
	// attempts allows for a lost packet.
	attempts = 2
	// workers only bounds how many slow answers are waited for at once.
	workers = 64
)

type difference struct {
	question Question
	cause    Cause
	old, new answer
}

// values is how a line of accepted differences names the values.
func (d difference) values() string { return d.old.String() + " => " + d.new.String() }

type replayer struct {
	old, new wire.Client
	timeout  time.Duration
	turns    <-chan time.Time
}

// Run asks both servers every question. It fails if a server answers nothing at
// all, before it asks any of them.
func Run(ctx context.Context, servers Servers, questions []Question) (*Report, error) {
	turns := time.NewTicker(time.Second / time.Duration(servers.Rate))
	defer turns.Stop()
	r := replayer{
		old:     wire.NewClient(wire.Server{Address: servers.Old, Protocol: wire.Plain}),
		new:     wire.NewClient(wire.Server{Address: servers.New, Protocol: wire.Plain}),
		timeout: servers.Timeout,
		turns:   turns.C,
	}
	old, new := r.ask(ctx, Question{".", wire.TypeNS})
	if old.err != nil {
		return nil, fmt.Errorf("the old server %s does not answer: %w", servers.Old, old.err)
	}
	if new.err != nil {
		return nil, fmt.Errorf("the new server %s does not answer: %w", servers.New, new.err)
	}

	differences := make([]difference, len(questions))
	next := make(chan int)
	var working sync.WaitGroup
	for range min(workers, len(questions)) {
		working.Go(func() {
			for i := range next {
				differences[i] = r.compare(ctx, questions[i])
			}
		})
	}
	for i := range questions {
		next <- i
	}
	close(next)
	working.Wait()
	return newReport(differences), nil
}

// compare asks again before it reports a difference, because an answer can
// change between two questions.
func (r *replayer) compare(ctx context.Context, q Question) difference {
	first := r.compareOnce(ctx, q)
	if first.cause == same || first.cause.isExpected() || first.old.err != nil || first.new.err != nil {
		return first
	}
	second := r.compareOnce(ctx, q)
	if second.cause == same {
		first.cause = goneWhenAsked
		return first
	}
	return second
}

func (r *replayer) compareOnce(ctx context.Context, q Question) difference {
	old, new := r.ask(ctx, q)
	d := difference{q, compare(old, new), old, new}
	if d.cause != rotatingAddresses {
		return d
	}
	// Behind a CNAME in a zone of the server, only the target's own answer says
	// whether that is in such a zone too.
	if r.hasLocalTarget(ctx, r.old, old, q.Type) || r.hasLocalTarget(ctx, r.new, new, q.Type) {
		d.cause = DifferentLocalAnswer
	}
	return d
}

func (r *replayer) hasLocalTarget(ctx context.Context, server wire.Client, a answer, recordType wire.Type) bool {
	if !a.authoritative || len(a.aliases) == 0 {
		return false
	}
	<-r.turns
	return r.askOne(ctx, server, Question{a.aliases[len(a.aliases)-1], recordType}).authoritative
}

// ask asks both servers at the same time. One that does not answer is asked
// again.
func (r *replayer) ask(ctx context.Context, q Question) (old, new answer) {
	var asking sync.WaitGroup
	for attempt := range attempts {
		<-r.turns
		if attempt == 0 || old.err != nil {
			asking.Go(func() { old = r.askOne(ctx, r.old, q) })
		}
		if attempt == 0 || new.err != nil {
			asking.Go(func() { new = r.askOne(ctx, r.new, q) })
		}
		asking.Wait()
		if old.err == nil && new.err == nil {
			break
		}
	}
	return old, new
}

func (r *replayer) askOne(ctx context.Context, server wire.Client, q Question) answer {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	response, err := server.Exchange(ctx, wire.Query{Name: q.Name, Type: q.Type, RecursionDesired: true})
	return answerOf(q, response, err)
}
