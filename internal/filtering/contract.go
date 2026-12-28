package filtering

import (
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Name is the name of this store.
const Name = "filtering"

func (c Change) Action() string { return string(c.Operation) }

func (s *Store) Kinds() []audit.Kind {
	return []audit.Kind{audit.FilteringPolicy, audit.DefaultFilteringPolicy, audit.Blocklist}
}

func policyObject(p Policy) audit.Object {
	return audit.Object{Kind: audit.FilteringPolicy, ID: p.ID}
}

func blocklistObject(b Blocklist) audit.Object {
	return audit.Object{Kind: audit.Blocklist, ID: b.ID}
}

var defaultPolicyObject = audit.Object{Kind: audit.DefaultFilteringPolicy, ID: DefaultPolicyID}

func (s *Store) Touches(change Change, _ time.Time) (replicated.Touched, error) {
	switch change.Operation {
	case CreatePolicy, ReplacePolicy, DeletePolicy, TakeOverPolicy:
		if change.Policy != nil {
			return replicated.Touched{Objects: []audit.Object{policyObject(*change.Policy)}}, nil
		}
	case CreateDefaultPolicy, ReplaceDefaultPolicy, ResetDefaultPolicy, TakeOverDefaultPolicy:
		return replicated.Touched{Objects: []audit.Object{defaultPolicyObject}}, nil
	case CreateBlocklist, ReplaceBlocklist, DeleteBlocklist, TakeOverBlocklist:
		if change.Blocklist != nil {
			return replicated.Touched{Objects: []audit.Object{blocklistObject(*change.Blocklist)}}, nil
		}
	}
	return replicated.Touched{}, replicated.UnknownOperation(change)
}

func (s *Store) Held(object audit.Object) (replicated.Held, error) {
	switch object.Kind {
	case audit.FilteringPolicy:
		policy, err := s.Policy(object.ID)
		return replicated.Held{Name: policy.Name, Value: policyValue{
			policy, append([]string{}, policy.Block...), append([]string{}, policy.Allow...),
		}}, err
	case audit.Blocklist:
		list, err := s.Blocklist(object.ID)
		return replicated.Held{Name: list.Name, Value: list}, err
	case audit.DefaultFilteringPolicy:
		fallback := s.DefaultPolicy()
		return replicated.Held{Value: defaultPolicyValue{object.ID, fallback.PolicyID, fallback.Owner}}, nil
	default:
		return replicated.Held{}, replicated.UnknownKind(object)
	}
}

// policyValue always has both lists of domains. It leaves out the blocklists while
// there are none, so that only a change which an older node stops at can write
// them, and no node keeps another history (ADR 0016).
type policyValue struct {
	Policy
	Block []string `json:"block"`
	Allow []string `json:"allow"`
}

type defaultPolicyValue struct {
	ID       string       `json:"id"`
	PolicyID string       `json:"filtering_policy_id,omitempty"`
	Owner    owners.Owner `json:"owner,omitzero"`
}

func (s *Store) OwnedBy(owner owners.Owner) (owned []audit.Object) {
	held := s.read()
	for _, policy := range held.policies.OwnedBy(owner) {
		owned = append(owned, policyObject(policy))
	}
	for _, list := range held.blocklists.OwnedBy(owner) {
		owned = append(owned, blocklistObject(list))
	}
	if held.fallback != nil && held.fallback.Owner == owner {
		owned = append(owned, defaultPolicyObject)
	}
	return owned
}
