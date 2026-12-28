// Package filtering holds the filtering policies, the subscriptions to the
// blocklists that they use, and which policy the clients in no client group have.
// It is part of the replicated state, so the same changes in the same order give
// the same rules on every node.
package filtering

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"

	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/objects"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// BlockedMailbox is the mailbox in the made-up SOA of a blocked answer. That SOA
// belongs to the blocked name itself, and names it as its own primary server.
const BlockedMailbox = "nobody.invalid."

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
	BlocklistIDs  []string      `json:"blocklist_ids,omitempty"`
	// Owner, here and below, is the only one who may change the object.
	Owner owners.Owner `json:"owner,omitzero"`
}

func (Policy) Kind() string              { return "filtering policy" }
func (p Policy) Keys() (id, name string) { return p.ID, p.Name }
func (p Policy) OwnedBy() owners.Owner   { return p.Owner }

func (p Policy) SameSettings(o Policy) bool {
	return slices.Equal(p.BlocklistIDs, o.BlocklistIDs) && slices.Equal(p.Block, o.Block) && slices.Equal(p.Allow, o.Allow) && p.BlockedAnswer == o.BlockedAnswer
}

func (p Policy) WithOwner(owner owners.Owner) Policy {
	p.Owner = owner
	return p
}

// DefaultPolicyID is the ID of the only default policy there is.
const DefaultPolicyID = "default-filtering-policy"

// DefaultPolicy says which policy the clients in no group have.
type DefaultPolicy struct {
	PolicyID string       `json:"filtering_policy_id"`
	Owner    owners.Owner `json:"owner,omitzero"`
}

// Reader is a Store without the means to change it.
type Reader interface {
	Policies() []Policy
	Policy(id string) (Policy, error)
	DefaultPolicy() DefaultPolicy
	RulesFor(client netip.Addr) *Rules
	Blocklists() []Blocklist
	Blocklist(id string) (Blocklist, error)
	Subscriptions() ([]Blocklist, <-chan struct{})
}

// Groups says which client groups there are.
type Groups interface {
	ClientGroups() []networks.ClientGroup
	GroupOf(client netip.Addr) (group networks.ClientGroup, found bool)
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	groups Groups
	mu     sync.RWMutex
	held   state
	// rules has those of each policy by its ID.
	rules map[string]*Rules
	// changed is closed and replaced at every change.
	changed chan struct{}
}

// state is everything as it was written. Its collections are never changed in
// place, so a copy is a state of its own.
type state struct {
	policies   objects.Collection[Policy]
	blocklists objects.Collection[Blocklist]
	// fallback is nil while clients in no group are not filtered.
	fallback *DefaultPolicy
}

// NewStores returns the client groups and the policies together, because each refers to the
// other: a group has a policy that exists, and no policy goes that a group has.
func NewStores() (*networks.Store, *Store) {
	var policies *Store
	groups := networks.NewStore(func(id string) error { return policies.CheckPolicy(id) })
	policies = NewStore(groups)
	return groups, policies
}

func NewStore(groups Groups) *Store { return &Store{groups: groups, changed: make(chan struct{})} }

func (s *Store) read() state {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.held
}

func (s *Store) Policies() []Policy { return slices.Clone(s.read().policies) }

func (s *Store) Policy(id string) (Policy, error) { return s.read().policies.Get(id) }

// CheckPolicy refuses the ID of a policy that does not exist.
func (s *Store) CheckPolicy(id string) error {
	_, err := s.Policy(id)
	return asField(err)
}

// asField says that a policy was not found because of what a change asked for.
func asField(err error) error {
	if err != nil {
		return invalid("filtering_policy_id", err.Error())
	}
	return nil
}

// DefaultPolicy is empty while there is none.
func (s *Store) DefaultPolicy() DefaultPolicy {
	if fallback := s.read().fallback; fallback != nil {
		return *fallback
	}
	return DefaultPolicy{}
}

var noRules = &Rules{}

// RulesFor returns what the policy of a client says, which is never nil.
func (s *Store) RulesFor(client netip.Addr) *Rules {
	// No policy can be deleted between finding the group and its policy.
	s.mu.RLock()
	defer s.mu.RUnlock()
	policy := ""
	if group, found := s.groups.GroupOf(client); found {
		policy = group.PolicyID
	} else if s.held.fallback != nil {
		policy = s.held.fallback.PolicyID
	}
	if rules, found := s.rules[policy]; found {
		return rules
	}
	return noRules
}

type Snapshot struct {
	Policies      []Policy       `json:"filtering_policies,omitempty"`
	DefaultPolicy *DefaultPolicy `json:"default_filtering_policy,omitempty"`
	Blocklists    []Blocklist    `json:"blocklists,omitempty"`
}

// IsZero leaves an empty snapshot out of the JSON, which versions from before
// there was filtering can then read.
func (s Snapshot) IsZero() bool {
	return len(s.Policies)+len(s.Blocklists) == 0 && s.DefaultPolicy == nil
}

func (s *Store) Snapshot() Snapshot {
	held := s.read()
	return Snapshot{held.policies, held.fallback, held.blocklists}
}

// PrepareRestore reads a snapshot and changes nothing. The client groups are
// those of the same snapshot. The function it returns replaces everything and
// cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot, others replicated.Others) (replace func(), err error) {
	restored := state{fallback: snapshot.DefaultPolicy}
	if restored.policies, err = objects.Collect(snapshot.Policies); err != nil {
		return nil, err
	}
	if restored.blocklists, err = objects.Collect(snapshot.Blocklists); err != nil {
		return nil, err
	}
	rules, err := restored.compile()
	if err != nil {
		return nil, fmt.Errorf("filtering: %w", err)
	}
	groups, err := replicated.Other[networks.Snapshot](others, networks.Name)
	if err != nil {
		return nil, fmt.Errorf("filtering: %w", err)
	}
	for _, g := range groups.ClientGroups {
		if g.PolicyID != "" && rules[g.PolicyID] == nil {
			return nil, fmt.Errorf("the client group %s has the filtering policy %q, which does not exist", g.ID, g.PolicyID)
		}
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.replace(restored, rules)
	}, nil
}

// replace needs the lock.
func (s *Store) replace(held state, rules map[string]*Rules) {
	s.held, s.rules = held, rules
	close(s.changed)
	s.changed = make(chan struct{})
}

func invalid(field, reason string) error { return problem.New(problem.Invalid, field, reason) }

func conflict(reason string) error { return problem.New(problem.Conflict, "", reason) }
