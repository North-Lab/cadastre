package identity

import (
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Name is the name of this store.
const Name = "identity"

func (c Change) Action() string { return string(c.Operation) }

func (s *Store) Kinds() []audit.Kind { return []audit.Kind{audit.IdentityProvider, audit.Session} }

var providerObject = audit.Object{Kind: audit.IdentityProvider, ID: ProviderID}

func sessionObject(s Session) audit.Object { return audit.Object{Kind: audit.Session, ID: s.ID} }

// Touches includes the sessions that a change can end. One that has expired is only
// forgotten, and nobody ended it, so it is left out.
func (s *Store) Touches(change Change, at time.Time) (replicated.Touched, error) {
	var touched []audit.Object
	var ends func(Session) bool
	switch change.Operation {
	case CreateProvider, TakeOverProvider:
		return replicated.Touched{Objects: []audit.Object{providerObject}}, nil
	case ReplaceProvider, DeleteProvider:
		touched = []audit.Object{providerObject}
		ends = func(Session) bool { return true }
	case CreateSession, DeleteSession:
		if change.Session == nil {
			return replicated.Touched{}, replicated.UnknownOperation(change)
		}
		touched = []audit.Object{sessionObject(*change.Session)}
		// A new session can push out the oldest one of the same person.
		ends = func(session Session) bool {
			return change.Operation == CreateSession && session.Subject == change.Session.Subject && session.ID != change.Session.ID
		}
	default:
		return replicated.Touched{}, replicated.UnknownOperation(change)
	}
	for _, session := range s.Sessions() {
		if ends(session) && at.Before(session.ExpiresAt) {
			touched = append(touched, sessionObject(session))
		}
	}
	return replicated.Touched{Objects: touched}, nil
}

func (s *Store) Held(object audit.Object) (replicated.Held, error) {
	switch object.Kind {
	case audit.Session:
		session, err := s.Session(object.ID)
		return replicated.Held{Name: session.Identity().Name, Value: sessionValue{session.Subject, session.ExpiresAt}, Secret: session.Hash}, err
	case audit.IdentityProvider:
		provider, err := s.Provider()
		return replicated.Held{Value: providerValue{
			object.ID, provider, append([]string{}, provider.AdminGroups...), append([]string{}, provider.ReadOnlyGroups...),
		}}, err
	default:
		return replicated.Held{}, replicated.UnknownKind(object)
	}
}

// providerValue always has both lists of groups.
type providerValue struct {
	ID string `json:"id"`
	Provider
	AdminGroups    []string `json:"admin_groups"`
	ReadOnlyGroups []string `json:"read_only_groups"`
}

// sessionValue leaves out the person's groups, which the API shows to nobody, and
// the role, which the provider's settings can change without a change of the session.
type sessionValue struct {
	Subject   string    `json:"subject"`
	ExpiresAt time.Time `json:"expires_at"`
}

// OwnedBy has at most the provider, because a session has no owner.
func (s *Store) OwnedBy(owner owners.Owner) []audit.Object {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.provider == nil || s.provider.Owner != owner {
		return nil
	}
	return []audit.Object{providerObject}
}
