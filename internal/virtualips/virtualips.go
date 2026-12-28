// Package virtualips holds the virtual IPs of the cluster. It is part of the
// replicated state, so the same changes in the same order give the same ones on
// every node. Which node holds an address is not in it (ADR 0005).
package virtualips

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"sync"

	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/objects"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

const (
	maxRouterID      = 255
	maxTakeBackAfter = 24 * 60 * 60
	// MaxPreferredNodes is how many different priorities internal/vrrp has for them.
	MaxPreferredNodes = 10
	maxNodeAddresses  = 32
)

// VirtualIP is a virtual IP as it was written.
type VirtualIP struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	// RouterID is what VRRP calls the virtual router ID.
	RouterID int `json:"virtual_router_id"`
	// NodeAddresses are the own addresses of all nodes. Without any, nodes use multicast.
	NodeAddresses []string `json:"node_addresses,omitempty"`
	// PreferredNodes has the most preferred node first.
	PreferredNodes []string `json:"preferred_nodes,omitempty"`
	// TakeBackAfter is in seconds.
	TakeBackAfter int `json:"take_back_after"`
	// Owner is the only one who may change the object.
	Owner owners.Owner `json:"owner,omitzero"`
}

func (VirtualIP) Kind() string              { return "virtual IP" }
func (v VirtualIP) Keys() (id, name string) { return v.ID, v.Name }
func (v VirtualIP) OwnedBy() owners.Owner   { return v.Owner }

func (v VirtualIP) SameSettings(o VirtualIP) bool {
	return v.Address == o.Address && v.RouterID == o.RouterID && v.TakeBackAfter == o.TakeBackAfter &&
		slices.Equal(v.NodeAddresses, o.NodeAddresses) && slices.Equal(v.PreferredNodes, o.PreferredNodes)
}

func (v VirtualIP) WithOwner(owner owners.Owner) VirtualIP {
	v.Owner = owner
	return v
}

// Check finds the mistakes that do not depend on what else exists.
func (v VirtualIP) Check() error {
	if err := objects.CheckName("a virtual IP", v.Name); err != nil {
		return err
	}
	address, err := parseAddress(v.Address)
	if err != nil {
		return invalid("address", err)
	}
	if v.RouterID < 1 || v.RouterID > maxRouterID {
		return invalid("virtual_router_id", fmt.Errorf("%d is not from 1 to %d", v.RouterID, maxRouterID))
	}
	if v.TakeBackAfter < 1 || v.TakeBackAfter > maxTakeBackAfter {
		return invalid("take_back_after", fmt.Errorf("%d seconds is not from 1 to %d, which is a day", v.TakeBackAfter, maxTakeBackAfter))
	}
	return cmp.Or(v.checkNodeAddresses(address), v.checkPreferredNodes())
}

func (v VirtualIP) checkNodeAddresses(address netip.Addr) error {
	if len(v.NodeAddresses) > maxNodeAddresses {
		return invalid("node_addresses", fmt.Errorf("there are more than %d", maxNodeAddresses))
	}
	var known []netip.Addr
	for i, text := range v.NodeAddresses {
		node, err := parseAddress(text)
		switch {
		case err != nil:
		case node.Is4() != address.Is4():
			err = fmt.Errorf("%q and the virtual IP are not both IPv4 or both IPv6", text)
		case node == address:
			err = fmt.Errorf("%q is the virtual IP; give the nodes' own addresses", text)
		case slices.Contains(known, node):
			err = fmt.Errorf("%q is there more than once", text)
		}
		if err != nil {
			return invalid(fmt.Sprintf("node_addresses[%d]", i), err)
		}
		known = append(known, node)
	}
	return nil
}

func (v VirtualIP) checkPreferredNodes() error {
	if len(v.PreferredNodes) > MaxPreferredNodes {
		return invalid("preferred_nodes", fmt.Errorf("there are more than %d", MaxPreferredNodes))
	}
	for i, id := range v.PreferredNodes {
		err := nodes.CheckID(id)
		if err == nil && slices.Contains(v.PreferredNodes[:i], id) {
			err = fmt.Errorf("%q is there more than once", id)
		}
		if err != nil {
			return invalid(fmt.Sprintf("preferred_nodes[%d]", i), err)
		}
	}
	return nil
}

func parseAddress(text string) (netip.Addr, error) {
	address, err := netip.ParseAddr(text)
	switch {
	case err != nil:
		return netip.Addr{}, fmt.Errorf("%q is not an IP address, such as 192.0.2.53 or 2001:db8::53", text)
	case address.Is4In6():
		return netip.Addr{}, fmt.Errorf("%q is an IPv4 address; write it as one", text)
	case !address.IsGlobalUnicast() || address.Zone() != "":
		return netip.Addr{}, fmt.Errorf("%q is not an address that other machines can use for one node", text)
	}
	return address, nil
}

// IP is the parsed address of a virtual IP that passed Check.
func (v VirtualIP) IP() netip.Addr { return netip.MustParseAddr(v.Address) }

// NodeIPs are the parsed NodeAddresses of a virtual IP that passed Check.
func (v VirtualIP) NodeIPs() []netip.Addr {
	nodeAddresses := make([]netip.Addr, len(v.NodeAddresses))
	for i, text := range v.NodeAddresses {
		nodeAddresses[i] = netip.MustParseAddr(text)
	}
	return nodeAddresses
}

// Reader is a Store without the means to change it.
type Reader interface {
	VirtualIPs() []VirtualIP
	VirtualIP(id string) (VirtualIP, error)
	// Follow also returns a channel that closes when they may have changed.
	Follow() ([]VirtualIP, <-chan struct{})
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	mu   sync.RWMutex
	held objects.Collection[VirtualIP]
	// changed is closed and replaced at every change.
	changed chan struct{}
}

func NewStore() *Store { return &Store{changed: make(chan struct{})} }

func (s *Store) VirtualIPs() []VirtualIP {
	all, _ := s.Follow()
	return all
}

func (s *Store) VirtualIP(id string) (VirtualIP, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.held.Get(id)
}

func (s *Store) Follow() ([]VirtualIP, <-chan struct{}) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.held), s.changed
}

// Snapshot is empty while there are no virtual IPs, and then stays out of the JSON.
type Snapshot []VirtualIP

func (s Snapshot) IsZero() bool { return len(s) == 0 }

func (s *Store) Snapshot() Snapshot { return Snapshot(s.VirtualIPs()) }

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces everything and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot, _ replicated.Others) (replace func(), err error) {
	restored, err := objects.Collect(snapshot)
	if err != nil {
		return nil, err
	}
	if err := checkTogether(restored); err != nil {
		return nil, fmt.Errorf("virtual IPs: %w", err)
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.replace(restored)
	}, nil
}

// replace needs the lock.
func (s *Store) replace(held objects.Collection[VirtualIP]) {
	s.held = held
	close(s.changed)
	s.changed = make(chan struct{})
}

func checkTogether(all objects.Collection[VirtualIP]) error {
	for i, a := range all {
		for _, b := range all[:i] {
			if a.IP() == b.IP() {
				return problem.New(problem.Conflict, "address", fmt.Sprintf("the virtual IPs %q and %q would both be %s", b.Name, a.Name, a.IP()))
			}
			if a.RouterID == b.RouterID && a.IP().Is4() == b.IP().Is4() {
				return problem.New(problem.Conflict, "virtual_router_id", fmt.Sprintf("the virtual IPs %q and %q would both have the virtual router ID %d", b.Name, a.Name, a.RouterID))
			}
		}
	}
	return nil
}

func invalid(field string, err error) error { return problem.New(problem.Invalid, field, err.Error()) }
