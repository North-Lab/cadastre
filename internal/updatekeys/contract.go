package updatekeys

import (
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Name is the name of this store.
const Name = "update_keys"

func (c Change) Action() string { return string(c.Operation) }

func (s *Store) Kinds() []audit.Kind { return []audit.Kind{audit.UpdateKey} }

func keyObject(k Key) audit.Object { return audit.Object{Kind: audit.UpdateKey, ID: k.ID} }

// Touches does not count a new spelling of the same name as another one, because it
// changes no owner.
func (s *Store) Touches(change Change, _ time.Time) (replicated.Touched, error) {
	switch change.Operation {
	case CreateKey, ReplaceKey, DeleteKey, TakeOverKey:
	default:
		return replicated.Touched{}, replicated.UnknownOperation(change)
	}
	if change.Key == nil {
		return replicated.Touched{}, replicated.UnknownOperation(change)
	}
	touched := replicated.Touched{Objects: []audit.Object{keyObject(*change.Key)}}
	if change.Operation == ReplaceKey {
		if existing, err := s.Key(change.Key.ID); err == nil && existing.Identity() != change.Key.Identity() {
			touched.Renamed = &replicated.Renamed{From: existing.Identity(), To: change.Key.Identity()}
		}
	}
	return touched, nil
}

func (s *Store) Held(object audit.Object) (replicated.Held, error) {
	if object.Kind != audit.UpdateKey {
		return replicated.Held{}, replicated.UnknownKind(object)
	}
	key, err := s.Key(object.ID)
	secret := key.SealedSecret
	key.SealedSecret = ""
	return replicated.Held{Name: key.Name, Value: key, Secret: secret}, err
}

func (s *Store) OwnedBy(owner owners.Owner) (owned []audit.Object) {
	for _, key := range s.Keys() {
		if key.Owner == owner {
			owned = append(owned, keyObject(key))
		}
	}
	return owned
}
