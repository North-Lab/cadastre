// Package forward answers questions about names that Cadastre does not hold, by
// asking upstreams and remembering what they say.
package forward

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/North-Lab/cadastre/internal/wire"
)

const (
	cacheLimit = 128 << 20
	// Most clients give up after 5 seconds, so a later answer is of no use.
	answerTimeout  = 4500 * time.Millisecond
	attemptTimeout = 1500 * time.Millisecond
	// A failure is kept too, so that retries do not add to the trouble (RFC 9520).
	failureSeconds = 1
	// A lost packet is common enough to ask a silent upstream again.
	rounds = 2
	// While upstreams are silent, questions pile up. Each takes a goroutine and
	// maybe a socket, so there has to be a limit.
	maxWaiting = 4096
	logEvery   = time.Minute
)

// Answerer answers questions about names that are in no local zone.
type Answerer struct {
	// ctx ends when the node stops.
	ctx            context.Context
	upstreams      *upstreams
	log            *slog.Logger
	cache          *cache
	flights        singleflight.Group
	waiting        chan struct{}
	tooManyWaiting throttle
	noneAnswered   throttle
	answerTimeout  time.Duration
	attemptTimeout time.Duration
}

// New returns an Answerer that asks the servers in their order until ctx ends.
func New(ctx context.Context, servers func() []wire.Server, log *slog.Logger) *Answerer {
	return &Answerer{
		ctx: ctx, log: log, cache: newCache(cacheLimit), waiting: make(chan struct{}, maxWaiting),
		answerTimeout: answerTimeout, attemptTimeout: attemptTimeout,
		upstreams: &upstreams{ctx: ctx, servers: servers, log: log, checkTimeout: attemptTimeout, known: map[wire.Server]*upstream{}},
	}
}

// Enabled reports whether there is an upstream to ask.
func (a *Answerer) Enabled() bool { return len(a.upstreams.servers()) > 0 }

// Answer answers from the cache, or else asks the upstreams. Simultaneous
// identical questions share one query.
func (a *Answerer) Answer(q wire.Query) wire.Response {
	if response, ok := a.cached(q); ok {
		return response
	}
	if !q.RecursionDesired {
		return wire.Response{Code: wire.Refused}
	}
	failure := wire.Response{Code: wire.ServerFailure}
	select {
	case a.waiting <- struct{}{}:
		defer func() { <-a.waiting }()
	default:
		a.warn(&a.tooManyWaiting, "too many questions are waiting for upstreams")
		return failure
	}
	k := keyOf(q)
	response, err, _ := a.flights.Do(k.String(), func() (any, error) {
		// Another flight may have landed since this question looked.
		if response, ok := a.cached(q); ok {
			return response, nil
		}
		response, err := a.ask(q)
		if err != nil {
			a.cache.put(k, failure, failureSeconds)
		}
		return response, err
	})
	if err != nil {
		a.warn(&a.noneAnswered, "no upstream answered", "error", err)
		return failure
	}
	return response.(wire.Response)
}

func (a *Answerer) cached(q wire.Query) (wire.Response, bool) {
	k := keyOf(q)
	if response, ok := a.cache.get(k); ok {
		return response, true
	}
	return a.cache.get(k.forEveryType())
}

func (a *Answerer) keep(q wire.Query, response wire.Response, seconds uint32) {
	k := keyOf(q)
	if response.Code == wire.NameError && len(response.Answer) == 0 {
		k = k.forEveryType()
	}
	a.cache.put(k, response, seconds)
}

// ask tries each upstream in use in turn. If none answers, it tries those that
// are out of use, and then again those that were silent.
func (a *Answerer) ask(q wire.Query) (wire.Response, error) {
	ctx, cancel := context.WithTimeout(a.ctx, a.answerTimeout)
	defer cancel()
	failures := errors.New("asking every upstream failed")
	round, rest := a.upstreams.current()
	if len(round) == 0 {
		round, rest = rest, nil
	}
	for range rounds {
		var silent []*upstream
		for i, u := range round {
			response, seconds, err := a.exchange(ctx, a.share(ctx, len(round)-i+len(rest)), u, q)
			if err == nil {
				a.keep(q, response, seconds)
				return response, nil
			}
			failures = errors.Join(failures, fmt.Errorf("%s: %w", u.server, err))
			if ctx.Err() != nil {
				return wire.Response{}, failures
			}
			if errors.Is(err, context.DeadlineExceeded) {
				silent = append(silent, u)
			}
		}
		round, rest = append(rest, silent...), nil
	}
	return wire.Response{}, failures
}

// share gives each of the upstreams still to ask the same part of the time left.
func (a *Answerer) share(ctx context.Context, upstreams int) time.Duration {
	deadline, _ := ctx.Deadline()
	return min(a.attemptTimeout, time.Until(deadline)/time.Duration(upstreams))
}

func (a *Answerer) exchange(ctx context.Context, timeout time.Duration, u *upstream, q wire.Query) (wire.Response, uint32, error) {
	attempt, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	response, err := u.client.Exchange(attempt, q)
	if err != nil {
		if attempt.Err() != nil {
			err = attempt.Err()
		}
		if !errors.Is(err, wire.ErrUnusable) {
			a.upstreams.failed(u)
		}
		return wire.Response{}, 0, err
	}
	u.ignored.Store(0)
	if response.Code != wire.Success && response.Code != wire.NameError {
		return wire.Response{}, 0, fmt.Errorf("it answered %s", response.Code)
	}
	return relevant(q, response)
}

// warn logs a problem unless its throttle says that it was logged lately.
func (a *Answerer) warn(t *throttle, message string, attributes ...any) {
	if a.ctx.Err() == nil && t.allows(time.Now()) {
		a.log.Warn(message, attributes...)
	}
}

// throttle limits how often one problem is logged, because each client can
// cause many. Each problem needs its own, or one would hide another.
type throttle struct{ last atomic.Pointer[time.Time] }

func (t *throttle) allows(now time.Time) bool {
	last := t.last.Load()
	return (last == nil || now.Sub(*last) >= logEvery) && t.last.CompareAndSwap(last, &now)
}
