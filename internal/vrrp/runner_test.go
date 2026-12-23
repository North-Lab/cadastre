package vrrp

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/virtualips"
)

// wire carries what each open port sends to all the others.
type wire struct {
	mu    sync.Mutex
	ports map[*fakePort]bool
}

type fakePort struct {
	wire     *wire
	own      netip.Addr
	incoming chan advertisement
	broken   chan error
	from     netip.Addr
}

func (p *fakePort) source() netip.Addr       { return p.own }
func (p *fakePort) inspect() (bool, error)   { return false, nil }
func (p *fakePort) hold(time.Duration) error { return nil }
func (p *fakePort) drop() error              { return nil }
func (p *fakePort) announce() error          { return nil }

func (p *fakePort) send(a advertisement) error {
	p.wire.mu.Lock()
	defer p.wire.mu.Unlock()
	for other := range p.wire.ports {
		if other != p {
			other.from = p.own
			other.incoming <- a
		}
	}
	return nil
}

func (p *fakePort) receive() (packet []byte, source, destination netip.Addr, err error) {
	select {
	case a := <-p.incoming:
		p.wire.mu.Lock()
		defer p.wire.mu.Unlock()
		return a.encode(p.from, everyone), p.from, everyone, nil
	case err := <-p.broken:
		return nil, source, destination, err
	}
}

func (p *fakePort) close() {
	p.wire.mu.Lock()
	defer p.wire.mu.Unlock()
	delete(p.wire.ports, p)
	p.broken <- net.ErrClosed
}

var everyone = netip.MustParseAddr("224.0.0.18")

// member is one node with the real manager, on a wire that is not real.
type member struct {
	*Manager
	id     string
	log    bytes.Buffer
	opened int
	port   *fakePort

	mu     sync.Mutex
	silent bool
}

func (m *member) silence(silent bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.silent = silent
}

func (m *member) ask(ctx context.Context, _ netip.AddrPort) error {
	m.mu.Lock()
	silent := m.silent
	m.mu.Unlock()
	if !silent {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// start gives two nodes, of which node-1 is preferred.
func start(t *testing.T, takeBackAfter int) (first, second *member) {
	t.Helper()
	store := virtualips.NewStore()
	wanted := virtualips.VirtualIP{ID: "v", Name: "lan", Address: "192.0.2.53", RouterID: 53, PreferredNodes: []string{"node-1"}, TakeBackAfter: takeBackAfter}
	if _, err := store.Apply(owners.Owner{Kind: owners.APIToken, Name: "t"}, virtualips.Change{Operation: virtualips.Create, VirtualIP: &wanted}); err != nil {
		t.Fatal(err)
	}
	segment := &wire{ports: map[*fakePort]bool{}}
	ctx, stop := context.WithCancel(context.Background())
	join := func(id, address string) *member {
		m := &member{id: id}
		m.Manager = New(slog.New(slog.NewTextHandler(&m.log, nil)))
		m.open = func(string, netip.Addr, []netip.Addr, []netip.Addr) (network, error) {
			m.opened++
			m.port = &fakePort{wire: segment, own: netip.MustParseAddr(address), incoming: make(chan advertisement, 100), broken: make(chan error, 2)}
			segment.mu.Lock()
			defer segment.mu.Unlock()
			segment.ports[m.port] = true
			return m.port, nil
		}
		m.Start(ctx, Options{
			NodeID: id, Interface: "lan0", Source: store, Servers: []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:53")}, Ask: m.ask,
			Serve:   func(netip.Addr) ([]netip.AddrPort, func(), error) { return nil, func() {}, nil },
			Leader:  func() string { return "node-1" },
			Stopped: func() error { return nil },
		})
		return m
	}
	first, second = join("node-1", "192.0.2.1"), join("node-2", "192.0.2.2")
	t.Cleanup(func() {
		stop()
		first.Wait()
		second.Wait()
	})
	return first, second
}

func requireStates(t *testing.T, when string, first, second *member, wantFirst, wantSecond State) {
	t.Helper()
	synctest.Wait()
	if a, b := first.Status("v"), second.Status("v"); a.State != wantFirst || b.State != wantSecond {
		t.Fatalf("%s: node-1 is %+v and node-2 is %+v, want %s and %s", when, a, b, wantFirst, wantSecond)
	}
}

func TestNodeWhoseDNSFailedComesBackOnlyAfterTheWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := start(t, 60)
		time.Sleep(10 * time.Second)
		requireStates(t, "at first", first, second, Holding, Ready)
		wasFirst, wasSecond := Holding, Ready
		for range 2 {
			first.silence(true)
			time.Sleep(1400 * time.Millisecond)
			requireStates(t, "1.4 seconds after its DNS stopped", first, second, wasFirst, wasSecond)
			time.Sleep(700 * time.Millisecond)
			requireStates(t, "2.1 seconds after its DNS stopped", first, second, Unable, Holding)
			time.Sleep(time.Minute)
			first.silence(false)
			time.Sleep(time.Second)
			requireStates(t, "after its DNS came back", first, second, Ready, Holding)
			// A failure starts the wait again.
			wasFirst, wasSecond = Ready, Holding
			time.Sleep(50 * time.Second)
		}
		requireStates(t, "before the wait is over", first, second, Ready, Holding)
		time.Sleep(15 * time.Second)
		requireStates(t, "after the wait", first, second, Holding, Ready)
	})
}

func TestNodeThatCannotHearTheOthersOpensThePortAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := start(t, 60)
		time.Sleep(10 * time.Second)
		requireStates(t, "at first", first, second, Holding, Ready)
		second.port.broken <- errors.New("no buffer space")
		synctest.Wait()
		if got := second.Status("v"); got.State != Unable || !strings.Contains(got.Problem, "listening for VRRP: no buffer space") {
			t.Errorf("a node that cannot hear the others is %+v", got)
		}
		time.Sleep(time.Second)
		requireStates(t, "a second later", first, second, Holding, Ready)
		if second.opened != 2 || !strings.Contains(second.log.String(), "no buffer space") {
			t.Errorf("it opened the port %d times and logged %s", second.opened, second.log.String())
		}
		time.Sleep(time.Minute)
		requireStates(t, "a minute later", first, second, Holding, Ready)

		first.port.broken <- errors.New("no buffer space")
		time.Sleep(time.Second)
		requireStates(t, "after the holder could not hear the others", first, second, Ready, Holding)
	})
}

func TestTheSameProblemIsReportedWhileSeveralServersFail(t *testing.T) {
	t.Parallel()
	h := newHealth(nil)
	for _, server := range []string{"192.0.2.3:53", "192.0.2.1:53", "192.0.2.2:53"} {
		h.set(netip.MustParseAddrPort(server), errors.New(server))
	}
	for range 100 {
		if problem, _, _ := h.state(); problem == nil || problem.Error() != "192.0.2.1:53" {
			t.Fatalf("the problem is %v", problem)
		}
	}
}
