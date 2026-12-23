package settings

import (
	"fmt"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

type ownedSetting[T any] interface {
	Check() error
	owner() owners.Owner
	ownedBy(owners.Owner) T
}

// singleton is a setting of which there is always one: its defaults, which have
// no owner and which anyone may replace, or what an owner set.
type singleton[T ownedSetting[T]] struct {
	id, name string
	defaults func() T
	// set is nil while the defaults apply. What it points to never changes.
	set *T
}

func (s *singleton[T]) get() T {
	if s.set == nil {
		return s.defaults()
	}
	return *s.set
}

// create refuses even the value that is already set, because the setting has no
// ID that tells the writer whether it set it.
func (s *singleton[T]) create(wanted T) (T, error) {
	if s.set != nil {
		var none T
		return none, problem.New(problem.Conflict, "", fmt.Sprintf("%s is already set and belongs to %s, so the defaults no longer apply", s.name, s.get().owner()))
	}
	return s.store(wanted)
}

// replace is by the owner that the wanted value names.
func (s *singleton[T]) replace(wanted T) (T, error) {
	if err := s.checkWriter(wanted.owner()); err != nil {
		var none T
		return none, err
	}
	return s.store(wanted)
}

func (s *singleton[T]) store(wanted T) (T, error) {
	if err := wanted.Check(); err != nil {
		var none T
		return none, err
	}
	s.set = &wanted
	return wanted, nil
}

func (s *singleton[T]) takeOver(writer owners.Owner) (T, error) {
	if s.set == nil {
		var none T
		return none, problem.New(problem.NotFound, "", s.name+" has its defaults, which belong to nobody; set it to own it")
	}
	return s.store(s.get().ownedBy(writer))
}

func (s *singleton[T]) reset(writer owners.Owner) error {
	if err := s.checkWriter(writer); err != nil {
		return err
	}
	s.set = nil
	return nil
}

func (s *singleton[T]) checkWriter(writer owners.Owner) error {
	if s.set == nil {
		return nil
	}
	return s.get().owner().Check(s.name, writer)
}

func (s *singleton[T]) objectID() string { return s.id }

func (s *singleton[T]) isOwnedBy(owner owners.Owner) bool {
	return s.set != nil && s.get().owner() == owner
}

func (s *singleton[T]) renameOwner(from, to owners.Owner) {
	if s.isOwnedBy(from) {
		renamed := s.get().ownedBy(to)
		s.set = &renamed
	}
}
