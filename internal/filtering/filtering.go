// Package filtering holds the networks, the client groups and what their
// filtering policies refuse them. It is part of the replicated state, so the
// same changes in the same order give the same rules on every node.
package filtering

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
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
// filtered for its clients.
type ClientGroup struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	NetworkIDs    []string     `json:"network_ids,omitempty"`
	AddressRanges []string     `json:"address_ranges,omitempty"`
	PolicyID      string       `json:"filtering_policy_id,omitempty"`
	Owner         owners.Owner `json:"owner,omitzero"`
}

// BlockedAnswer is what a client gets for a blocked name.
type BlockedAnswer string

const (
	// ZeroAddress answers 0.0.0.0 or ::, and "no data" for other types.
	ZeroAddress BlockedAnswer = "zero-address"
	NXDOMAIN    BlockedAnswer = "nxdomain"
)

// Policy is a filtering policy as it was written.
type Policy struct {
	ID            string        `json:"id"`
	Name          string        `json:"name"`
	Block         []string      `json:"block,omitempty"`
	Allow         []string      `json:"allow,omitempty"`
	BlockedAnswer BlockedAnswer `json:"blocked_answer"`
	Owner         owners.Owner  `json:"owner,omitzero"`
}

// DefaultPolicy says which policy the clients in no group have.
type DefaultPolicy struct {
	PolicyID string       `json:"filtering_policy_id"`
	Owner    owners.Owner `json:"owner,omitzero"`
}

// Reader is a Store without the means to change it.
type Reader interface {
	Networks() []Network
	Network(id string) (Network, error)
	ClientGroups() []ClientGroup
	ClientGroup(id string) (ClientGroup, error)
	Policies() []Policy
	Policy(id string) (Policy, error)
	DefaultPolicy() (policy DefaultPolicy, isSet bool)
	RulesFor(client netip.Addr) *Rules
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	mu    sync.RWMutex
	held  objects
	rules clientRules
}

// objects is everything as it was written. Its collections are never changed in
// place, so a copy is a state of its own.
type objects struct {
	networks collection[Network]
	groups   collection[ClientGroup]
	policies collection[Policy]
	// fallback is nil while clients in no group are not filtered.
	fallback *DefaultPolicy
}

func NewStore() *Store {
	s := &Store{}
	s.rules, _ = s.held.compile()
	return s
}

func (s *Store) read() objects {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.held
}

func (s *Store) Networks() []Network { return slices.Clone(s.read().networks) }

func (s *Store) Network(id string) (Network, error) { return s.read().networks.get(id) }

func (s *Store) ClientGroups() []ClientGroup { return slices.Clone(s.read().groups) }

func (s *Store) ClientGroup(id string) (ClientGroup, error) { return s.read().groups.get(id) }

func (s *Store) Policies() []Policy { return slices.Clone(s.read().policies) }

func (s *Store) Policy(id string) (Policy, error) { return s.read().policies.get(id) }

func (s *Store) DefaultPolicy() (policy DefaultPolicy, isSet bool) {
	if fallback := s.read().fallback; fallback != nil {
		return *fallback, true
	}
	return DefaultPolicy{}, false
}

// RulesFor returns what the policy of a client says, which is never nil.
func (s *Store) RulesFor(client netip.Addr) *Rules {
	s.mu.RLock()
	rules := s.rules
	s.mu.RUnlock()
	return rules.of(client)
}

type Snapshot struct {
	Networks      []Network      `json:"networks,omitempty"`
	ClientGroups  []ClientGroup  `json:"client_groups,omitempty"`
	Policies      []Policy       `json:"filtering_policies,omitempty"`
	DefaultPolicy *DefaultPolicy `json:"default_filtering_policy,omitempty"`
}

// IsZero leaves an empty snapshot out of the JSON, which versions from before
// there was filtering can then read.
func (s Snapshot) IsZero() bool {
	return len(s.Networks)+len(s.ClientGroups)+len(s.Policies) == 0 && s.DefaultPolicy == nil
}

func (s *Store) Snapshot() Snapshot {
	held := s.read()
	return Snapshot{held.networks, held.groups, held.policies, held.fallback}
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces everything and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot) (replace func(), err error) {
	var restored objects
	if restored.networks, err = collect(snapshot.Networks); err != nil {
		return nil, err
	}
	if restored.groups, err = collect(snapshot.ClientGroups); err != nil {
		return nil, err
	}
	if restored.policies, err = collect(snapshot.Policies); err != nil {
		return nil, err
	}
	restored.fallback = snapshot.DefaultPolicy
	rules, err := restored.compile()
	if err != nil {
		return nil, fmt.Errorf("filtering: %w", err)
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.held, s.rules = restored, rules
	}, nil
}

func invalid(field, reason string) error { return problem.New(problem.Invalid, field, reason) }

func conflict(field, reason string) error { return problem.New(problem.Conflict, field, reason) }
