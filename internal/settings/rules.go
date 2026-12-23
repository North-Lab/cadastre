package settings

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/wire"
)

// ForwardingRule sends a domain and everything below it to certain upstreams.
type ForwardingRule struct {
	ID     string `json:"id"`
	Domain string `json:"domain,omitempty"`
	// UpstreamIDs are as they were written. Their order has no meaning.
	UpstreamIDs []string     `json:"upstream_ids,omitempty"`
	Owner       owners.Owner `json:"owner,omitzero"`
}

func (r ForwardingRule) ownedBy(owner owners.Owner) ForwardingRule {
	r.Owner = owner
	return r
}

// Check finds the mistakes that do not depend on what else exists.
func (r ForwardingRule) Check() error {
	if err := CheckRuleDomain(r.Domain); err != nil {
		return err
	}
	if len(r.UpstreamIDs) == 0 {
		return invalid("upstream_ids", errors.New("a rule needs at least one upstream"))
	}
	for i, id := range r.UpstreamIDs {
		if slices.Contains(r.UpstreamIDs[:i], id) {
			return invalid(fmt.Sprintf("upstream_ids[%d]", i), fmt.Errorf("%q is there more than once", id))
		}
	}
	return nil
}

// CheckRuleDomain finds the mistakes in a rule's domain alone.
func CheckRuleDomain(text string) error {
	domain, err := wire.ParseName(text)
	if err != nil {
		return invalid("domain", err)
	}
	below, isWildcard := strings.CutPrefix(string(domain), "*.")
	switch {
	case domain == "." || isWildcard && below == "":
		return invalid("domain", errors.New("a rule cannot cover every name; that is what the default upstreams are for"))
	case isWildcard:
		return invalid("domain", fmt.Errorf("a rule covers everything below its domain already, so write %q", strings.TrimSuffix(below, ".")))
	}
	return nil
}

func (r ForwardingRule) key() wire.Name {
	domain, _ := wire.ParseName(r.Domain)
	return domain.Key()
}

func (r ForwardingRule) checkWriter(writer owners.Owner) error {
	return r.Owner.Check("the forwarding rule", writer)
}

// ForwardingRules returns the rules in the order of their domains.
func (s *Store) ForwardingRules() []ForwardingRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.rules)
}

func (s *Store) ForwardingRule(id string) (ForwardingRule, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i, err := s.findRule(id)
	if err != nil {
		return ForwardingRule{}, err
	}
	return s.rules[i], nil
}

func (s *Store) findRule(id string) (int, error) {
	i := slices.IndexFunc(s.rules, func(r ForwardingRule) bool { return r.ID == id })
	if i < 0 {
		return 0, problem.New(problem.NotFound, "", fmt.Sprintf("there is no forwarding rule with the ID %q", id))
	}
	return i, nil
}

func (s *Store) createRule(wanted ForwardingRule) (ForwardingRule, error) {
	if err := wanted.Check(); err != nil {
		return ForwardingRule{}, err
	}
	if i := s.ruleFor(wanted.key()); i >= 0 {
		existing := s.rules[i]
		if existing.Owner == wanted.Owner && existing.Domain == wanted.Domain && slices.Equal(existing.UpstreamIDs, wanted.UpstreamIDs) {
			return existing, nil
		}
		return ForwardingRule{}, s.domainTaken(i)
	}
	if _, err := s.findRule(wanted.ID); err == nil {
		return ForwardingRule{}, problem.New(problem.Conflict, "", fmt.Sprintf("the ID %q is taken", wanted.ID))
	}
	if err := s.checkUpstreamsExist(wanted); err != nil {
		return ForwardingRule{}, err
	}
	s.setRules(append(slices.Clone(s.rules), wanted))
	return wanted, nil
}

func (s *Store) replaceRule(writer owners.Owner, wanted ForwardingRule) (ForwardingRule, error) {
	i, err := s.findRule(wanted.ID)
	if err != nil {
		return ForwardingRule{}, err
	}
	if err := s.rules[i].checkWriter(writer); err != nil {
		return ForwardingRule{}, err
	}
	if other := s.ruleFor(wanted.key()); other >= 0 && other != i {
		return ForwardingRule{}, s.domainTaken(other)
	}
	if err := s.checkUpstreamsExist(wanted); err != nil {
		return ForwardingRule{}, err
	}
	wanted = wanted.ownedBy(writer)
	rules := slices.Clone(s.rules)
	rules[i] = wanted
	s.setRules(rules)
	return wanted, nil
}

func (s *Store) takeOverRule(writer owners.Owner, id string) (ForwardingRule, error) {
	i, err := s.findRule(id)
	if err != nil {
		return ForwardingRule{}, err
	}
	s.rules = slices.Clone(s.rules)
	s.rules[i].Owner = writer
	return s.rules[i], nil
}

func (s *Store) deleteRule(writer owners.Owner, id string) error {
	i, err := s.findRule(id)
	if err != nil {
		return err
	}
	if err := s.rules[i].checkWriter(writer); err != nil {
		return err
	}
	s.setRules(slices.Delete(slices.Clone(s.rules), i, i+1))
	return nil
}

func (s *Store) ruleFor(domain wire.Name) int {
	return slices.IndexFunc(s.rules, func(r ForwardingRule) bool { return r.key() == domain })
}

func (s *Store) domainTaken(by int) error {
	return problem.New(problem.Conflict, "domain", fmt.Sprintf("another forwarding rule has this domain, with the ID %q, and belongs to %s", s.rules[by].ID, s.rules[by].Owner))
}

func (s *Store) checkUpstreamsExist(r ForwardingRule) error {
	for i, id := range r.UpstreamIDs {
		if _, err := s.find(id); err != nil {
			return invalid(fmt.Sprintf("upstream_ids[%d]", i), err)
		}
	}
	return nil
}

// checkInNoRule refuses to delete an upstream that a rule names. The rule could
// otherwise be left without any, and its questions may go nowhere else.
func (s *Store) checkInNoRule(upstreamID string) error {
	var domains []string
	for _, r := range s.rules {
		if slices.Contains(r.UpstreamIDs, upstreamID) {
			domains = append(domains, fmt.Sprintf("%q", r.Domain))
		}
	}
	if len(domains) == 0 {
		return nil
	}
	return &problem.Problem{
		Kind: problem.Conflict, Type: problem.UpstreamInRule,
		Reason: fmt.Sprintf("forwarding rules name the upstream, for %s; delete them or give them other upstreams first", strings.Join(domains, ", ")),
	}
}

func (s *Store) setRules(rules []ForwardingRule) {
	slices.SortFunc(rules, func(a, b ForwardingRule) int {
		return cmp.Or(strings.Compare(string(a.key()), string(b.key())), strings.Compare(a.ID, b.ID))
	})
	s.rules = rules
	s.setRoutes()
}
