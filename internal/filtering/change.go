package filtering

import (
	"errors"
	"fmt"
	"slices"

	"github.com/North-Lab/cadastre/internal/addresses"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

type Operation string

const (
	CreateNetwork         Operation = "create-network"
	ReplaceNetwork        Operation = "replace-network"
	DeleteNetwork         Operation = "delete-network"
	TakeOverNetwork       Operation = "take-over-network"
	CreateClientGroup     Operation = "create-client-group"
	ReplaceClientGroup    Operation = "replace-client-group"
	DeleteClientGroup     Operation = "delete-client-group"
	TakeOverClientGroup   Operation = "take-over-client-group"
	CreatePolicy          Operation = "create-filtering-policy"
	ReplacePolicy         Operation = "replace-filtering-policy"
	DeletePolicy          Operation = "delete-filtering-policy"
	TakeOverPolicy        Operation = "take-over-filtering-policy"
	CreateDefaultPolicy   Operation = "create-default-filtering-policy"
	ReplaceDefaultPolicy  Operation = "replace-default-filtering-policy"
	ResetDefaultPolicy    Operation = "reset-default-filtering-policy"
	TakeOverDefaultPolicy Operation = "take-over-default-filtering-policy"
)

// Change is one change to the networks, client groups and policies. It is stored
// in the Raft log, so a node must be able to read what an older version wrote.
// The writer chooses the ID of a new object, because every node must give it the
// same one.
type Change struct {
	Operation     Operation      `json:"operation"`
	Network       *Network       `json:"network,omitempty"`
	ClientGroup   *ClientGroup   `json:"client_group,omitempty"`
	Policy        *Policy        `json:"filtering_policy,omitempty"`
	DefaultPolicy *DefaultPolicy `json:"default_filtering_policy,omitempty"`
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	if err := c.checkForm(); err != nil {
		return err
	}
	switch c.Operation {
	case CreateNetwork, ReplaceNetwork:
		return c.Network.Check()
	case CreateClientGroup, ReplaceClientGroup:
		return c.ClientGroup.Check()
	case CreatePolicy, ReplacePolicy:
		return c.Policy.Check()
	case CreateDefaultPolicy, ReplaceDefaultPolicy:
		return c.DefaultPolicy.Check()
	}
	return nil
}

// checkForm refuses an unknown operation, and one without its object.
func (c Change) checkForm() error {
	hasObject := true
	switch c.Operation {
	case CreateNetwork, ReplaceNetwork, DeleteNetwork, TakeOverNetwork:
		hasObject = c.Network != nil
	case CreateClientGroup, ReplaceClientGroup, DeleteClientGroup, TakeOverClientGroup:
		hasObject = c.ClientGroup != nil
	case CreatePolicy, ReplacePolicy, DeletePolicy, TakeOverPolicy:
		hasObject = c.Policy != nil
	case CreateDefaultPolicy, ReplaceDefaultPolicy:
		hasObject = c.DefaultPolicy != nil
	case ResetDefaultPolicy, TakeOverDefaultPolicy:
	default:
		return unknownChange(c.Operation)
	}
	if !hasObject {
		return fmt.Errorf("the change %q has no object", c.Operation)
	}
	return nil
}

func unknownChange(o Operation) error { return fmt.Errorf("unknown change %q", o) }

func (n Network) Check() error {
	if err := checkName(n.kind(), n.Name); err != nil {
		return err
	}
	if _, err := addresses.ParseRange(n.AddressRange); err != nil {
		return invalid("address_range", err.Error())
	}
	return nil
}

func (g ClientGroup) Check() error {
	if err := checkName(g.kind(), g.Name); err != nil {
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

func (p Policy) Check() error {
	if err := checkName(p.kind(), p.Name); err != nil {
		return err
	}
	if p.BlockedAnswer != ZeroAddress && p.BlockedAnswer != NXDOMAIN {
		return invalid("blocked_answer", fmt.Sprintf("%q is not an answer for a blocked name: use %s or %s", p.BlockedAnswer, ZeroAddress, NXDOMAIN))
	}
	_, err := p.compile()
	return err
}

func (d DefaultPolicy) Check() error {
	if d.PolicyID == "" {
		return invalid("filtering_policy_id", "it is empty; to filter nothing for clients in no group, delete the default instead")
	}
	return nil
}

// Apply makes a writer's change, or refuses it and changes nothing. It returns the
// change with its object as it is now stored: a repeated creation returns the
// object that already exists. A deletion returns no object. A refusal is a
// *problem.Problem, and any other error means that this version cannot read the
// change.
func (s *Store) Apply(writer owners.Owner, c Change) (Change, error) {
	if err := c.Check(); err != nil {
		// Whoever wrote the change checked it, so this version cannot read it. Only
		// the text, because wrapping a *problem.Problem would make this a refusal.
		return Change{}, errors.New(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.held
	applied, err := next.apply(writer, c)
	if err != nil {
		return Change{}, err
	}
	rules, err := next.compile()
	if err != nil {
		return Change{}, err
	}
	s.held, s.rules = next, rules
	return applied, nil
}

func (o *objects) apply(writer owners.Owner, c Change) (Change, error) {
	applied := Change{Operation: c.Operation}
	var network Network
	var group ClientGroup
	var policy Policy
	var err error
	switch c.Operation {
	case CreateNetwork:
		o.networks, network, err = o.networks.create(writer, *c.Network)
		applied.Network = &network
	case ReplaceNetwork:
		o.networks, network, err = o.networks.replace(writer, *c.Network)
		applied.Network = &network
	case TakeOverNetwork:
		o.networks, network, err = o.networks.takeOver(writer, c.Network.ID)
		applied.Network = &network
	case DeleteNetwork:
		if o.networks, err = o.networks.delete(writer, c.Network.ID); err == nil {
			err = o.checkNetworkUnused(c.Network.ID)
		}
	case CreateClientGroup:
		o.groups, group, err = o.groups.create(writer, *c.ClientGroup)
		applied.ClientGroup = &group
	case ReplaceClientGroup:
		o.groups, group, err = o.groups.replace(writer, *c.ClientGroup)
		applied.ClientGroup = &group
	case TakeOverClientGroup:
		o.groups, group, err = o.groups.takeOver(writer, c.ClientGroup.ID)
		applied.ClientGroup = &group
	case DeleteClientGroup:
		o.groups, err = o.groups.delete(writer, c.ClientGroup.ID)
	case CreatePolicy:
		o.policies, policy, err = o.policies.create(writer, *c.Policy)
		applied.Policy = &policy
	case ReplacePolicy:
		o.policies, policy, err = o.policies.replace(writer, *c.Policy)
		applied.Policy = &policy
	case TakeOverPolicy:
		o.policies, policy, err = o.policies.takeOver(writer, c.Policy.ID)
		applied.Policy = &policy
	case DeletePolicy:
		if o.policies, err = o.policies.delete(writer, c.Policy.ID); err == nil {
			err = o.checkPolicyUnused(c.Policy.ID)
		}
	case CreateDefaultPolicy:
		if o.fallback != nil {
			return Change{}, conflict("", fmt.Sprintf("the default filtering policy is already set and belongs to %s", o.fallback.Owner))
		}
		o.fallback = &DefaultPolicy{c.DefaultPolicy.PolicyID, writer}
		applied.DefaultPolicy = o.fallback
	case ReplaceDefaultPolicy:
		if err := o.checkDefaultWriter(writer); err != nil {
			return Change{}, err
		}
		o.fallback = &DefaultPolicy{c.DefaultPolicy.PolicyID, writer}
		applied.DefaultPolicy = o.fallback
	case TakeOverDefaultPolicy:
		if o.fallback == nil {
			return Change{}, problem.New(problem.NotFound, "", "there is no default filtering policy, so it belongs to nobody; set it to own it")
		}
		o.fallback = &DefaultPolicy{o.fallback.PolicyID, writer}
		applied.DefaultPolicy = o.fallback
	case ResetDefaultPolicy:
		if err := o.checkDefaultWriter(writer); err != nil {
			return Change{}, err
		}
		o.fallback = nil
	default:
		err = unknownChange(c.Operation)
	}
	return applied, err
}

// checkDefaultWriter lets anyone set the default while there is none.
func (o *objects) checkDefaultWriter(writer owners.Owner) error {
	if o.fallback == nil {
		return nil
	}
	return o.fallback.Owner.Check("the default filtering policy", writer)
}

func (o *objects) checkNetworkUnused(id string) error {
	for _, g := range o.groups {
		if slices.Contains(g.NetworkIDs, id) {
			return conflict("", fmt.Sprintf("the client group %q has this network; take it out of the group first", g.Name))
		}
	}
	return nil
}

func (o *objects) checkPolicyUnused(id string) error {
	for _, g := range o.groups {
		if g.PolicyID == id {
			return conflict("", fmt.Sprintf("the client group %q has this filtering policy; give the group another one first", g.Name))
		}
	}
	if o.fallback != nil && o.fallback.PolicyID == id {
		return conflict("", "this filtering policy is the default; change the default first")
	}
	return nil
}

func (s *Store) RenameOwner(from, to owners.Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held.networks = s.held.networks.renameOwner(from, to)
	s.held.groups = s.held.groups.renameOwner(from, to)
	s.held.policies = s.held.policies.renameOwner(from, to)
	if fallback := s.held.fallback; fallback != nil && fallback.Owner == from {
		s.held.fallback = &DefaultPolicy{fallback.PolicyID, to}
	}
}
