package forward

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/North-Lab/cadastre/internal/wire"
)

const (
	firstCheckDelay = time.Second
	maxCheckDelay   = 5 * time.Second
)

// upstream is one server and whether it works. The first failure takes it out
// of use, and a check that starts at once brings it back if the failure was
// only a lost packet or a slow name.
type upstream struct {
	server wire.Server
	client wire.Client
	out    atomic.Bool
}

// upstreams remembers the state of each server between questions.
type upstreams struct {
	// ctx ends when the node stops.
	ctx          context.Context
	servers      func() []wire.Server
	log          *slog.Logger
	checkTimeout time.Duration

	mu    sync.Mutex
	known map[wire.Server]*upstream
}

// current returns the configured upstreams in their order, those in use
// apart from those that are out of use.
func (us *upstreams) current() (inUse, out []*upstream) {
	us.mu.Lock()
	defer us.mu.Unlock()
	servers := us.servers()
	for _, server := range servers {
		u, ok := us.known[server]
		if !ok {
			u = &upstream{server: server, client: wire.NewClient(server)}
			us.known[server] = u
		}
		if u.out.Load() {
			out = append(out, u)
		} else {
			inUse = append(inUse, u)
		}
	}
	if len(us.known) > len(servers) {
		for server := range us.known {
			if !slices.Contains(servers, server) {
				delete(us.known, server)
			}
		}
	}
	return inUse, out
}

// keeps reports whether an upstream is still configured, and forgets its state if
// not, because nothing would check it if it is configured again.
func (us *upstreams) keeps(u *upstream) bool {
	us.mu.Lock()
	defer us.mu.Unlock()
	servers := us.servers()
	if us.known[u.server] != u {
		return false
	}
	if !slices.Contains(servers, u.server) {
		delete(us.known, u.server)
		return false
	}
	return true
}

// failed takes an upstream out of use until it answers again.
func (us *upstreams) failed(u *upstream) {
	if us.ctx.Err() == nil && u.out.CompareAndSwap(false, true) {
		go us.checkUntilItAnswers(u)
	}
}

func (us *upstreams) checkUntilItAnswers(u *upstream) {
	for delay := firstCheckDelay; ; delay = min(2*delay, maxCheckDelay) {
		err := us.check(u)
		if us.ctx.Err() != nil || !us.keeps(u) {
			return
		}
		first := delay == firstCheckDelay
		if err == nil {
			u.out.Store(false)
			if !first {
				us.log.Info("an upstream is in use again", "upstream", u.server.String())
			}
			return
		}
		if first {
			us.log.Warn("an upstream is out of use", "upstream", u.server.String(), "error", err)
		}
		select {
		case <-time.After(delay):
		case <-us.ctx.Done():
			return
		}
	}
}

// check asks for the servers of the root, which every resolver has in its
// cache. Any answer will do, even an error, because some upstreams only know
// a few domains.
func (us *upstreams) check(u *upstream) error {
	ctx, cancel := context.WithTimeout(us.ctx, us.checkTimeout)
	defer cancel()
	_, err := u.client.Exchange(ctx, wire.Query{Name: ".", Type: wire.TypeNS, RecursionDesired: true})
	return err
}
