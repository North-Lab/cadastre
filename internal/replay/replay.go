package replay

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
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
func (d difference) values() string { return d.old.lasting() + " => " + d.new.lasting() }

type replayer struct {
	old, new wire.Client
	timeout  time.Duration
	turns    <-chan time.Time
}

// Run asks both servers every question. It fails if a server answers nothing at
// all, before it asks any of them, or if ctx ends.
func Run(ctx context.Context, servers Servers, questions []Question) (*Report, error) {
	turns := time.NewTicker(time.Second / time.Duration(servers.Rate))
	defer turns.Stop()
	r := replayer{
		old:     wire.NewClient(wire.Server{Address: servers.Old, Protocol: wire.Plain}),
		new:     wire.NewClient(wire.Server{Address: servers.New, Protocol: wire.Plain}),
		timeout: servers.Timeout,
		turns:   turns.C,
	}
	old, new := r.askBoth(ctx, Question{".", wire.TypeNS})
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
	old, new := r.askBoth(ctx, q)
	d := difference{q, compare(old, new), old, new}
	if d.cause == rotatingAddresses || d.cause.isAboutValues() {
		// Behind a CNAME in a zone of the server, only the target's own answer says
		// whether that is in such a zone too.
		d.old, d.new = r.withTargets(ctx, r.old, old, q.Type), r.withTargets(ctx, r.new, new, q.Type)
		d.cause = compare(d.old, d.new)
	}
	return d
}

// withTargets finds out which CNAMEs of an answer are the server's own, and whether
// the values behind them are. If it does not say, withTargets returns that failure
// instead, so that it is reported.
func (r *replayer) withTargets(ctx context.Context, server wire.Client, a answer, recordType wire.Type) answer {
	if len(a.ownAliases) == 0 {
		return a
	}
	last := len(a.aliases) - 1
	for i, alias := range a.aliases {
		// Behind a CNAME of someone else, only the end can be the server's own again.
		if i >= len(a.ownAliases) && i < last {
			continue
		}
		target := r.ask(ctx, Question{alias, recordType}, server)[0]
		switch {
		case target.err != nil || target.isError():
			target.target = alias
			return target
		case i == last:
			a.ownValues = target.authoritative
		case target.authoritative:
			a.ownAliases = a.aliases[:i+2]
		}
	}
	return a
}

func (r *replayer) waitForTurn(ctx context.Context) error {
	select {
	case <-r.turns:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ask asks the servers at the same time, and returns their answers in the same
// order. One that does not answer is asked again.
func (r *replayer) ask(ctx context.Context, q Question, servers ...wire.Client) []answer {
	answers := make([]answer, len(servers))
	unanswered := make([]int, len(servers))
	for i := range servers {
		unanswered[i] = i
	}
	for attempt := 0; attempt < attempts && len(unanswered) > 0; attempt++ {
		err := r.waitForTurn(ctx)
		var asking sync.WaitGroup
		for _, i := range unanswered {
			if err != nil {
				answers[i] = answer{err: err}
				continue
			}
			asking.Go(func() { answers[i] = r.askOne(ctx, servers[i], q) })
		}
		asking.Wait()
		unanswered = slices.DeleteFunc(unanswered, func(i int) bool { return answers[i].err == nil })
	}
	return answers
}

func (r *replayer) askBoth(ctx context.Context, q Question) (old, new answer) {
	answers := r.ask(ctx, q, r.old, r.new)
	return answers[0], answers[1]
}

func (r *replayer) askOne(ctx context.Context, server wire.Client, q Question) answer {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	response, err := server.Exchange(ctx, wire.Query{Name: q.Name, Type: q.Type, RecursionDesired: true})
	return answerOf(q, response, err)
}
