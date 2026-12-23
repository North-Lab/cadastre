package filtering

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

// item is an object with an ID, a name that no other of its kind has, and an
// owner.
type item[T any] interface {
	kind() string
	id() string
	name() string
	owner() owners.Owner
	ownedBy(owner owners.Owner) T
	sameSettings(other T) bool
	Check() error
}

// collection has the objects of one kind in the order of their names. Its
// methods return a changed copy.
type collection[T item[T]] []T

func collect[T item[T]](items []T) (collection[T], error) {
	var all collection[T]
	for _, i := range items {
		if err := i.Check(); err != nil {
			return nil, fmt.Errorf("%s %s: %w", i.kind(), i.id(), err)
		}
		var err error
		if all, _, err = all.create(i.owner(), i); err != nil {
			return nil, fmt.Errorf("%s %s: %w", i.kind(), i.id(), err)
		}
	}
	return all, nil
}

func (c collection[T]) find(id string) (int, error) {
	i := slices.IndexFunc(c, func(i T) bool { return i.id() == id })
	if i < 0 {
		var none T
		return 0, problem.New(problem.NotFound, "", fmt.Sprintf("there is no %s with the ID %q", none.kind(), id))
	}
	return i, nil
}

func (c collection[T]) get(id string) (T, error) {
	i, err := c.find(id)
	if err != nil {
		var none T
		return none, err
	}
	return c[i], nil
}

func (c collection[T]) named(name string) int {
	return slices.IndexFunc(c, func(i T) bool { return i.name() == name })
}

func (c collection[T]) nameTaken(by int) error {
	return conflict("name", fmt.Sprintf("another %s has this name, with the ID %q, and belongs to %s", c[by].kind(), c[by].id(), c[by].owner()))
}

func (c collection[T]) sorted() collection[T] {
	slices.SortFunc(c, func(a, b T) int {
		return cmp.Or(strings.Compare(a.name(), b.name()), strings.Compare(a.id(), b.id()))
	})
	return c
}

// create returns the object that exists if it is the same.
func (c collection[T]) create(writer owners.Owner, wanted T) (collection[T], T, error) {
	wanted = wanted.ownedBy(writer)
	if i := c.named(wanted.name()); i >= 0 {
		if c[i].sameSettings(wanted) && c[i].owner() == writer {
			return c, c[i], nil
		}
		return c, wanted, c.nameTaken(i)
	}
	if _, err := c.find(wanted.id()); err == nil {
		return c, wanted, conflict("", fmt.Sprintf("the ID %q is taken", wanted.id()))
	}
	return append(slices.Clone(c), wanted).sorted(), wanted, nil
}

func (c collection[T]) findOwned(writer owners.Owner, id string) (int, error) {
	i, err := c.find(id)
	if err != nil {
		return 0, err
	}
	return i, c[i].owner().Check("the "+c[i].kind(), writer)
}

func (c collection[T]) replace(writer owners.Owner, wanted T) (collection[T], T, error) {
	i, err := c.findOwned(writer, wanted.id())
	if err != nil {
		return c, wanted, err
	}
	if other := c.named(wanted.name()); other >= 0 && other != i {
		return c, wanted, c.nameTaken(other)
	}
	wanted = wanted.ownedBy(writer)
	changed := slices.Clone(c)
	changed[i] = wanted
	return changed.sorted(), wanted, nil
}

func (c collection[T]) takeOver(writer owners.Owner, id string) (collection[T], T, error) {
	i, err := c.find(id)
	if err != nil {
		var none T
		return c, none, err
	}
	changed := slices.Clone(c)
	changed[i] = changed[i].ownedBy(writer)
	return changed, changed[i], nil
}

func (c collection[T]) delete(writer owners.Owner, id string) (collection[T], error) {
	i, err := c.findOwned(writer, id)
	if err != nil {
		return c, err
	}
	return slices.Delete(slices.Clone(c), i, i+1), nil
}

func (c collection[T]) renameOwner(from, to owners.Owner) collection[T] {
	changed := slices.Clone(c)
	for i := range changed {
		if changed[i].owner() == from {
			changed[i] = changed[i].ownedBy(to)
		}
	}
	return changed
}

var validName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,63}$`)

func checkName(kind, name string) error {
	if !validName.MatchString(name) {
		return invalid("name", fmt.Sprintf("%q is not a name for a %s: use 1 to 63 letters, digits, dots, hyphens and underscores", name, kind))
	}
	return nil
}

func (Network) kind() string          { return "network" }
func (n Network) id() string          { return n.ID }
func (n Network) name() string        { return n.Name }
func (n Network) owner() owners.Owner { return n.Owner }

func (n Network) ownedBy(owner owners.Owner) Network {
	n.Owner = owner
	return n
}

func (n Network) sameSettings(other Network) bool { return n.AddressRange == other.AddressRange }

func (ClientGroup) kind() string          { return "client group" }
func (g ClientGroup) id() string          { return g.ID }
func (g ClientGroup) name() string        { return g.Name }
func (g ClientGroup) owner() owners.Owner { return g.Owner }

func (g ClientGroup) ownedBy(owner owners.Owner) ClientGroup {
	g.Owner = owner
	return g
}

func (g ClientGroup) sameSettings(other ClientGroup) bool {
	return slices.Equal(g.NetworkIDs, other.NetworkIDs) && slices.Equal(g.AddressRanges, other.AddressRanges) && g.PolicyID == other.PolicyID
}

func (Policy) kind() string          { return "filtering policy" }
func (p Policy) id() string          { return p.ID }
func (p Policy) name() string        { return p.Name }
func (p Policy) owner() owners.Owner { return p.Owner }

func (p Policy) ownedBy(owner owners.Owner) Policy {
	p.Owner = owner
	return p
}

func (p Policy) sameSettings(other Policy) bool {
	return slices.Equal(p.Block, other.Block) && slices.Equal(p.Allow, other.Allow) && p.BlockedAnswer == other.BlockedAnswer
}
