// Package vrrp moves the virtual IPs between the nodes of a cluster with VRRP
// version 3 (RFC 9568). It needs no quorum (ADR 0005).
package vrrp

import (
	"context"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/virtualips"
)

// State is what this node does about a virtual IP.
type State string

const (
	Holding State = "holding"
	// Ready means that this node takes the address when its holder stops.
	Ready State = "ready"
	// Unable means that this node cannot take it, and Status.Problem says why.
	Unable State = "unable"
)

type Status struct {
	State State
	// Problem is why this node cannot take the address, or why others come before it.
	Problem string
}

// Source says which virtual IPs there are.
type Source interface {
	// Follow also returns a channel that closes when they may have changed.
	Follow() ([]virtualips.VirtualIP, <-chan struct{})
}

type Options struct {
	NodeID string
	// Interface is where the virtual IPs go. It is empty for a node that takes none.
	Interface string
	Source    Source
	// Servers are where this node answers DNS, whether it holds an address or not.
	Servers []netip.AddrPort
	// Ask returns an error if the server does not answer.
	Ask func(ctx context.Context, server netip.AddrPort) error
	// Serve starts to answer DNS on an address that this node has just got. It returns
	// the servers that are new, if any, and what stops them. That must not wait for
	// queries that are still being answered, or this node misses the next election.
	Serve func(address netip.Addr) (servers []netip.AddrPort, stop func(), err error)
	// Leader is the ID of the cluster's leader, or empty if this node knows none.
	Leader func() string
	// StateFault is why this node's replicated state stopped (ADR 0002), or nil. Such a node
	// still answers, but from an old state, so any other that can hold an address does.
	StateFault func() error
}

// Manager is safe for concurrent use.
type Manager struct {
	log     *slog.Logger
	options Options
	health  *health
	started chan struct{}
	stopped chan struct{}
	open    func(device string, virtual netip.Addr, nodeAddresses, allVirtual []netip.Addr) (electionPort, error)

	mu       sync.Mutex
	contact  leaderContact
	statuses map[string]Status
}

func New(log *slog.Logger) *Manager {
	return &Manager{
		log: log, started: make(chan struct{}), stopped: make(chan struct{}), statuses: map[string]Status{},
		open: func(device string, virtual netip.Addr, nodeAddresses, allVirtual []netip.Addr) (electionPort, error) {
			return openPort(device, virtual, nodeAddresses, allVirtual)
		},
	}
}

// Start takes part until the context ends. Then it hands every address over.
func (m *Manager) Start(ctx context.Context, options Options) {
	m.options, m.health = options, newHealth(options.Ask)
	m.contact = leaderContact{self: options.NodeID, missingAt: time.Now()}
	close(m.started)
	go m.run(ctx)
}

// Wait returns once this node holds nothing any more.
func (m *Manager) Wait() {
	select {
	case <-m.started:
		<-m.stopped
	default:
	}
}

// Status is what this node does about the virtual IP with this ID.
func (m *Manager) Status(id string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if status, ok := m.statuses[id]; ok {
		if fault := m.options.StateFault(); fault != nil && status.Problem == "" {
			status.Problem = "a node whose replicated state works comes before this one: " + fault.Error()
		}
		return status
	}
	return Status{Unable, "the node has only just learned of it"}
}

func (m *Manager) run(ctx context.Context) {
	defer close(m.stopped)
	var background sync.WaitGroup
	defer background.Wait()
	runners := map[string]*runner{}
	defer func() {
		for _, r := range runners {
			r.stop()
		}
		for _, r := range runners {
			<-r.stopped
		}
	}()
	checking := false
	for {
		wanted, changed := m.options.Source.Follow()
		if len(wanted) > 0 && !checking {
			checking = true
			for _, server := range m.options.Servers {
				background.Go(func() { m.health.watch(ctx, server) })
			}
			background.Go(func() { m.watchLeader(ctx) })
		}
		m.sync(runners, wanted)
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// sync keeps a runner while the address can stay where it is.
func (m *Manager) sync(runners map[string]*runner, wanted []virtualips.VirtualIP) {
	for id, r := range runners {
		i := slices.IndexFunc(wanted, func(v virtualips.VirtualIP) bool { return v.ID == id })
		if i >= 0 && r.adopt(wanted[i]) {
			continue
		}
		r.stop()
		<-r.stopped
		delete(runners, id)
		m.mu.Lock()
		delete(m.statuses, id)
		m.mu.Unlock()
	}
	for _, v := range wanted {
		if runners[v.ID] == nil {
			runners[v.ID] = m.newRunner(v)
		}
	}
}

func (m *Manager) watchLeader(ctx context.Context) {
	for ctx.Err() == nil {
		leader := m.options.Leader()
		m.mu.Lock()
		m.contact.observe(time.Now(), leader)
		m.mu.Unlock()
		select {
		case <-time.After(checkInterval):
		case <-ctx.Done():
		}
	}
}

func (m *Manager) highestPriority() uint8 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.contact.limit(time.Now())
}

func (m *Manager) stateStopped() bool { return m.options.StateFault() != nil }

func (m *Manager) setStatus(id string, status Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[id] = status
}

// addresses are those of all virtual IPs, which are nobody's own.
func (m *Manager) addresses() []netip.Addr {
	all, _ := m.options.Source.Follow()
	addresses := make([]netip.Addr, len(all))
	for i, v := range all {
		addresses[i] = v.IP()
	}
	return addresses
}
