package vrrp

import (
	"context"
	"errors"
	"fmt"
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
	goodbyes             = 3
	goodbyeInterval      = 10 * time.Millisecond
)

var errNoInterface = errors.New("virtual_ip.interface is not set in the bootstrap file of this node")

// errForeign is for a packet that did not come from another node on the segment.
var errForeign = errors.New("the packet is not for this port")

// electionPort is the network interface of this node as the election for one virtual IP
// needs it.
type electionPort interface {
	source() netip.Addr
	inspect() (changed bool, err error)
	hold(lifetime time.Duration) error
	drop() error
	announce() error
	send(advertisement) error
	// receive fails with errForeign for a packet to ignore, and else for good.
	receive() (packet []byte, source, destination netip.Addr, err error)
	close()
}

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
	if v.Address != r.wanted.Address || v.RouterID != r.wanted.RouterID || !slices.Equal(v.NodeAddresses, r.wanted.NodeAddresses) {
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
	port, err := r.manager.open(r.manager.options.Interface, v.IP(), v.NodeIPs(), r.manager.addresses())
	if err != nil {
		return err
	}
	defer port.close()
	listening, stopListening := context.WithCancel(context.Background())
	defer stopListening()
	advertisements, deaf := make(chan heard), make(chan error, 1)
	go func() { deaf <- r.listen(listening, port, v, advertisements) }()

	p := &participation{
		runner: r, port: port, virtualIP: v,
		elector: newElector(candidate{
			self: port.source(), priority: priority, takeBackAfter: takeBackAfter,
			limit: r.manager.highestPriority, stateStopped: r.manager.stateStopped, steadySince: r.steadySince,
		}, time.Now()),
	}
	defer func() { r.steadySince = p.elector.steadySince }()
	r.report(nil)
	return p.run(ctx, advertisements, deaf)
}

// participation is one time of taking part, from opening the port to closing it.
type participation struct {
	*runner
	port      electionPort
	virtualIP virtualips.VirtualIP
	elector   *elector
	// held is nil while another node has the address.
	held *tenure
}

func (p *participation) run(ctx context.Context, advertisements <-chan heard, deaf <-chan error) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	inspect := time.NewTicker(retryInterval)
	defer inspect.Stop()
	for {
		problem, _, healthChanged := p.manager.health.state()
		if problem != nil {
			p.handOver(problem.Error())
			return problem
		}
		timer.Reset(time.Until(p.elector.due))
		var failed error
		select {
		case <-ctx.Done():
			p.handOver("the node is stopping, or the virtual IP was changed")
			return nil
		case <-healthChanged:
		case <-p.adopted:
			_, p.elector.priority, p.elector.takeBackAfter = p.settings()
		case a := <-advertisements:
			failed = p.hear(a)
		case failed = <-deaf:
		case <-timer.C:
			failed = p.act(p.elector.tick(time.Now()))
		case <-inspect.C:
			failed = p.inspect()
		}
		if failed != nil {
			p.handOver(failed.Error())
			return failed
		}
	}
}

func (p *participation) act(a action) error {
	switch a {
	case takeAddress:
		held, err := p.take()
		if err != nil {
			return err
		}
		p.held = held
		p.elector.took(time.Now())
		p.manager.setStatus(p.virtualIP.ID, Status{State: Holding})
		p.log().Info("this node holds the virtual IP")
	case advertise:
		if err := p.port.hold(addressLifetime); err != nil {
			return err
		}
	case dropAddress:
		p.yield()
		return nil
	default:
		return nil
	}
	if err := p.say(p.elector.advertised()); err != nil {
		return err
	}
	return p.held.announce(p.port)
}

func (p *participation) hear(a heard) error {
	wasHolding := p.elector.holding
	err := p.act(p.elector.hear(time.Now(), a.from, a.priority, a.interval))
	if wasHolding && p.held != nil {
		p.held.announcements = 0
	}
	return err
}

func (p *participation) inspect() error {
	changed, err := p.port.inspect()
	if err != nil {
		return err
	}
	err = p.act(p.elector.wake(time.Now()))
	if changed && p.held != nil {
		p.held.announcements = 0
	}
	return err
}

func (p *participation) say(priority uint8) error {
	return p.port.send(advertisement{uint8(p.virtualIP.RouterID), priority, advertisementInterval, []netip.Addr{p.virtualIP.IP()}})
}

// handOver gives the address up, if this node has it, and lets another one take it at once.
func (p *participation) handOver(reason string) {
	p.release(reason, p.sayGoodbye)
}

// sayGoodbye repeats itself, because without it the next node waits for three
// advertisements, on top of the time that a failure of the DNS took to be noticed.
// One that was sent is enough, so it fails only if none was.
func (p *participation) sayGoodbye() error {
	var failures []error
	for i := range goodbyes {
		if i > 0 {
			time.Sleep(goodbyeInterval)
		}
		if err := p.say(givesUp); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) < goodbyes {
		return nil
	}
	return errors.Join(failures...)
}

// yield gives the address up without a word, because another node has it.
func (p *participation) yield() {
	p.release("another node has it, or can have it because this one did not run for a while", func() error { return nil })
}

// release drops the address before it tells the others, so that the next holder never
// shares it.
func (p *participation) release(reason string, tell func() error) {
	if p.held == nil {
		return
	}
	err := errors.Join(p.port.drop(), tell())
	p.manager.setStatus(p.virtualIP.ID, Status{State: Ready})
	p.held.end()
	p.held = nil
	p.log().Info("this node no longer holds the virtual IP", "reason", reason)
	if err != nil {
		p.log().Warn("the virtual IP was not handed over cleanly", "error", err)
	}
}

func (p *participation) take() (*tenure, error) {
	if err := p.port.hold(addressLifetime); err != nil {
		return nil, err
	}
	servers, stopServing, err := p.manager.options.Serve(p.virtualIP.IP())
	if err != nil {
		return nil, errors.Join(err, p.port.drop())
	}
	watching, stopWatching := context.WithCancel(context.Background())
	for _, server := range servers {
		go p.manager.health.watch(watching, server)
	}
	return &tenure{stopServing: stopServing, stopWatching: stopWatching}, nil
}

func (t *tenure) end() {
	t.stopWatching()
	t.stopServing()
}

// announce tells the clients where the address is now, several times at first.
func (t *tenure) announce(port electionPort) error {
	t.announcements++
	if t.announcements > firstAnnouncements && t.announcements%announcementInterval != 0 {
		return nil
	}
	return port.announce()
}

// listen passes on what the other nodes say about this virtual IP, until the context
// ends or the port fails. A node that no longer hears the holder would take the address too.
func (r *runner) listen(ctx context.Context, port electionPort, v virtualips.VirtualIP, to chan<- heard) error {
	for {
		packet, source, destination, err := port.receive()
		if errors.Is(err, errForeign) {
			continue
		}
		if err != nil {
			return fmt.Errorf("listening for VRRP: %w", err)
		}
		a, concerned, err := r.examine(packet, source, destination, v)
		if err != nil && r.ignored.Allows(time.Now()) {
			r.log().Warn("ignored a VRRP packet", "from", source, "error", err)
		}
		if err != nil || !concerned {
			continue
		}
		select {
		case to <- heard{a, source}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// examine reports whether a packet is about this virtual IP. It fails for one that should
// not be on the network.
func (r *runner) examine(packet []byte, source, destination netip.Addr, v virtualips.VirtualIP) (a advertisement, concerned bool, err error) {
	a, err = decode(packet, source, destination)
	if err != nil {
		return a, false, err
	}
	sameRouterID := int(a.routerID) == v.RouterID
	sameAddress := slices.Equal(a.addresses, []netip.Addr{v.IP()})
	switch {
	case sameRouterID && sameAddress:
		return a, true, nil
	case sameRouterID:
		return a, false, errors.New("something else on the network uses the same virtual router ID for other addresses")
	default:
		// The router ID can have changed since this node's replicated state stopped, and
		// then the node with the address uses the new one.
		return a, sameAddress && r.manager.stateStopped(), nil
	}
}
