package tokens

import (
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Name is the name of this store.
const Name = "api_tokens"

func (c Change) Action() string { return string(c.Operation) }

func (s *Store) Kinds() []audit.Kind { return []audit.Kind{audit.APIToken} }

func tokenObject(t Token) audit.Object { return audit.Object{Kind: audit.APIToken, ID: t.ID} }

func (s *Store) Touches(change Change, _ time.Time) (replicated.Touched, error) {
	switch change.Operation {
	case CreateToken, ReplaceToken, DeleteToken, TakeOverToken:
	default:
		return replicated.Touched{}, replicated.UnknownOperation(change)
	}
	if change.Token == nil {
		return replicated.Touched{}, replicated.UnknownOperation(change)
	}
	touched := replicated.Touched{Objects: []audit.Object{tokenObject(*change.Token)}}
	if change.Operation == ReplaceToken {
		if existing, err := s.Token(change.Token.ID); err == nil && existing.Name != change.Token.Name {
			touched.Renamed = &replicated.Renamed{From: existing.Identity(), To: change.Token.Identity()}
		}
	}
	return touched, nil
}

func (s *Store) Held(object audit.Object) (replicated.Held, error) {
	if object.Kind != audit.APIToken {
		return replicated.Held{}, replicated.UnknownKind(object)
	}
	token, err := s.Token(object.ID)
	secret := token.Hash
	token.Hash = ""
	return replicated.Held{Name: token.Name, Value: token, Secret: secret}, err
}

func (s *Store) OwnedBy(owner owners.Owner) (owned []audit.Object) {
	for _, token := range s.Tokens() {
		if token.Owner == owner {
			owned = append(owned, tokenObject(token))
		}
	}
	return owned
}
