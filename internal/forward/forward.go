// Package forward answers questions about names that Cadastre does not hold, by
// asking upstreams and remembering what they say.
package forward

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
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

type Forwarder struct {
	// ctx ends when the node stops.
	ctx     context.Context
	servers func() []netip.AddrPort
	log     *slog.Logger
	cache   *cache
	flights singleflight.Group
	waiting chan struct{}
	logged  atomic.Pointer[time.Time]
}

// New returns a Forwarder that asks the servers in their order until ctx ends.
func New(ctx context.Context, servers func() []netip.AddrPort, log *slog.Logger) *Forwarder {
	return &Forwarder{ctx: ctx, servers: servers, log: log, cache: newCache(cacheLimit), waiting: make(chan struct{}, maxWaiting)}
}

// Enabled reports whether there is an upstream to ask.
func (f *Forwarder) Enabled() bool { return len(f.servers()) > 0 }

// Answer answers from the cache, or else asks the upstreams. Simultaneous
// identical questions share one query.
func (f *Forwarder) Answer(q wire.Query) wire.Response {
	if response, ok := f.cached(q); ok {
		return response
	}
	if !q.RecursionDesired {
		return wire.Response{Code: wire.Refused}
	}
	failure := wire.Response{Code: wire.ServerFailure}
	select {
	case f.waiting <- struct{}{}:
		defer func() { <-f.waiting }()
	default:
		f.warn("too many questions are waiting for upstreams", nil)
		return failure
	}
	k := keyOf(q)
	response, err, _ := f.flights.Do(fmt.Sprintf("%d %t %t %s", k.recordType, k.dnssec, k.checkingDisabled, k.name), func() (any, error) {
		// Another flight may have landed since this question looked.
		if response, ok := f.cached(q); ok {
			return response, nil
		}
		response, err := f.ask(q)
		if err != nil {
			f.cache.put(k, failure, failureSeconds)
		}
		return response, err
	})
	if err != nil {
		f.warn("no upstream answered", err)
		return failure
	}
	return response.(wire.Response)
}

func (f *Forwarder) cached(q wire.Query) (wire.Response, bool) {
	k := keyOf(q)
	if response, ok := f.cache.get(k); ok {
		return response, true
	}
	return f.cache.get(k.forEveryType())
}

func (f *Forwarder) keep(q wire.Query, response wire.Response, seconds uint32) {
	k := keyOf(q)
	if response.Code == wire.NameError && len(response.Answer) == 0 {
		k = k.forEveryType()
	}
	f.cache.put(k, response, seconds)
}

// ask tries each upstream in turn, and then again those that were silent.
func (f *Forwarder) ask(q wire.Query) (wire.Response, error) {
	ctx, cancel := context.WithTimeout(f.ctx, answerTimeout)
	defer cancel()
	failures := errors.New("asking every upstream failed")
	servers := f.servers()
	for range rounds {
		var silent []netip.AddrPort
		for i, server := range servers {
			response, seconds, err := exchange(ctx, share(ctx, len(servers)-i), server, q)
			if err == nil {
				f.keep(q, response, seconds)
				return response, nil
			}
			failures = errors.Join(failures, fmt.Errorf("%s: %w", server, err))
			if ctx.Err() != nil {
				return wire.Response{}, failures
			}
			if errors.Is(err, context.DeadlineExceeded) {
				silent = append(silent, server)
			}
		}
		servers = silent
	}
	return wire.Response{}, failures
}

// share gives each of the upstreams still to ask the same part of the time left.
func share(ctx context.Context, upstreams int) time.Duration {
	deadline, _ := ctx.Deadline()
	return min(attemptTimeout, time.Until(deadline)/time.Duration(upstreams))
}

func exchange(ctx context.Context, timeout time.Duration, server netip.AddrPort, q wire.Query) (wire.Response, uint32, error) {
	attempt, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	response, err := wire.Exchange(attempt, server, q)
	if err != nil {
		if attempt.Err() != nil {
			err = attempt.Err()
		}
		return wire.Response{}, 0, err
	}
	if response.Code != wire.Success && response.Code != wire.NameError {
		return wire.Response{}, 0, fmt.Errorf("it answered %s", response.Code)
	}
	return relevant(q, response)
}

// warn logs at most one problem in a while, because each client can cause many.
func (f *Forwarder) warn(message string, err error) {
	now, last := time.Now(), f.logged.Load()
	if last != nil && now.Sub(*last) < logEvery || f.ctx.Err() != nil || !f.logged.CompareAndSwap(last, &now) {
		return
	}
	attributes := []any{}
	if err != nil {
		attributes = append(attributes, "error", err)
	}
	f.log.Warn(message, attributes...)
}
