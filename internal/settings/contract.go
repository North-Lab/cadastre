package settings

import (
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Name is the name of this store.
const Name = "settings"

func (c Change) Action() string { return string(c.Operation) }

func (s *Store) Kinds() []audit.Kind {
	return []audit.Kind{
		audit.Upstream, audit.ForwardingRule, audit.ClientAccess, audit.StaleAnswers, audit.AuditRetention, audit.QueryLog, audit.SnapshotSchedule,
	}
}

func upstreamObject(u Upstream) audit.Object { return audit.Object{Kind: audit.Upstream, ID: u.ID} }

func ruleObject(r ForwardingRule) audit.Object {
	return audit.Object{Kind: audit.ForwardingRule, ID: r.ID}
}

// singletonObject is a setting of which there is only one. It has its kind as its ID.
func singletonObject(id string) audit.Object { return audit.Object{Kind: audit.Kind(id), ID: id} }

func (s *Store) Touches(change Change, _ time.Time) (replicated.Touched, error) {
	only := func(object audit.Object) (replicated.Touched, error) {
		return replicated.Touched{Objects: []audit.Object{object}}, nil
	}
	switch change.Operation {
	case CreateClientAccess, ReplaceClientAccess, ResetClientAccess, TakeOverClientAccess:
		return only(singletonObject(ClientAccessID))
	case CreateAuditRetention, ReplaceAuditRetention, ResetAuditRetention, TakeOverAuditRetention:
		return only(singletonObject(AuditRetentionID))
	case CreateSnapshotSchedule, ReplaceSnapshotSchedule, ResetSnapshotSchedule, TakeOverSnapshotSchedule:
		return only(singletonObject(SnapshotScheduleID))
	case CreateStaleAnswers, ReplaceStaleAnswers, ResetStaleAnswers, TakeOverStaleAnswers:
		return only(singletonObject(StaleAnswersID))
	case CreateQueryLog, ReplaceQueryLog, ResetQueryLog, TakeOverQueryLog:
		return only(singletonObject(QueryLogID))
	case CreateUpstream, ReplaceUpstream, DeleteUpstream, TakeOverUpstream:
		if change.Upstream != nil {
			return only(upstreamObject(*change.Upstream))
		}
	case CreateForwardingRule, ReplaceForwardingRule, DeleteForwardingRule, TakeOverForwardingRule:
		if change.ForwardingRule != nil {
			return only(ruleObject(*change.ForwardingRule))
		}
	}
	return replicated.Touched{}, replicated.UnknownOperation(change)
}

func (s *Store) Held(object audit.Object) (replicated.Held, error) {
	switch object.Kind {
	case audit.Upstream:
		upstream, err := s.Upstream(object.ID)
		return replicated.Held{Name: upstream.Name, Value: upstreamValue{upstream, upstream.Protocol, upstream.MixWithEncrypted, upstream.OnlyForRules}}, err
	case audit.ForwardingRule:
		rule, err := s.ForwardingRule(object.ID)
		return replicated.Held{Name: rule.Domain, Value: rule}, err
	case audit.ClientAccess:
		return replicated.Held{Value: clientAccessValue{object.ID, s.ClientAccess()}}, nil
	case audit.StaleAnswers:
		return replicated.Held{Value: staleAnswersValue{object.ID, s.StaleAnswers()}}, nil
	case audit.AuditRetention:
		return replicated.Held{Value: auditRetentionValue{object.ID, s.AuditRetention()}}, nil
	case audit.QueryLog:
		return replicated.Held{Value: queryLogValue{object.ID, s.QueryLog()}}, nil
	case audit.SnapshotSchedule:
		return replicated.Held{Value: snapshotScheduleValue{object.ID, s.SnapshotSchedule()}}, nil
	default:
		return replicated.Held{}, replicated.UnknownKind(object)
	}
}

// upstreamValue always has what the state leaves out for a plain upstream.
type upstreamValue struct {
	Upstream
	Protocol         wire.Protocol `json:"protocol"`
	MixWithEncrypted bool          `json:"mix_with_encrypted"`
	OnlyForRules     bool          `json:"only_for_rules"`
}

type clientAccessValue struct {
	ID string `json:"id"`
	ClientAccess
}

type staleAnswersValue struct {
	ID string `json:"id"`
	StaleAnswers
}

type auditRetentionValue struct {
	ID string `json:"id"`
	AuditRetention
}

type queryLogValue struct {
	ID string `json:"id"`
	QueryLog
}

type snapshotScheduleValue struct {
	ID string `json:"id"`
	SnapshotSchedule
}

func (s *Store) OwnedBy(owner owners.Owner) (owned []audit.Object) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, upstream := range s.upstreams.OwnedBy(owner) {
		owned = append(owned, upstreamObject(upstream))
	}
	for _, rule := range s.rules.OwnedBy(owner) {
		owned = append(owned, ruleObject(rule))
	}
	for _, one := range s.singletons() {
		if one.isOwnedBy(owner) {
			owned = append(owned, singletonObject(one.objectID()))
		}
	}
	return owned
}
