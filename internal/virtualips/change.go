package virtualips

import (
	"errors"
	"fmt"

	"github.com/North-Lab/cadastre/internal/objects"
	"github.com/North-Lab/cadastre/internal/owners"
)

type Operation string

const (
	Create   Operation = "create-virtual-ip"
	Replace  Operation = "replace-virtual-ip"
	Delete   Operation = "delete-virtual-ip"
	TakeOver Operation = "take-over-virtual-ip"
)

// Change is one change to the virtual IPs. It is stored in the Raft log, so a node
// must be able to read what an older version wrote. The writer chooses the ID of
// a new object, because every node must give it the same one.
type Change struct {
	Operation Operation  `json:"operation"`
	VirtualIP *VirtualIP `json:"virtual_ip,omitempty"`
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	switch c.Operation {
	case Create, Replace, Delete, TakeOver:
	default:
		return unknownChange(c.Operation)
	}
	if c.VirtualIP == nil {
		return fmt.Errorf("the change %q has no object", c.Operation)
	}
	if c.Operation == Create || c.Operation == Replace {
		return c.VirtualIP.Check()
	}
	return nil
}

func unknownChange(o Operation) error { return fmt.Errorf("unknown change %q", o) }

// Apply makes a writer's change, or refuses it and changes nothing. It returns the
// change with its object as it is now stored: a repeated creation returns the
// object that already exists. A deletion returns no object. A refusal is a
// *problem.Problem, and any other error means that this version cannot read the
// change.
func (s *Store) Apply(writer owners.Owner, c Change) (Change, error) {
	if err := c.Check(); err != nil {
		// Whoever wrote the change checked it, so this version cannot read it. Only
		// the text, because wrapping a *problem.Problem would make this a refusal.
		return Change{}, errors.New(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next, applied, err := apply(s.held, writer, c)
	if err == nil {
		err = checkTogether(next)
	}
	if err != nil {
		return Change{}, err
	}
	s.replace(next)
	return applied, nil
}

func apply(held objects.Collection[VirtualIP], writer owners.Owner, c Change) (next objects.Collection[VirtualIP], applied Change, err error) {
	var changed VirtualIP
	switch c.Operation {
	case Create:
		next, changed, err = held.Create(writer, *c.VirtualIP)
	case Replace:
		next, changed, err = held.Replace(writer, *c.VirtualIP)
	case TakeOver:
		next, changed, err = held.TakeOver(writer, c.VirtualIP.ID)
	case Delete:
		next, err = held.Delete(writer, c.VirtualIP.ID)
		return next, Change{Operation: c.Operation}, err
	default:
		err = unknownChange(c.Operation)
	}
	return next, Change{Operation: c.Operation, VirtualIP: &changed}, err
}

// OwnedBy lists what RenameOwner would change.
func (s *Store) OwnedBy(owner owners.Owner) []VirtualIP {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.held.OwnedBy(owner)
}

func (s *Store) RenameOwner(from, to owners.Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replace(s.held.RenameOwner(from, to))
}
