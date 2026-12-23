package networks

import (
	"errors"
	"fmt"
	"slices"

	"github.com/North-Lab/cadastre/internal/owners"
)

type Operation string

const (
	CreateNetwork       Operation = "create-network"
	ReplaceNetwork      Operation = "replace-network"
	DeleteNetwork       Operation = "delete-network"
	TakeOverNetwork     Operation = "take-over-network"
	CreateClientGroup   Operation = "create-client-group"
	ReplaceClientGroup  Operation = "replace-client-group"
	DeleteClientGroup   Operation = "delete-client-group"
	TakeOverClientGroup Operation = "take-over-client-group"
)

// Change is one change to the networks and client groups. It is stored in the
// Raft log, so a node must be able to read what an older version wrote. The
// writer chooses the ID of a new object, because every node must give it the
// same one.
type Change struct {
	Operation   Operation    `json:"operation"`
	Network     *Network     `json:"network,omitempty"`
	ClientGroup *ClientGroup `json:"client_group,omitempty"`
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	if err := c.checkForm(); err != nil {
		return err
	}
	switch c.Operation {
	case CreateNetwork, ReplaceNetwork:
		return c.Network.Check()
	case CreateClientGroup, ReplaceClientGroup:
		return c.ClientGroup.Check()
	}
	return nil
}

// checkForm refuses an unknown operation, and one without its object.
func (c Change) checkForm() error {
	hasObject := true
	switch c.Operation {
	case CreateNetwork, ReplaceNetwork, DeleteNetwork, TakeOverNetwork:
		hasObject = c.Network != nil
	case CreateClientGroup, ReplaceClientGroup, DeleteClientGroup, TakeOverClientGroup:
		hasObject = c.ClientGroup != nil
	default:
		return unknownChange(c.Operation)
	}
	if !hasObject {
		return fmt.Errorf("the change %q has no object", c.Operation)
	}
	return nil
}

func unknownChange(o Operation) error { return fmt.Errorf("unknown change %q", o) }

// Apply makes a writer's change, or refuses it and changes nothing. It returns the
// change with its object as it is now stored: a repeated creation returns the
// object that already exists. A deletion returns no object. A refusal is a
// *problem.Problem, and any other error means that this version cannot read the
// change. checkPolicy refuses the ID of a filtering policy that does not exist.
func (s *Store) Apply(writer owners.Owner, c Change, checkPolicy func(id string) error) (Change, error) {
	if err := c.Check(); err != nil {
		// Whoever wrote the change checked it, so this version cannot read it. Only
		// the text, because wrapping a *problem.Problem would make this a refusal.
		return Change{}, errors.New(err.Error())
	}
	s.changing.Lock()
	defer s.changing.Unlock()
	next := s.read()
	applied, err := next.apply(writer, c)
	if err != nil {
		return Change{}, err
	}
	if applied.ClientGroup != nil && applied.ClientGroup.PolicyID != "" {
		if err := checkPolicy(applied.ClientGroup.PolicyID); err != nil {
			return Change{}, err
		}
	}
	ranges, err := next.rangesOfGroups()
	if err != nil {
		return Change{}, err
	}
	s.replace(next, ranges)
	return applied, nil
}

func (s *state) apply(writer owners.Owner, c Change) (Change, error) {
	applied := Change{Operation: c.Operation}
	var network Network
	var group ClientGroup
	var err error
	switch c.Operation {
	case CreateNetwork:
		s.networks, network, err = s.networks.Create(writer, *c.Network)
		applied.Network = &network
	case ReplaceNetwork:
		s.networks, network, err = s.networks.Replace(writer, *c.Network)
		applied.Network = &network
	case TakeOverNetwork:
		s.networks, network, err = s.networks.TakeOver(writer, c.Network.ID)
		applied.Network = &network
	case DeleteNetwork:
		if s.networks, err = s.networks.Delete(writer, c.Network.ID); err == nil {
			err = s.checkNetworkUnused(c.Network.ID)
		}
	case CreateClientGroup:
		s.groups, group, err = s.groups.Create(writer, *c.ClientGroup)
		applied.ClientGroup = &group
	case ReplaceClientGroup:
		s.groups, group, err = s.groups.Replace(writer, *c.ClientGroup)
		applied.ClientGroup = &group
	case TakeOverClientGroup:
		s.groups, group, err = s.groups.TakeOver(writer, c.ClientGroup.ID)
		applied.ClientGroup = &group
	case DeleteClientGroup:
		s.groups, err = s.groups.Delete(writer, c.ClientGroup.ID)
	default:
		err = unknownChange(c.Operation)
	}
	return applied, err
}

func (s *state) checkNetworkUnused(id string) error {
	for _, g := range s.groups {
		if slices.Contains(g.NetworkIDs, id) {
			return conflict(fmt.Sprintf("the client group %q has this network; take it out of the group first", g.Name))
		}
	}
	return nil
}

// OwnedBy lists what RenameOwner would change.
func (s *Store) OwnedBy(owner owners.Owner) ([]Network, []ClientGroup) {
	held := s.read()
	return held.networks.OwnedBy(owner), held.groups.OwnedBy(owner)
}

func (s *Store) RenameOwner(from, to owners.Owner) {
	s.changing.Lock()
	defer s.changing.Unlock()
	next := s.read()
	next.networks = next.networks.RenameOwner(from, to)
	next.groups = next.groups.RenameOwner(from, to)
	s.replace(next, s.ranges)
}
