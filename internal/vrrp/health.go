package vrrp

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"time"
)

// A node gives the address up 1.5 to 1.75 seconds after its DNS stopped answering, or
// earlier if nothing listens any more. One or two lost packets change nothing.
const (
	checkInterval = 250 * time.Millisecond
	checkTimeout  = 500 * time.Millisecond
	failedChecks  = 3
)

// health asks this node's own DNS all the time, as a client would.
type health struct {
	ask func(ctx context.Context, server netip.AddrPort) error

	mu      sync.Mutex
	failing map[netip.AddrPort]error
	// changed is closed and replaced when failing changes.
	changed chan struct{}
	// steadySince is when the last failure ended.
	steadySince time.Time
}

func newHealth(ask func(context.Context, netip.AddrPort) error) *health {
	return &health{ask: ask, failing: map[netip.AddrPort]error{}, changed: make(chan struct{}), steadySince: time.Now()}
}

// watch checks one server until the context ends.
func (h *health) watch(ctx context.Context, server netip.AddrPort) {
	defer h.set(server, nil)
	failures := 0
	for ctx.Err() == nil {
		asking, cancel := context.WithTimeout(ctx, checkTimeout)
		err := h.ask(asking, server)
		cancel()
		if err == nil {
			failures = 0
			h.set(server, nil)
		} else if failures++; failures == failedChecks && ctx.Err() == nil {
			h.set(server, fmt.Errorf("the node's own DNS does not answer on %s: %w", server, err))
		}
		select {
		case <-time.After(checkInterval):
		case <-ctx.Done():
		}
	}
}

func (h *health) set(server netip.AddrPort, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if (h.failing[server] == nil) == (err == nil) {
		return
	}
	if err == nil {
		delete(h.failing, server)
		h.steadySince = time.Now()
	} else {
		h.failing[server] = err
	}
	close(h.changed)
	h.changed = make(chan struct{})
}

// state returns why the DNS does not work, or since when it does.
func (h *health) state() (problem error, steadySince time.Time, changed <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, problem = range h.failing {
		break
	}
	return problem, h.steadySince, h.changed
}
