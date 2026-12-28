package updatekeys

import (
	"errors"
	"fmt"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

type Operation string

const (
	CreateKey   Operation = "create-update-key"
	ReplaceKey  Operation = "replace-update-key"
	DeleteKey   Operation = "delete-update-key"
	TakeOverKey Operation = "take-over-update-key"
)

// Change is one change to the update keys. It is stored in the Raft log, so a
// node must be able to read what an older version wrote. The writer chooses the
// ID of a new key and encrypts its secret, because every node must store the same.
type Change struct {
	Operation Operation `json:"operation"`
	Key       *Key      `json:"key,omitempty"`
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	switch c.Operation {
	case CreateKey, ReplaceKey, DeleteKey, TakeOverKey:
	default:
		return unknownChange(c.Operation)
	}
	if c.Key == nil {
		return fmt.Errorf("the change %q has no key", c.Operation)
	}
	if c.Operation == DeleteKey || c.Operation == TakeOverKey {
		return nil
	}
	if c.Operation == CreateKey && c.Key.SealedSecret == "" {
		return errors.New("the new update key has no secret")
	}
	return c.Key.Check()
}

func unknownChange(o Operation) error { return fmt.Errorf("unknown change %q", o) }

// Apply makes a writer's change, or refuses it and changes nothing. It returns the
// change with the key as it is now stored: a repeated creation returns the key
// that already exists. A deletion returns no key. A refusal is a
// *problem.Problem, and any other error means that this version cannot read the
// change.
//
// Whoever wrote the change checked it, so one that fails its Check has something
// that only another version knows, such as a new algorithm.
func (s *Store) Apply(from replicated.Entry, c Change) (Change, error) {
	writer := from.Writer
	if err := c.Check(); err != nil {
		// Only the text, because wrapping a *problem.Problem would make this a refusal.
		return Change{}, errors.New(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ofKey := func(k Key, err error) (Change, error) { return Change{Operation: c.Operation, Key: &k}, err }
	switch c.Operation {
	case CreateKey:
		return ofKey(s.create(writer, *c.Key))
	case ReplaceKey:
		return ofKey(s.replace(writer, *c.Key))
	case TakeOverKey:
		return ofKey(s.takeOver(writer, c.Key.ID))
	case DeleteKey:
		return Change{Operation: c.Operation}, s.delete(writer, c.Key.ID)
	default:
		return Change{}, unknownChange(c.Operation)
	}
}

func (s *Store) create(writer owners.Owner, wanted Key) (Key, error) {
	parsed, err := parse(wanted)
	if err != nil {
		return Key{}, err
	}
	if existing := s.named(parsed.canonicalName); existing != nil {
		if existing.Owner == writer && existing.sameSettings(wanted) {
			return existing.Key, nil
		}
		return Key{}, nameIsTaken(existing)
	}
	if _, taken := s.byID[wanted.ID]; taken {
		return Key{}, problem.New(problem.Conflict, "", fmt.Sprintf("the ID %q is taken", wanted.ID))
	}
	parsed.Owner, parsed.SecretVersion = writer, 1
	s.byID[wanted.ID] = &parsed
	return parsed.Key, nil
}

func nameIsTaken(existing *key) error {
	return problem.New(problem.Conflict, "name", fmt.Sprintf("an update key with the name %q already exists, with the ID %q, and belongs to %s", existing.Name, existing.ID, existing.Owner))
}

func (s *Store) replace(writer owners.Owner, wanted Key) (Key, error) {
	existing, err := s.key(wanted.ID)
	if err != nil {
		return Key{}, err
	}
	if err := existing.checkWriter(writer); err != nil {
		return Key{}, err
	}
	parsed, err := parse(wanted)
	if err != nil {
		return Key{}, err
	}
	if other := s.named(parsed.canonicalName); other != nil && other != existing {
		return Key{}, nameIsTaken(other)
	}
	parsed.Owner, parsed.SecretVersion = existing.Owner, existing.SecretVersion
	switch wanted.SealedSecret {
	case "":
		parsed.SealedSecret = existing.SealedSecret
	case existing.SealedSecret:
	default:
		parsed.SecretVersion++
	}
	before := existing.Identity()
	*existing = parsed
	s.renameOwner(before, existing.Identity())
	return existing.Key, nil
}

func (s *Store) takeOver(writer owners.Owner, id string) (Key, error) {
	existing, err := s.key(id)
	if err != nil {
		return Key{}, err
	}
	existing.Owner = writer
	return existing.Key, nil
}

func (s *Store) delete(writer owners.Owner, id string) error {
	existing, err := s.key(id)
	if err != nil {
		return err
	}
	if err := existing.checkWriter(writer); err != nil {
		return err
	}
	delete(s.byID, id)
	return nil
}

func (s *Store) RenameOwner(from, to owners.Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renameOwner(from, to)
}

func (s *Store) renameOwner(from, to owners.Owner) {
	for _, k := range s.byID {
		if k.Owner == from {
			k.Owner = to
		}
	}
}

func (k *key) checkWriter(writer owners.Owner) error { return k.Owner.Check("the update key", writer) }
