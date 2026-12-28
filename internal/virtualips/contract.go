package virtualips

import (
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Name is the name of this store.
const Name = "virtual_ips"

func (c Change) Action() string { return string(c.Operation) }

func (s *Store) Kinds() []audit.Kind { return []audit.Kind{audit.VirtualIP} }

func virtualIPObject(v VirtualIP) audit.Object {
	return audit.Object{Kind: audit.VirtualIP, ID: v.ID}
}

func (s *Store) Touches(change Change, _ time.Time) (replicated.Touched, error) {
	switch change.Operation {
	case Create, Replace, Delete, TakeOver:
		if change.VirtualIP != nil {
			return replicated.Touched{Objects: []audit.Object{virtualIPObject(*change.VirtualIP)}}, nil
		}
	}
	return replicated.Touched{}, replicated.UnknownOperation(change)
}

func (s *Store) Held(object audit.Object) (replicated.Held, error) {
	if object.Kind != audit.VirtualIP {
		return replicated.Held{}, replicated.UnknownKind(object)
	}
	virtualIP, err := s.VirtualIP(object.ID)
	return replicated.Held{Name: virtualIP.Name, Value: virtualIPValue{
		virtualIP, append([]string{}, virtualIP.NodeAddresses...), append([]string{}, virtualIP.PreferredNodes...),
	}}, err
}

// virtualIPValue always has both lists.
type virtualIPValue struct {
	VirtualIP
	NodeAddresses  []string `json:"node_addresses"`
	PreferredNodes []string `json:"preferred_nodes"`
}

func (s *Store) OwnedBy(owner owners.Owner) (owned []audit.Object) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, virtualIP := range s.held.OwnedBy(owner) {
		owned = append(owned, virtualIPObject(virtualIP))
	}
	return owned
}
