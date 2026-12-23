package filtering

import (
	"errors"
	"fmt"
	"slices"

	"github.com/North-Lab/cadastre/internal/objects"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

type Operation string

const (
	CreatePolicy          Operation = "create-filtering-policy"
	ReplacePolicy         Operation = "replace-filtering-policy"
	DeletePolicy          Operation = "delete-filtering-policy"
	TakeOverPolicy        Operation = "take-over-filtering-policy"
	CreateDefaultPolicy   Operation = "create-default-filtering-policy"
	ReplaceDefaultPolicy  Operation = "replace-default-filtering-policy"
	ResetDefaultPolicy    Operation = "reset-default-filtering-policy"
	TakeOverDefaultPolicy Operation = "take-over-default-filtering-policy"
	CreateBlocklist       Operation = "create-blocklist"
	ReplaceBlocklist      Operation = "replace-blocklist"
	DeleteBlocklist       Operation = "delete-blocklist"
	TakeOverBlocklist     Operation = "take-over-blocklist"
)

// Change is one change to the policies, the default or the blocklists. It is
// stored in the Raft log, so a node must be able to read what an older version
// wrote. The writer chooses the ID of a new object, because every node must give
// it the same one.
type Change struct {
	Operation     Operation      `json:"operation"`
	Policy        *Policy        `json:"filtering_policy,omitempty"`
	DefaultPolicy *DefaultPolicy `json:"default_filtering_policy,omitempty"`
	Blocklist     *Blocklist     `json:"blocklist,omitempty"`
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	if err := c.checkForm(); err != nil {
		return err
	}
	switch c.Operation {
	case CreatePolicy, ReplacePolicy:
		return c.Policy.Check()
	case CreateDefaultPolicy, ReplaceDefaultPolicy:
		return c.DefaultPolicy.Check()
	case CreateBlocklist, ReplaceBlocklist:
		return c.Blocklist.Check()
	}
	return nil
}

// checkForm refuses an unknown operation, and one without its object.
func (c Change) checkForm() error {
	hasObject := true
	switch c.Operation {
	case CreatePolicy, ReplacePolicy, DeletePolicy, TakeOverPolicy:
		hasObject = c.Policy != nil
	case CreateDefaultPolicy, ReplaceDefaultPolicy:
		hasObject = c.DefaultPolicy != nil
	case CreateBlocklist, ReplaceBlocklist, DeleteBlocklist, TakeOverBlocklist:
		hasObject = c.Blocklist != nil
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

func (p Policy) Check() error {
	if err := objects.CheckName("a filtering policy", p.Name); err != nil {
		return err
	}
	if p.BlockedAnswer != ZeroAddress && p.BlockedAnswer != NXDOMAIN {
		return invalid("blocked_answer", fmt.Sprintf("%q is not an answer for a blocked name: use %s or %s", p.BlockedAnswer, ZeroAddress, NXDOMAIN))
	}
	for i, id := range p.BlocklistIDs {
		if slices.Contains(p.BlocklistIDs[:i], id) {
			return invalid(fmt.Sprintf("blocklist_ids[%d]", i), fmt.Sprintf("%q is there more than once", id))
		}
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
	applied, err := next.apply(writer, c, s.groups)
	if err != nil {
		return Change{}, err
	}
	rules, err := next.compile()
	if err != nil {
		return Change{}, err
	}
	s.replace(next, rules)
	return applied, nil
}

func (s *state) apply(writer owners.Owner, c Change, groups Groups) (Change, error) {
	applied := Change{Operation: c.Operation}
	var policy Policy
	var list Blocklist
	var err error
	switch c.Operation {
	case CreatePolicy:
		s.policies, policy, err = s.policies.Create(writer, *c.Policy)
		applied.Policy = &policy
	case ReplacePolicy:
		s.policies, policy, err = s.policies.Replace(writer, *c.Policy)
		applied.Policy = &policy
	case TakeOverPolicy:
		s.policies, policy, err = s.policies.TakeOver(writer, c.Policy.ID)
		applied.Policy = &policy
	case DeletePolicy:
		if s.policies, err = s.policies.Delete(writer, c.Policy.ID); err == nil {
			err = s.checkPolicyUnused(c.Policy.ID, groups)
		}
	case CreateDefaultPolicy:
		if s.fallback != nil {
			return Change{}, conflict(fmt.Sprintf("the default filtering policy is already set and belongs to %s", s.fallback.Owner))
		}
		s.fallback = &DefaultPolicy{c.DefaultPolicy.PolicyID, writer}
		applied.DefaultPolicy = s.fallback
	case ReplaceDefaultPolicy:
		if err := s.checkDefaultWriter(writer); err != nil {
			return Change{}, err
		}
		s.fallback = &DefaultPolicy{c.DefaultPolicy.PolicyID, writer}
		applied.DefaultPolicy = s.fallback
	case TakeOverDefaultPolicy:
		if s.fallback == nil {
			return Change{}, problem.New(problem.NotFound, "", "there is no default filtering policy, so it belongs to nobody; set it to own it")
		}
		s.fallback = &DefaultPolicy{s.fallback.PolicyID, writer}
		applied.DefaultPolicy = s.fallback
	case ResetDefaultPolicy:
		if err := s.checkDefaultWriter(writer); err != nil {
			return Change{}, err
		}
		s.fallback = nil
	case CreateBlocklist:
		s.blocklists, list, err = s.blocklists.Create(writer, *c.Blocklist)
		applied.Blocklist = &list
	case ReplaceBlocklist:
		s.blocklists, list, err = s.blocklists.Replace(writer, *c.Blocklist)
		applied.Blocklist = &list
	case TakeOverBlocklist:
		s.blocklists, list, err = s.blocklists.TakeOver(writer, c.Blocklist.ID)
		applied.Blocklist = &list
	case DeleteBlocklist:
		if s.blocklists, err = s.blocklists.Delete(writer, c.Blocklist.ID); err == nil {
			err = s.checkBlocklistUnused(c.Blocklist.ID)
		}
	default:
		err = unknownChange(c.Operation)
	}
	return applied, err
}

// checkDefaultWriter lets anyone set the default while there is none.
func (s *state) checkDefaultWriter(writer owners.Owner) error {
	if s.fallback == nil {
		return nil
	}
	return s.fallback.Owner.Check("the default filtering policy", writer)
}

func (s *state) checkPolicyUnused(id string, groups Groups) error {
	for _, g := range groups.ClientGroups() {
		if g.PolicyID == id {
			return conflict(fmt.Sprintf("the client group %q has this filtering policy; give the group another one first", g.Name))
		}
	}
	if s.fallback != nil && s.fallback.PolicyID == id {
		return conflict("this filtering policy is the default; change the default first")
	}
	return nil
}

func (s *state) checkBlocklistUnused(id string) error {
	for _, p := range s.policies {
		if slices.Contains(p.BlocklistIDs, id) {
			return conflict(fmt.Sprintf("the filtering policy %q has this blocklist; take it out of the policy first", p.Name))
		}
	}
	return nil
}

// OwnedBy lists what RenameOwner would change.
func (s *Store) OwnedBy(owner owners.Owner) (policies []Policy, lists []Blocklist, ownsDefault bool) {
	held := s.read()
	return held.policies.OwnedBy(owner), held.blocklists.OwnedBy(owner), held.fallback != nil && held.fallback.Owner == owner
}

func (s *Store) RenameOwner(from, to owners.Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.held
	next.policies = next.policies.RenameOwner(from, to)
	next.blocklists = next.blocklists.RenameOwner(from, to)
	if fallback := next.fallback; fallback != nil && fallback.Owner == from {
		next.fallback = &DefaultPolicy{fallback.PolicyID, to}
	}
	s.replace(next, s.rules)
}
