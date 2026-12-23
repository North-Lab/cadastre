package forward

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
	// failing is whether it gave no answer to the last question. An upstream that
	// ignores checks can be out of use and still answer questions.
	failing atomic.Bool
}

// choice is an upstream to ask, by the name that a route has it under. Upstreams
// with the same server share its state.
type choice struct {
	name string
	*upstream
}

// upstreams remembers the state of each server between questions.
type upstreams struct {
	// ctx ends when the node stops.
	ctx          context.Context
	settings     Settings
	log          *slog.Logger
	checkTimeout time.Duration

	mu    sync.Mutex
	known map[wire.Server]*upstream
	// encrypted is whether there was an encrypted default upstream at the last
	// question that no rule covers.
	encrypted bool
}

// route is which upstreams a question may go to, and the domain of the forwarding
// rule that says so, which is empty for the default upstreams.
type route struct {
	domain  wire.Name
	servers []wire.NamedServer
}

// partition is the part of the cache for a route. A rule with other upstreams
// gets another one, so that a new or corrected rule applies at once (ADR 0018).
// The default upstreams always have the same one. The names of upstreams do not
// count, because another name changes no answer.
func (r route) partition() string {
	if r.domain == "" {
		return ""
	}
	return fmt.Sprint(r.domain, " ", r.servers)
}

// current returns the upstreams of a route in their order, those in use apart
// from those that are out of use.
func (us *upstreams) current(r route) (inUse, out []choice) {
	us.mu.Lock()
	defer us.mu.Unlock()
	if r.domain == "" {
		us.warnIfNowPlain(r.servers)
	}
	for _, server := range r.servers {
		u, ok := us.known[server.Server]
		if !ok {
			u = &upstream{server: server.Server, client: wire.NewClient(server.Server)}
			us.known[server.Server] = u
		}
		if c := (choice{server.Name, u}); u.out.Load() {
			out = append(out, c)
		} else {
			inUse = append(inUse, c)
		}
	}
	configured := us.settings.Servers()
	maps.DeleteFunc(us.known, func(server wire.Server, _ *upstream) bool { return !has(configured, server) })
	return inUse, out
}

func has(configured []wire.NamedServer, server wire.Server) bool {
	return slices.ContainsFunc(configured, func(s wire.NamedServer) bool { return s.Server == server })
}

// allFailing reports whether every upstream of a route is out of use and failed
// its last question too.
func (us *upstreams) allFailing(r route) bool {
	us.mu.Lock()
	defer us.mu.Unlock()
	return !slices.ContainsFunc(r.servers, func(server wire.NamedServer) bool {
		u, ok := us.known[server.Server]
		return !ok || !u.out.Load() || !u.failing.Load()
	})
}

// warnIfNowPlain says so when the last encrypted default upstream is gone, because
// that lets the plain ones be asked that were left out before.
func (us *upstreams) warnIfNowPlain(servers []wire.NamedServer) {
	encrypted := slices.ContainsFunc(servers, func(s wire.NamedServer) bool { return s.Protocol != wire.Plain })
	if us.encrypted && !encrypted && len(servers) > 0 {
		us.log.Warn("no encrypted default upstream is left, so questions go over plain DNS")
	}
	us.encrypted = encrypted
}

// keeps reports whether an upstream is still configured, and forgets its state if
// not, because nothing would check it if it is configured again.
func (us *upstreams) keeps(u *upstream) bool {
	us.mu.Lock()
	defer us.mu.Unlock()
	servers := us.settings.Servers()
	if us.known[u.server] != u {
		return false
	}
	if !has(servers, u.server) {
		delete(us.known, u.server)
		return false
	}
	return true
}

// failed takes an upstream out of use until it answers a check.
func (us *upstreams) failed(u *upstream) {
	u.failing.Store(true)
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
