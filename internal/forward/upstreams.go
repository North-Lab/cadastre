package forward

import (
	"context"
	"errors"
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
	// maxIgnored is how often in a row questions may fail while checks succeed. A
	// resolver without its internet link does that: it knows only what it cached.
	maxIgnored = 3
	firstHold  = 2 * time.Second
	maxHold    = 30 * time.Second
)

var errIgnores = errors.New("it answers checks, but not questions")

// upstream is one server and whether it works. The first failure takes it out
// of use, and a check that starts at once brings it back if the failure was
// only a lost packet or a slow name.
type upstream struct {
	server wire.Server
	client wire.Client
	out    atomic.Bool
	// ignored counts how often it went out of use since it last answered a question.
	ignored atomic.Int32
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
	// encrypted is whether there was an encrypted upstream at the last question.
	encrypted bool
}

// current returns the configured upstreams in their order, those in use
// apart from those that are out of use.
func (us *upstreams) current() (inUse, out []*upstream) {
	us.mu.Lock()
	defer us.mu.Unlock()
	servers := us.servers()
	us.warnIfNowPlain(servers)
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

// warnIfNowPlain says so when the last encrypted upstream is gone, because that
// lets the plain ones be asked that were left out before.
func (us *upstreams) warnIfNowPlain(servers []wire.Server) {
	encrypted := slices.ContainsFunc(servers, func(s wire.Server) bool { return s.Protocol != wire.Plain })
	if us.encrypted && !encrypted && len(servers) > 0 {
		us.log.Warn("no encrypted upstream is left, so questions go over plain DNS")
	}
	us.encrypted = encrypted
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

// failed takes an upstream out of use until it answers a check.
func (us *upstreams) failed(u *upstream) {
	if us.ctx.Err() == nil && u.out.CompareAndSwap(false, true) {
		go us.bringBack(u, u.ignored.Add(1))
	}
}

func (us *upstreams) bringBack(u *upstream, ignored int32) {
	logged := false
	report := func(reason error) {
		if !logged {
			us.log.Warn("an upstream is out of use", "upstream", u.server.String(), "error", reason)
			logged = true
		}
	}
	if ignored >= maxIgnored {
		report(errIgnores)
		if !us.pause(min(firstHold<<min(ignored-maxIgnored, 10), maxHold)) {
			return
		}
	}
	for delay := firstCheckDelay; ; delay = min(2*delay, maxCheckDelay) {
		err := us.check(u)
		if us.ctx.Err() != nil || !us.keeps(u) {
			return
		}
		if err == nil {
			u.out.Store(false)
			if logged {
				us.log.Info("an upstream is in use again", "upstream", u.server.String())
			}
			return
		}
		report(err)
		if !us.pause(delay) {
			return
		}
	}
}

// pause returns false if the node stops.
func (us *upstreams) pause(d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-us.ctx.Done():
		return false
	}
}

// check asks for the servers of the root, which every resolver has in its
// cache. Any answer will do, even an error, because some upstreams only know
// a few domains.
func (us *upstreams) check(u *upstream) error {
	ctx, cancel := context.WithTimeout(us.ctx, us.checkTimeout)
	defer cancel()
	_, err := u.client.Exchange(ctx, wire.Query{Name: ".", Type: wire.TypeNS, RecursionDesired: true})
	if errors.Is(err, wire.ErrUnusable) {
		return nil
	}
	return err
}
