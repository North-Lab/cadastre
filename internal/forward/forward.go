// Package forward answers questions about names that Cadastre does not hold: the
// last two steps of ADR 0007. It answers special names that no forwarding rule
// covers itself. For the others it asks upstreams and remembers what they say.
package forward

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/logs"
	"github.com/North-Lab/cadastre/internal/special"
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
	// These are the values that RFC 8767, sections 4 and 5, recommends for the TTL
	// of a stale answer, for how long a client waits before it gets one, and for
	// how long a failed refresh is not tried again.
	staleTTL     = 30
	patience     = 1800 * time.Millisecond
	recheckDelay = 30 * time.Second
)

// Settings say which upstreams to ask. They can change at any time.
type Settings interface {
	// Route returns the upstreams to ask for a name in their order, and the domain
	// of the forwarding rule that chose them, or "" without one.
	Route(name wire.Name) (domain wire.Name, servers []wire.NamedServer)
	// HasRuleIn reports whether there is a forwarding rule for a name or for one below it.
	HasRuleIn(name wire.Name) bool
	// Servers returns every upstream that Route can return.
	Servers() []wire.NamedServer
	// MaxStaleAge is how long after its TTL an answer may still be used.
	MaxStaleAge() time.Duration
}

// Answerer answers questions that no local zone answers.
type Answerer struct {
	// ctx ends when the node stops.
	ctx            context.Context
	settings       Settings
	upstreams      *upstreams
	events         *events.Stream
	log            *slog.Logger
	cache          *cache
	flights        singleflight.Group
	waiting        chan struct{}
	tooManyWaiting logs.Throttle
	noneAnswered   logs.Throttle
	answerTimeout  time.Duration
	attemptTimeout time.Duration
	patience       time.Duration
	recheckDelay   time.Duration
}

var failure = wire.Response{Code: wire.ServerFailure, Reason: UpstreamsFailed}

// isFailure reports whether a response is failure, perhaps with another reason.
// It cannot be from an upstream, whose SERVFAIL counts as no answer (ADR 0007).
func isFailure(response wire.Response) bool { return response.Code == wire.ServerFailure }

// New returns an Answerer that asks upstreams until ctx ends. It publishes an
// Asked for each question to one of them.
func New(ctx context.Context, settings Settings, stream *events.Stream, log *slog.Logger) *Answerer {
	return &Answerer{
		ctx: ctx, settings: settings, events: stream, log: log, cache: newCache(cacheLimit), waiting: make(chan struct{}, maxWaiting),
		answerTimeout: answerTimeout, attemptTimeout: attemptTimeout, patience: patience, recheckDelay: recheckDelay,
		upstreams: &upstreams{ctx: ctx, settings: settings, log: log, checkTimeout: attemptTimeout, known: map[wire.Server]*upstream{}},
	}
}

// Enabled reports whether there is an upstream to ask, for some names at least.
func (a *Answerer) Enabled() bool { return len(a.settings.Servers()) > 0 }

// Answer answers a special name itself, unless a forwarding rule covers it. It
// answers any other from the cache, or else asks the upstreams for the name.
// Simultaneous identical questions share one query. When the upstreams fail or
// take too long, it uses a stale answer (RFC 8767).
func (a *Answerer) Answer(q wire.Query) wire.Response {
	domain, servers := a.settings.Route(q.Name)
	if domain == "" {
		if response, ok := special.Answer(q); ok {
			// A name error would also deny the names of a rule below this one (RFC 8020).
			if response.Code == wire.NameError && a.settings.HasRuleIn(q.Name) {
				response.Code = wire.Success
			}
			response.Reason = SpecialName
			return response
		}
	}
	if len(servers) == 0 {
		return wire.Response{Code: wire.Refused, Reason: NoUpstream}
	}
	r := route{domain, servers}
	k := keyOf(q, r)
	if response, ok := a.cached(k); ok {
		return response
	}
	if !q.RecursionDesired {
		return wire.Response{Code: wire.Refused, Reason: RecursionNotRequested}
	}
	old, hasOld := a.stale(k)
	if !hasOld {
		return a.refreshOr(failure, nil, k, r, q)
	}
	if old.held {
		return old.response
	}
	return a.refreshOr(old.response, time.After(a.patienceWith(r)), k, r, q)
}

// refreshOr returns what the upstreams say, or the fallback if they fail, are not
// done when tooLate fires, or too many questions wait for them already.
func (a *Answerer) refreshOr(fallback wire.Response, tooLate <-chan time.Time, k key, r route, q wire.Query) wire.Response {
	select {
	case a.waiting <- struct{}{}:
	default:
		a.warn(&a.tooManyWaiting, "too many questions are waiting for upstreams")
		if isFailure(fallback) {
			fallback.Reason = Overloaded
		}
		return fallback
	}
	landed := make(chan singleflight.Result, 1)
	go func() {
		// The question to the upstreams counts as waiting until it ends, even when
		// the client already has the fallback.
		result := <-a.flights.DoChan(k.String(), func() (any, error) { return a.refresh(k, r, q) })
		<-a.waiting
		landed <- result
	}()
	select {
	case result := <-landed:
		if result.Err != nil {
			return fallback
		}
		return result.Val.(wire.Response)
	case <-tooLate:
		return fallback
	}
}

// patienceWith is how long to wait for a route's upstreams while there is a
// stale answer. There is no point in waiting for upstreams that all failed
// just now, while their checks go on.
func (a *Answerer) patienceWith(r route) time.Duration {
	if a.upstreams.allFailing(r) {
		return 0
	}
	return a.patience
}

// refresh asks the upstreams and remembers what comes of it.
func (a *Answerer) refresh(k key, r route, q wire.Query) (response wire.Response, err error) {
	// This runs apart from the query, where a panic would end the whole node.
	defer func() {
		if problem := recover(); problem != nil {
			err = fmt.Errorf("it panicked: %v", problem)
			a.log.Error("asking the upstreams failed", "error", problem, "stack", string(debug.Stack()))
		}
	}()
	// Another flight may have landed since this question looked.
	if response, ok := a.cached(k); ok {
		return response, nil
	}
	response, seconds, err := a.ask(r, q)
	if err != nil {
		a.warn(&a.noneAnswered, "no upstream answered", "error", err)
		if old, ok := a.stale(k); ok {
			a.cache.hold(old.key, a.recheckDelay)
		} else {
			a.cache.put(k, failure, failureSeconds)
		}
		return wire.Response{}, err
	}
	response.Reason = FromUpstream
	a.keep(k, response, seconds)
	return response, nil
}

func (a *Answerer) cached(k key) (wire.Response, bool) {
	if response, ok := a.cache.get(k); ok {
		return response, true
	}
	return a.cache.get(k.forEveryType())
}

// stale returns the latest answer whose TTL has ended, if it may still be used.
func (a *Answerer) stale(k key) (staleAnswer, bool) {
	maxAge := a.settings.MaxStaleAge()
	ofType, hasType := a.cache.stale(k, maxAge)
	ofName, hasName := a.cache.stale(k.forEveryType(), maxAge)
	if hasName && (!hasType || ofName.stored.After(ofType.stored)) {
		return ofName, true
	}
	return ofType, hasType
}

// keep remembers an answer in place of any earlier one. The earlier one goes
// even if the new one may not be kept, or it would come back as a stale answer.
func (a *Answerer) keep(k key, response wire.Response, seconds uint32) {
	a.cache.forget(k, k.forEveryType())
	if response.Code == wire.NameError && len(response.Answer) == 0 {
		k = k.forEveryType()
	}
	a.cache.put(k, response, seconds)
}

// ask tries each upstream in use in turn. If none answers, it tries those that
// are out of use, and then again those that were silent. It also returns for how
// many seconds the answer may be kept.
func (a *Answerer) ask(r route, q wire.Query) (wire.Response, uint32, error) {
	ctx, cancel := context.WithTimeout(a.ctx, a.answerTimeout)
	defer cancel()
	failures := errors.New("asking every upstream failed")
	round, rest := a.upstreams.current(r)
	if len(round) == 0 {
		round, rest = rest, nil
	}
	for range rounds {
		var silent []choice
		for i, u := range round {
			response, seconds, err := a.exchange(ctx, a.share(ctx, len(round)-i+len(rest)), u, q)
			if err == nil {
				return response, seconds, nil
			}
			failures = errors.Join(failures, fmt.Errorf("%s: %w", u.server, err))
			if ctx.Err() != nil {
				return wire.Response{}, 0, failures
			}
			if errors.Is(err, context.DeadlineExceeded) {
				silent = append(silent, u)
			}
		}
		round, rest = append(rest, silent...), nil
	}
	return wire.Response{}, 0, failures
}

// share gives each of the upstreams still to ask the same part of the time left.
func (a *Answerer) share(ctx context.Context, upstreams int) time.Duration {
	deadline, _ := ctx.Deadline()
	return min(a.attemptTimeout, time.Until(deadline)/time.Duration(upstreams))
}

func (a *Answerer) exchange(ctx context.Context, timeout time.Duration, u choice, q wire.Query) (wire.Response, uint32, error) {
	attempt, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	response, err := u.client.Exchange(attempt, q)
	took := time.Since(start)
	publish := func(err error) {
		if a.ctx.Err() == nil {
			a.events.Publish(Asked{Upstream: u.name, Server: u.server, Outcome: outcomeOf(response, err), Took: took})
		}
	}
	if err != nil {
		if attempt.Err() != nil {
			err = attempt.Err()
		}
		publish(err)
		if !errors.Is(err, wire.ErrUnusable) {
			a.upstreams.failed(u.upstream)
		}
		return wire.Response{}, 0, err
	}
	u.ignored.Store(0)
	u.failing.Store(false)
	if isErrorCode(response.Code) {
		publish(nil)
		return wire.Response{}, 0, fmt.Errorf("it answered %s", response.Code)
	}
	answer, seconds, err := relevant(q, response)
	publish(err)
	return answer, seconds, err
}

// warn logs a problem unless its throttle says that it was logged lately.
func (a *Answerer) warn(t *logs.Throttle, message string, attributes ...any) {
	if a.ctx.Err() == nil && t.Allows(time.Now()) {
		a.log.Warn(message, attributes...)
	}
}
