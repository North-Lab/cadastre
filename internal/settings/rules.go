package settings

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/objects"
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

func (ForwardingRule) Kind() string { return "forwarding rule" }

// Keys has the domain in one spelling as the name, so that no two rules have the
// same one.
func (r ForwardingRule) Keys() (id, name string) { return r.ID, string(r.key()) }
func (ForwardingRule) NameField() string         { return "domain" }
func (r ForwardingRule) OwnedBy() owners.Owner   { return r.Owner }

func (r ForwardingRule) SameSettings(o ForwardingRule) bool {
	return r.Domain == o.Domain && slices.Equal(r.UpstreamIDs, o.UpstreamIDs)
}

func (r ForwardingRule) WithOwner(owner owners.Owner) ForwardingRule {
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

// ForwardingRules returns the rules in the order of their domains.
func (s *Store) ForwardingRules() []ForwardingRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.rules)
}

func (s *Store) ForwardingRule(id string) (ForwardingRule, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rules.Get(id)
}

func (s *Store) changeRules(changed objects.Collection[ForwardingRule], rule ForwardingRule, err error) (ForwardingRule, error) {
	if err == nil {
		err = s.checkUpstreamsExist(rule)
	}
	if err != nil {
		return ForwardingRule{}, err
	}
	s.setRules(changed)
	return rule, nil
}

func (s *Store) deleteRule(writer owners.Owner, id string) error {
	changed, err := s.rules.Delete(writer, id)
	if err != nil {
		return err
	}
	s.setRules(changed)
	return nil
}
func (s *Store) checkUpstreamsExist(r ForwardingRule) error {
	for i, id := range r.UpstreamIDs {
		if _, err := s.upstreams.Get(id); err != nil {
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

func (s *Store) setRules(rules objects.Collection[ForwardingRule]) {
	s.rules = rules
	s.setRoutes()
}
