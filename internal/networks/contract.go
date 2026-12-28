package networks

import (
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Name is the name of this store.
const Name = "networks"

func (c Change) Action() string { return string(c.Operation) }

func (s *Store) Kinds() []audit.Kind { return []audit.Kind{audit.Network, audit.ClientGroup} }

func networkObject(n Network) audit.Object { return audit.Object{Kind: audit.Network, ID: n.ID} }

func groupObject(g ClientGroup) audit.Object {
	return audit.Object{Kind: audit.ClientGroup, ID: g.ID}
}

func (s *Store) Touches(change Change, _ time.Time) (replicated.Touched, error) {
	switch change.Operation {
	case CreateNetwork, ReplaceNetwork, DeleteNetwork, TakeOverNetwork:
		if change.Network != nil {
			return replicated.Touched{Objects: []audit.Object{networkObject(*change.Network)}}, nil
		}
	case CreateClientGroup, ReplaceClientGroup, DeleteClientGroup, TakeOverClientGroup:
		if change.ClientGroup != nil {
			return replicated.Touched{Objects: []audit.Object{groupObject(*change.ClientGroup)}}, nil
		}
	}
	return replicated.Touched{}, replicated.UnknownOperation(change)
}

func (s *Store) Held(object audit.Object) (replicated.Held, error) {
	switch object.Kind {
	case audit.Network:
		network, err := s.Network(object.ID)
		return replicated.Held{Name: network.Name, Value: network}, err
	case audit.ClientGroup:
		group, err := s.ClientGroup(object.ID)
		return replicated.Held{Name: group.Name, Value: clientGroupValue{
			group, append([]string{}, group.NetworkIDs...), append([]string{}, group.AddressRanges...),
		}}, err
	default:
		return replicated.Held{}, replicated.UnknownKind(object)
	}
}

// clientGroupValue always has both lists.
type clientGroupValue struct {
	ClientGroup
	NetworkIDs    []string `json:"network_ids"`
	AddressRanges []string `json:"address_ranges"`
}

func (s *Store) OwnedBy(owner owners.Owner) (owned []audit.Object) {
	held := s.read()
	for _, network := range held.networks.OwnedBy(owner) {
		owned = append(owned, networkObject(network))
	}
	for _, group := range held.groups.OwnedBy(owner) {
		owned = append(owned, groupObject(group))
	}
	return owned
}
