// Package objects holds the rules that every kind of named, owned object in the
// replicated state has in common.
package objects

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

// Object has an ID, a name that no other of its kind has, and an owner.
type Object[T any] interface {
	// Kind is what messages call the object, such as "client group".
	Kind() string
	Keys() (id, name string)
	OwnedBy() owners.Owner
	WithOwner(owner owners.Owner) T
	// SameSettings compares everything but the ID, the name and the owner.
	SameSettings(other T) bool
	Check() error
}

// Collection has the objects of one kind in the order of their names. Its
// methods return a changed copy.
type Collection[T Object[T]] []T

// Collect makes a collection of stored objects, which keep their owners.
func Collect[T Object[T]](stored []T) (Collection[T], error) {
	var all Collection[T]
	for _, one := range stored {
		err := one.Check()
		if err == nil {
			all, _, err = all.Create(one.OwnedBy(), one)
		}
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", one.Kind(), idOf(one), err)
		}
	}
	return all, nil
}

func idOf[T Object[T]](one T) string {
	id, _ := one.Keys()
	return id
}

func nameOf[T Object[T]](one T) string {
	_, name := one.Keys()
	return name
}

func (c Collection[T]) find(id string) (int, error) {
	i := slices.IndexFunc(c, func(one T) bool { return idOf(one) == id })
	if i < 0 {
		var none T
		return 0, problem.New(problem.NotFound, "", fmt.Sprintf("there is no %s with the ID %q", none.Kind(), id))
	}
	return i, nil
}

func (c Collection[T]) Get(id string) (T, error) {
	i, err := c.find(id)
	if err != nil {
		var none T
		return none, err
	}
	return c[i], nil
}

func (c Collection[T]) named(name string) int {
	return slices.IndexFunc(c, func(one T) bool { return nameOf(one) == name })
}

func (c Collection[T]) nameTaken(by int) error {
	field := "name"
	// Some kinds have another field for a name, such as a domain.
	if kind, ok := any(c[by]).(interface{ NameField() string }); ok {
		field = kind.NameField()
	}
	return problem.New(problem.Conflict, field, fmt.Sprintf("another %s has this %s, with the ID %q, and belongs to %s", c[by].Kind(), field, idOf(c[by]), c[by].OwnedBy()))
}

func (c Collection[T]) sorted() Collection[T] {
	slices.SortFunc(c, func(a, b T) int {
		return cmp.Or(strings.Compare(nameOf(a), nameOf(b)), strings.Compare(idOf(a), idOf(b)))
	})
	return c
}

// Create returns the object that exists if it is the same.
func (c Collection[T]) Create(writer owners.Owner, wanted T) (Collection[T], T, error) {
	wanted = wanted.WithOwner(writer)
	if i := c.named(nameOf(wanted)); i >= 0 {
		if c[i].SameSettings(wanted) && c[i].OwnedBy() == writer {
			return c, c[i], nil
		}
		return c, wanted, c.nameTaken(i)
	}
	if _, err := c.find(idOf(wanted)); err == nil {
		return c, wanted, problem.New(problem.Conflict, "", fmt.Sprintf("the ID %q is taken", idOf(wanted)))
	}
	return append(slices.Clone(c), wanted).sorted(), wanted, nil
}

func (c Collection[T]) findOwned(writer owners.Owner, id string) (int, error) {
	i, err := c.find(id)
	if err != nil {
		return 0, err
	}
	return i, c[i].OwnedBy().Check("the "+c[i].Kind(), writer)
}

func (c Collection[T]) Replace(writer owners.Owner, wanted T) (Collection[T], T, error) {
	i, err := c.findOwned(writer, idOf(wanted))
	if err != nil {
		return c, wanted, err
	}
	if other := c.named(nameOf(wanted)); other >= 0 && other != i {
		return c, wanted, c.nameTaken(other)
	}
	wanted = wanted.WithOwner(writer)
	changed := slices.Clone(c)
	changed[i] = wanted
	return changed.sorted(), wanted, nil
}

func (c Collection[T]) TakeOver(writer owners.Owner, id string) (Collection[T], T, error) {
	i, err := c.find(id)
	if err != nil {
		var none T
		return c, none, err
	}
	changed := slices.Clone(c)
	changed[i] = changed[i].WithOwner(writer)
	return changed, changed[i], nil
}

func (c Collection[T]) Delete(writer owners.Owner, id string) (Collection[T], error) {
	i, err := c.findOwned(writer, id)
	if err != nil {
		return c, err
	}
	return slices.Delete(slices.Clone(c), i, i+1), nil
}

// OwnedBy lists what RenameOwner would change.
func (c Collection[T]) OwnedBy(owner owners.Owner) (owned []T) {
	for _, one := range c {
		if one.OwnedBy() == owner {
			owned = append(owned, one)
		}
	}
	return owned
}

func (c Collection[T]) RenameOwner(from, to owners.Owner) Collection[T] {
	changed := slices.Clone(c)
	for i := range changed {
		if changed[i].OwnedBy() == from {
			changed[i] = changed[i].WithOwner(to)
		}
	}
	return changed
}

var validName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,63}$`)

// CheckName refuses a name for an object, which is named as in "a network".
func CheckName(object, name string) error {
	if !validName.MatchString(name) {
		return problem.New(problem.Invalid, "name", fmt.Sprintf("%q is not a name for %s: use 1 to 63 letters, digits, dots, hyphens and underscores", name, object))
	}
	return nil
}
