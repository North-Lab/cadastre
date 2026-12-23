package api

import (
	"context"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
)

const (
	freeFailures = 5
	firstDelay   = time.Second
	longestDelay = time.Minute
	forgetAfter  = 15 * time.Minute
)

// loginGuard lets one login at a time be checked, and delays the clients that
// keep failing.
type loginGuard struct {
	// turn is a lock that a request can stop waiting for. It guards failures,
	// which only a loginTurn may touch.
	turn     chan struct{}
	failures throttle
}

func newLoginGuard() *loginGuard {
	return &loginGuard{turn: make(chan struct{}, 1), failures: throttle{}}
}

// enter takes the turn before it looks at the client's failures, so that logins
// sent at the same time do not avoid the delay. Without an error, the caller
// has the turn until it calls leave.
func (g *loginGuard) enter(ctx context.Context, client netip.Addr) (*loginTurn, error) {
	select {
	case g.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, huma.Error503ServiceUnavailable("the login was given up before its turn came")
	}
	turn := &loginTurn{g, client}
	if wait := g.failures.wait(client); wait > 0 {
		turn.leave()
		return nil, huma.ErrorWithHeaders(
			huma.Error429TooManyRequests("too many failed logins from this address; Retry-After says how many seconds to wait"),
			http.Header{"Retry-After": {retryAfter(wait)}})
	}
	return turn, nil
}

// loginTurn is one client's turn to have a login checked. Nothing may use it
// after leave.
type loginTurn struct {
	guard  *loginGuard
	client netip.Addr
}

func (t *loginTurn) failed()    { t.guard.failures.failed(t.client) }
func (t *loginTurn) succeeded() { t.guard.failures.succeeded(t.client) }
func (t *loginTurn) leave()     { <-t.guard.turn }

// throttle delays the logins of a client that keeps failing. It counts each
// client by itself, so a stranger's guesses do not keep the emergency admin
// out, and the delay has a limit, so the admin's own mistakes do not either.
// It is not safe for concurrent use.
type throttle map[netip.Addr]failures

type failures struct {
	count int
	last  time.Time
}

// wait returns how long the client's next login must wait.
func (t throttle) wait(client netip.Addr) time.Duration {
	failed := t[client]
	if failed.count < freeFailures {
		return 0
	}
	delay := firstDelay
	for i := freeFailures; i < failed.count && delay < longestDelay; i++ {
		delay *= 2
	}
	return max(0, min(delay, longestDelay)-time.Since(failed.last))
}

func (t throttle) failed(client netip.Addr) {
	for other, failed := range t {
		if time.Since(failed.last) > forgetAfter {
			delete(t, other)
		}
	}
	t[client] = failures{t[client].count + 1, time.Now()}
}

func (t throttle) succeeded(client netip.Addr) { delete(t, client) }

// clientOf keeps every IPv6 address apart, although one device can have many in
// its /64. A whole network is often one /64, and counting it as one client
// would let any device in it keep the emergency admin out. Checking one
// password at a time still limits a device that changes its address.
func clientOf(remoteAddress string) netip.Addr {
	from, _ := netip.ParseAddrPort(remoteAddress)
	return from.Addr().Unmap()
}

func retryAfter(wait time.Duration) string { return strconv.Itoa(int(math.Ceil(wait.Seconds()))) }
