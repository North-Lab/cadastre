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
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/virtualips"
)

// wire carries what each open port sends to all the others.
type wire struct {
	mu    sync.Mutex
	ports map[*fakePort]bool
	// losing is how many more advertisements of priority 0 get lost.
	losing int
	// refusals has what the next sends of priority 0 fail with, or nil for one that works.
	refusals []error
}

type fakePort struct {
	t        *testing.T
	wire     *wire
	own      netip.Addr
	incoming chan advertisement
	broken   chan error
	from     netip.Addr
	// assigned is whether this node has the virtual IP.
	assigned bool
}

func (p *fakePort) source() netip.Addr       { return p.own }
func (p *fakePort) inspect() (bool, error)   { return false, nil }
func (p *fakePort) announce() error          { return nil }
func (p *fakePort) hold(time.Duration) error { p.assign(true); return nil }
func (p *fakePort) drop() error              { p.assign(false); return nil }

func (p *fakePort) assign(assigned bool) {
	p.wire.mu.Lock()
	defer p.wire.mu.Unlock()
	p.assigned = assigned
}

func (p *fakePort) hasAddress() bool {
	p.wire.mu.Lock()
	defer p.wire.mu.Unlock()
	return p.assigned
}

func (p *fakePort) send(a advertisement) error {
	p.wire.mu.Lock()
	defer p.wire.mu.Unlock()
	if a.priority == givesUp && p.assigned {
		p.t.Errorf("%s lets another node take the address while it still has it", p.own)
	}
	if a.priority == givesUp && len(p.wire.refusals) > 0 {
		refusal := p.wire.refusals[0]
		p.wire.refusals = p.wire.refusals[1:]
		if refusal != nil {
			return refusal
		}
	}
	if a.priority == givesUp && p.wire.losing > 0 {
		p.wire.losing--
		return nil
	}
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

// testNode is one node with the real manager, on a wire that is not real.
type testNode struct {
	*Manager
	id     string
	log    bytes.Buffer
	opened int
	port   *fakePort

	store *virtualips.Store
	wire  *wire

	mu         sync.Mutex
	silent     bool
	fault      error
	serveFault error
}

func (m *testNode) failToServe(fault error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.serveFault = fault
}

func (m *testNode) serve(netip.Addr) ([]netip.AddrPort, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return nil, func() {}, m.serveFault
}

func (m *testNode) stopState() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fault = errors.New("a change that this node cannot read")
}

func (m *testNode) stateFault() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fault
}

// change is one that the other node does not know of.
func (m *testNode) change(t *testing.T, operation virtualips.Operation, change func(*virtualips.VirtualIP)) {
	t.Helper()
	wanted, err := m.store.VirtualIP("v")
	if operation == virtualips.Replace && err != nil {
		t.Fatal(err)
	}
	change(&wanted)
	if _, err := m.store.Apply(replicated.By(owners.Owner{Kind: owners.APIToken, Name: "t"}), virtualips.Change{Operation: operation, VirtualIP: &wanted}); err != nil {
		t.Fatal(err)
	}
}

func (m *testNode) silence(silent bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.silent = silent
}

func (m *testNode) ask(ctx context.Context, _ netip.AddrPort) error {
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
func start(t *testing.T, takeBackAfter int) (first, second *testNode) {
	t.Helper()
	segment := &wire{ports: map[*fakePort]bool{}}
	ctx, stop := context.WithCancel(context.Background())
	join := func(id, address string) *testNode {
		m := &testNode{id: id, store: virtualips.NewStore(), wire: segment}
		m.change(t, virtualips.Create, func(v *virtualips.VirtualIP) {
			*v = virtualips.VirtualIP{ID: "v", Name: "lan", Address: "192.0.2.53", RouterID: 53, PreferredNodes: []string{"node-1"}, TakeBackAfter: takeBackAfter}
		})
		m.Manager = New(slog.New(slog.NewTextHandler(&m.log, nil)))
		m.open = func(string, netip.Addr, []netip.Addr, []netip.Addr) (electionPort, error) {
			m.opened++
			m.port = &fakePort{t: t, wire: segment, own: netip.MustParseAddr(address), incoming: make(chan advertisement, 100), broken: make(chan error, 2)}
			segment.mu.Lock()
			defer segment.mu.Unlock()
			segment.ports[m.port] = true
			return m.port, nil
		}
		m.Start(ctx, Options{
			NodeID: id, Interface: "lan0", Source: m.store, Servers: []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:53")}, Ask: m.ask,
			Serve:      m.serve,
			Leader:     func() string { return "node-1" },
			StateFault: m.stateFault,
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

func requireStates(t *testing.T, when string, first, second *testNode, wantFirst, wantSecond State) {
	t.Helper()
	synctest.Wait()
	if a, b := first.Status("v"), second.Status("v"); a.State != wantFirst || b.State != wantSecond {
		t.Fatalf("%s: node-1 is %+v and node-2 is %+v, want %s and %s", when, a, b, wantFirst, wantSecond)
	}
	for _, m := range []*testNode{first, second} {
		if state := m.Status("v").State; m.port.hasAddress() != (state == Holding) {
			t.Fatalf("%s: %s is %s, and it has the address: %t", when, m.id, state, m.port.hasAddress())
		}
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

func TestNodeWhoseStateStoppedHearsTheHolderUnderAnotherRouterID(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := start(t, 60)
		time.Sleep(10 * time.Second)
		requireStates(t, "at first", first, second, Holding, Ready)
		first.stopState()
		second.change(t, virtualips.Replace, func(v *virtualips.VirtualIP) { v.RouterID = 54 })
		time.Sleep(3 * time.Second)
		requireStates(t, "after the change that the first node does not know", first, second, Ready, Holding)
		time.Sleep(time.Minute)
		requireStates(t, "a minute later", first, second, Ready, Holding)
		second.silence(true)
		time.Sleep(5 * time.Second)
		requireStates(t, "after the DNS of the other node failed", first, second, Holding, Unable)
	})
}

func TestNodeWhoseStateWorksIgnoresOtherRouterIDs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := start(t, 60)
		time.Sleep(10 * time.Second)
		requireStates(t, "at first", first, second, Holding, Ready)
		stranger := &fakePort{t: t, wire: first.wire, own: netip.MustParseAddr("192.0.2.9")}
		for range 20 {
			if err := stranger.send(advertisement{54, 255, advertisementInterval, []netip.Addr{netip.MustParseAddr("192.0.2.53")}}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(advertisementInterval)
			requireStates(t, "while something else uses another router ID", first, second, Holding, Ready)
		}
	})
}

func TestHandoverSurvivesLostPackets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := start(t, 60)
		time.Sleep(10 * time.Second)
		requireStates(t, "at first", first, second, Holding, Ready)
		first.wire.mu.Lock()
		first.wire.losing = 2
		first.wire.mu.Unlock()
		first.silence(true)
		time.Sleep(2100 * time.Millisecond)
		requireStates(t, "2.1 seconds after its DNS stopped", first, second, Unable, Holding)
	})
}

func TestHandoverIsCleanIfTheOthersWereToldOnce(t *testing.T) {
	t.Parallel()
	one, two, three := errors.New("refusal one"), errors.New("refusal two"), errors.New("refusal three")
	for name, test := range map[string]struct {
		refusals []error
		logged   []string
	}{
		"only the first was sent": {[]error{nil, two, three}, nil},
		"only the last was sent":  {[]error{one, two, nil}, nil},
		"none was sent":           {[]error{one, two, three}, []string{"refusal one", "refusal two", "refusal three"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				first, second := start(t, 60)
				time.Sleep(10 * time.Second)
				requireStates(t, "at first", first, second, Holding, Ready)
				first.wire.mu.Lock()
				first.wire.refusals = test.refusals
				first.wire.mu.Unlock()
				first.silence(true)
				time.Sleep(4 * time.Second)
				requireStates(t, "after its DNS stopped", first, second, Unable, Holding)
				log := first.log.String()
				if warned := strings.Contains(log, "not handed over cleanly"); warned != (test.logged != nil) {
					t.Errorf("it warned about the handover: %t, in\n%s", warned, log)
				}
				for _, want := range test.logged {
					if !strings.Contains(log, want) {
						t.Errorf("the log lacks %q:\n%s", want, log)
					}
				}
			})
		})
	}
}

func TestNodeThatCannotAnswerOnTheAddressLeavesItToAnother(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := start(t, 60)
		first.failToServe(errors.New("port 53 is in use"))
		// The preferred node wins the first election 0.1 seconds before the other would.
		time.Sleep(1650 * time.Millisecond)
		requireStates(t, "after it won the election", first, second, Unable, Ready)
		if got := first.Status("v").Problem; got != "port 53 is in use" {
			t.Errorf("the problem of the node is %q", got)
		}
		time.Sleep(200 * time.Millisecond)
		requireStates(t, "after the other node's turn", first, second, Unable, Holding)
		time.Sleep(10 * time.Second)
		requireStates(t, "later", first, second, Ready, Holding)
		first.failToServe(nil)
		time.Sleep(time.Minute)
		requireStates(t, "after the wait, with the port free", first, second, Holding, Ready)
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
