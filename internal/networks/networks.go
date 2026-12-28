// Package networks holds the networks and the client groups, which every part
// of Cadastre shares (ADR 0004). It is part of the replicated state, so the same
// changes in the same order give the same groups on every node.
package networks

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"sync"

	"github.com/North-Lab/cadastre/internal/addresses"
	"github.com/North-Lab/cadastre/internal/objects"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Network is a network as it was written.
type Network struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	AddressRange string `json:"address_range"`
	// Owner, here and below, is the only one who may change the object.
	Owner owners.Owner `json:"owner,omitzero"`
}

// ClientGroup is a client group as it was written. Without a policy, nothing is
// filtered for its clients. This package does not know the policies, only their
// IDs.
type ClientGroup struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	NetworkIDs    []string     `json:"network_ids,omitempty"`
	AddressRanges []string     `json:"address_ranges,omitempty"`
	PolicyID      string       `json:"filtering_policy_id,omitempty"`
	Owner         owners.Owner `json:"owner,omitzero"`
}

func (Network) Kind() string                  { return "network" }
func (n Network) Keys() (id, name string)     { return n.ID, n.Name }
func (n Network) OwnedBy() owners.Owner       { return n.Owner }
func (n Network) SameSettings(o Network) bool { return n.AddressRange == o.AddressRange }

func (n Network) WithOwner(owner owners.Owner) Network {
	n.Owner = owner
	return n
}

func (ClientGroup) Kind() string              { return "client group" }
func (g ClientGroup) Keys() (id, name string) { return g.ID, g.Name }
func (g ClientGroup) OwnedBy() owners.Owner   { return g.Owner }

func (g ClientGroup) SameSettings(o ClientGroup) bool {
	return slices.Equal(g.NetworkIDs, o.NetworkIDs) && slices.Equal(g.AddressRanges, o.AddressRanges) && g.PolicyID == o.PolicyID
}

func (g ClientGroup) WithOwner(owner owners.Owner) ClientGroup {
	g.Owner = owner
	return g
}

func (n Network) Check() error {
	if err := objects.CheckName("a network", n.Name); err != nil {
		return err
	}
	if _, err := addresses.ParseRange(n.AddressRange); err != nil {
		return invalid("address_range", err.Error())
	}
	return nil
}

func (g ClientGroup) Check() error {
	if err := objects.CheckName("a client group", g.Name); err != nil {
		return err
	}
	for i, id := range g.NetworkIDs {
		if slices.Contains(g.NetworkIDs[:i], id) {
			return invalid(fmt.Sprintf("network_ids[%d]", i), fmt.Sprintf("%q is there more than once", id))
		}
	}
	if _, i, err := addresses.ParseRanges(g.AddressRanges); err != nil {
		return invalid(fmt.Sprintf("address_ranges[%d]", i), err.Error())
	}
	return nil
}

// Reader is a Store without the means to change it.
type Reader interface {
	Networks() []Network
	Network(id string) (Network, error)
	ClientGroups() []ClientGroup
	ClientGroup(id string) (ClientGroup, error)
	GroupOf(client netip.Addr) (group ClientGroup, found bool)
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	checkPolicy func(id string) error
	// changing lets one change at a time make the next state. It is apart from mu,
	// because filtering asks for groups while it holds a lock of its own.
	changing sync.Mutex

	mu     sync.RWMutex
	held   state
	ranges []groupRange
}

// state is everything as it was written. Its collections are never changed in
// place, so a copy is a state of its own.
type state struct {
	networks objects.Collection[Network]
	groups   objects.Collection[ClientGroup]
}

// NewStore takes what refuses the ID of a filtering policy that does not exist. It can be
// nil if no group will have a policy.
func NewStore(checkPolicy func(id string) error) *Store { return &Store{checkPolicy: checkPolicy} }

func (s *Store) read() state {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.held
}

func (s *Store) Networks() []Network { return slices.Clone(s.read().networks) }

func (s *Store) Network(id string) (Network, error) { return s.read().networks.Get(id) }

func (s *Store) ClientGroups() []ClientGroup { return slices.Clone(s.read().groups) }

func (s *Store) ClientGroup(id string) (ClientGroup, error) { return s.read().groups.Get(id) }

// GroupOf returns the group that has the most specific range with the client.
func (s *Store) GroupOf(client netip.Addr) (group ClientGroup, found bool) {
	client = addresses.OfClient(client)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.ranges {
		if r.addresses.Contains(client) {
			group, err := s.held.groups.Get(r.groupID)
			return group, err == nil
		}
	}
	return ClientGroup{}, false
}

type groupRange struct {
	addresses netip.Prefix
	groupID   string
}

// rangesOfGroups has the most specific first. It also checks what the objects
// say about each other.
func (s state) rangesOfGroups() ([]groupRange, error) {
	var all []groupRange
	groupOf := map[netip.Prefix]string{}
	for _, g := range s.groups {
		ranges, err := s.rangesOf(g)
		if err != nil {
			return nil, err
		}
		for _, r := range ranges {
			if other, taken := groupOf[r]; taken && other != g.Name {
				return nil, conflict(fmt.Sprintf("the client groups %q and %q both have the range %s, so its clients would be in two groups", other, g.Name, r))
			}
			groupOf[r] = g.Name
			all = append(all, groupRange{r, g.ID})
		}
	}
	slices.SortStableFunc(all, func(a, b groupRange) int { return cmp.Compare(b.addresses.Bits(), a.addresses.Bits()) })
	return all, nil
}

// rangesOf returns the group's own ranges and those of its networks.
func (s state) rangesOf(g ClientGroup) ([]netip.Prefix, error) {
	ranges, _, err := addresses.ParseRanges(g.AddressRanges)
	if err != nil {
		return nil, err
	}
	for i, id := range g.NetworkIDs {
		n, err := s.networks.Get(id)
		if err != nil {
			return nil, invalid(fmt.Sprintf("network_ids[%d]", i), err.Error())
		}
		parsed, err := addresses.ParseRange(n.AddressRange)
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, parsed)
	}
	return ranges, nil
}

type Snapshot struct {
	Networks     []Network     `json:"networks,omitempty"`
	ClientGroups []ClientGroup `json:"client_groups,omitempty"`
}

// IsZero leaves an empty snapshot out of the JSON, which versions from before
// there were networks can then read.
func (s Snapshot) IsZero() bool { return len(s.Networks)+len(s.ClientGroups) == 0 }

func (s *Store) Snapshot() Snapshot {
	held := s.read()
	return Snapshot{held.networks, held.groups}
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces everything and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot, _ replicated.Others) (replace func(), err error) {
	var restored state
	if restored.networks, err = objects.Collect(snapshot.Networks); err != nil {
		return nil, err
	}
	if restored.groups, err = objects.Collect(snapshot.ClientGroups); err != nil {
		return nil, err
	}
	ranges, err := restored.rangesOfGroups()
	if err != nil {
		return nil, fmt.Errorf("client groups: %w", err)
	}
	return func() {
		s.changing.Lock()
		defer s.changing.Unlock()
		s.replace(restored, ranges)
	}, nil
}

func (s *Store) replace(held state, ranges []groupRange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held, s.ranges = held, ranges
}

func invalid(field, reason string) error { return problem.New(problem.Invalid, field, reason) }

func conflict(reason string) error { return problem.New(problem.Conflict, "", reason) }
