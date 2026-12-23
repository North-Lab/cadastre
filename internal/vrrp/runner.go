package vrrp

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/logs"
	"github.com/North-Lab/cadastre/internal/virtualips"
)

const (
	// addressLifetime is how long the kernel keeps the address of a holder that no
	// longer says so, because it was killed or is stuck. Kernels count whole seconds.
	addressLifetime = 2 * time.Second
	retryInterval   = 500 * time.Millisecond
	// Clients can miss an announcement, or hear an older one of another node after it.
	firstAnnouncements   = 5
	announcementInterval = 60
)

var errNoInterface = errors.New("virtual_ip.interface is not set in the bootstrap file of this node")

// runner takes part in the election for one virtual IP.
type runner struct {
	manager *Manager
	stop    context.CancelFunc
	stopped chan struct{}
	// problem was logged last.
	problem     string
	steadySince time.Time
	ignored     logs.Throttle

	mu      sync.Mutex
	wanted  virtualips.VirtualIP
	adopted chan struct{}
}

func (m *Manager) newRunner(v virtualips.VirtualIP) *runner {
	ctx, stop := context.WithCancel(context.Background())
	r := &runner{
		manager: m, stop: stop, stopped: make(chan struct{}), wanted: v, adopted: make(chan struct{}, 1),
	}
	go func() {
		defer close(r.stopped)
		r.run(ctx)
	}()
	return r
}

// adopt takes new settings, unless they need another start.
func (r *runner) adopt(v virtualips.VirtualIP) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v.Address != r.wanted.Address || v.RouterID != r.wanted.RouterID || !slices.Equal(v.Peers, r.wanted.Peers) {
		return false
	}
	r.wanted = v
	select {
	case r.adopted <- struct{}{}:
	default:
	}
	return true
}

func (r *runner) settings() (v virtualips.VirtualIP, priority uint8, takeBackAfter time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.wanted, priorityOf(r.manager.options.NodeID, r.wanted.PreferredNodes), time.Duration(r.wanted.TakeBackAfter) * time.Second
}

func (r *runner) log() *slog.Logger {
	v, _, _ := r.settings()
	return r.manager.log.With("virtual_ip", v.Name, "address", v.Address)
}

// run tries again for as long as something is in the way.
func (r *runner) run(ctx context.Context) {
	for ctx.Err() == nil {
		err := r.takePart(ctx)
		if err == nil {
			return
		}
		r.steadySince = time.Now()
		r.report(err)
		select {
		case <-time.After(retryInterval):
		case <-ctx.Done():
		}
	}
}

func (r *runner) report(problem error) {
	v, _, _ := r.settings()
	if problem == nil {
		r.manager.setStatus(v.ID, Status{State: Ready})
		if r.problem != "" {
			r.log().Info("this node can hold the virtual IP again")
		}
		r.problem = ""
		return
	}
	text := problem.Error()
	r.manager.setStatus(v.ID, Status{Unable, text})
	if text != r.problem {
		r.log().Error("this node cannot hold the virtual IP, and still answers DNS on its own addresses", "error", text)
		r.problem = text
	}
}

type heard struct {
	advertisement
	from netip.Addr
}

// tenure is what a holder has beside the address.
type tenure struct {
	stopServing   func()
	stopWatching  func()
	announcements int
}

// takePart returns why this node cannot take part any more, or nil when it was stopped.
func (r *runner) takePart(ctx context.Context) error {
	if r.manager.options.Interface == "" {
		return errNoInterface
	}
	problem, healthySince, _ := r.manager.health.state()
	if problem != nil {
		return problem
	}
	if healthySince.After(r.steadySince) {
		r.steadySince = healthySince
	}
	v, priority, takeBackAfter := r.settings()
	port, err := openPort(r.manager.options.Interface, v.IP(), v.PeerIPs(), r.manager.addresses())
	if err != nil {
		return err
	}
	listening, stopListening := context.WithCancel(context.Background())
	defer port.close()
	defer stopListening()
	advertisements := make(chan heard)
	go r.listen(listening, port, v, advertisements)

	e := newElector(port.source(), priority, takeBackAfter, r.manager.highestPriority, r.steadySince, time.Now())
	defer func() { r.steadySince = e.steadySince }()
	r.report(nil)
	var held *tenure
	say := func(priority uint8) error {
		return port.send(advertisement{uint8(v.RouterID), priority, advertisementInterval, []netip.Addr{v.IP()}})
	}
	// The address goes first, so that the next holder never shares it.
	giveUp := func(reason string) {
		if held == nil {
			return
		}
		dropped := port.drop()
		r.manager.setStatus(v.ID, Status{State: Ready})
		if reason != "" {
			dropped = errors.Join(dropped, say(givesUp))
		} else {
			reason = "another node has it, or can have it because this one did not run for a while"
		}
		held.end()
		held = nil
		r.log().Info("this node no longer holds the virtual IP", "reason", reason)
		if dropped != nil {
			r.log().Warn("the virtual IP was not handed over cleanly", "error", dropped)
		}
	}
	act := func(a action) error {
		switch a {
		case takeAddress:
			if held, err = r.take(port, v.IP()); err != nil {
				return err
			}
			e.took(time.Now())
			r.manager.setStatus(v.ID, Status{State: Holding})
			r.log().Info("this node holds the virtual IP")
		case advertise:
			if err := port.hold(addressLifetime); err != nil {
				return err
			}
		case dropAddress:
			giveUp("")
			return nil
		default:
			return nil
		}
		if err := say(e.advertised()); err != nil {
			return err
		}
		return held.announce(port)
	}

	timer := time.NewTimer(0)
	defer timer.Stop()
	inspect := time.NewTicker(retryInterval)
	defer inspect.Stop()
	for {
		problem, _, healthChanged := r.manager.health.state()
		if problem != nil {
			giveUp(problem.Error())
			return problem
		}
		timer.Reset(time.Until(e.due))
		var failed error
		select {
		case <-ctx.Done():
			giveUp("the node is stopping, or the virtual IP was changed")
			return nil
		case <-healthChanged:
		case <-r.adopted:
			_, e.priority, e.takeBackAfter = r.settings()
		case a := <-advertisements:
			wasHolding := e.holding
			failed = act(e.hear(time.Now(), a.from, a.priority, a.interval))
			if wasHolding && held != nil {
				held.announcements = 0
			}
		case <-timer.C:
			failed = act(e.tick(time.Now()))
		case <-inspect.C:
			var changed bool
			if changed, failed = port.inspect(); failed == nil {
				failed = act(e.wake(time.Now()))
			}
			if changed && held != nil {
				held.announcements = 0
			}
		}
		if failed != nil {
			giveUp(failed.Error())
			return failed
		}
	}
}

func (r *runner) take(port *port, address netip.Addr) (*tenure, error) {
	if err := port.hold(addressLifetime); err != nil {
		return nil, err
	}
	servers, stopServing, err := r.manager.options.Serve(address)
	if err != nil {
		return nil, errors.Join(err, port.drop())
	}
	watching, stopWatching := context.WithCancel(context.Background())
	for _, server := range servers {
		go r.manager.health.watch(watching, server)
	}
	return &tenure{stopServing: stopServing, stopWatching: stopWatching}, nil
}

func (t *tenure) end() {
	t.stopWatching()
	t.stopServing()
}

// announce tells the clients where the address is now, several times at first.
func (t *tenure) announce(port *port) error {
	t.announcements++
	if t.announcements > firstAnnouncements && t.announcements%announcementInterval != 0 {
		return nil
	}
	return port.announce()
}

// listen passes on what the other nodes say about this virtual IP.
func (r *runner) listen(ctx context.Context, port *port, v virtualips.VirtualIP, to chan<- heard) {
	for {
		packet, source, destination, err := port.receive()
		if errors.Is(err, errForeign) {
			continue
		}
		if err != nil {
			// The port was closed, or inspect finds what is wrong with it.
			return
		}
		a, err := decode(packet, source, destination)
		if err == nil && int(a.routerID) != v.RouterID {
			continue
		}
		if err == nil && !slices.Equal(a.addresses, []netip.Addr{v.IP()}) {
			err = errors.New("something else on the network uses the same virtual router ID for other addresses")
		}
		if err != nil {
			if r.ignored.Allows(time.Now()) {
				r.log().Warn("ignored a VRRP packet", "from", source, "error", err)
			}
			continue
		}
		select {
		case to <- heard{a, source}:
		case <-ctx.Done():
			return
		}
	}
}
