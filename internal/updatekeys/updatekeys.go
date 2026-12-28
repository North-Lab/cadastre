// Package updatekeys holds the keys that sign DNS updates, what each may
// change, and the signatures that were used lately. It is part of the replicated
// state, so the same changes in the same order give the same keys on every node.
package updatekeys

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Key is an update key as it was written, with its encrypted secret and its
// owner.
type Key struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Algorithm wire.Algorithm `json:"algorithm"`
	Zones     []string       `json:"zones"`
	// Names and Types are nil for a key that may change every name or type.
	Names []string `json:"names,omitempty"`
	Types []string `json:"types,omitempty"`
	// ZoneTransfers lets the key read its zones, all of them and not only the
	// names and types that it may change.
	ZoneTransfers bool `json:"zone_transfers,omitempty"`
	// SealedSecret is empty in a change that keeps the secret.
	SealedSecret string `json:"sealed_secret,omitempty"`
	// SecretVersion increases when the secret changes, so that others can tell
	// without seeing it.
	SecretVersion int64        `json:"secret_version,omitempty"`
	Owner         owners.Owner `json:"owner,omitzero"`
}

// Identity is the owner of what the key creates, which is known by its name
// (ADR 0013). Every spelling of the name gives the same one.
func (k Key) Identity() owners.Owner {
	return owners.Owner{Kind: owners.UpdateKey, Name: strings.ToLower(strings.TrimSuffix(k.Name, "."))}
}

func (k Key) sameSettings(other Key) bool {
	return k.Name == other.Name && k.Algorithm == other.Algorithm && k.SealedSecret == other.SealedSecret &&
		slices.Equal(k.Zones, other.Zones) && slices.Equal(k.Names, other.Names) && slices.Equal(k.Types, other.Types) &&
		k.ZoneTransfers == other.ZoneTransfers
}

// Reader is a Store without the means to change it.
type Reader interface {
	Keys() []Key
	Key(id string) (Key, error)
	Named(name wire.Name) (Key, error)
	Limits(id string) (Key, Limits, error)
	WasUsed(signature string) bool
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	mu   sync.RWMutex
	byID map[string]*key
	// used has the signatures that were used, and until when to remember them.
	used map[string]int64
}

type key struct {
	Key
	// canonicalName is the same for every spelling of the key's name.
	canonicalName wire.Name
	limits        Limits
}

func NewStore() *Store { return &Store{byID: map[string]*key{}, used: map[string]int64{}} }

func (s *Store) Keys() []Key {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := make([]Key, 0, len(s.byID))
	for _, k := range s.byID {
		list = append(list, k.Key)
	}
	slices.SortFunc(list, func(a, b Key) int { return cmp.Compare(a.Identity().Name, b.Identity().Name) })
	return list
}

func (s *Store) Key(id string) (Key, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	found, err := s.key(id)
	if err != nil {
		return Key{}, err
	}
	return found.Key, nil
}

// Named finds a key by its name in any spelling.
func (s *Store) Named(name wire.Name) (Key, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	found := s.named(name.Key())
	if found == nil {
		return Key{}, problem.New(problem.NotFound, "", fmt.Sprintf("there is no update key with the name %q", name))
	}
	return found.Key, nil
}

func (s *Store) key(id string) (*key, error) {
	found, ok := s.byID[id]
	if !ok {
		return nil, problem.New(problem.NotFound, "", fmt.Sprintf("there is no update key with the ID %q", id))
	}
	return found, nil
}

func (s *Store) named(name wire.Name) *key {
	for _, k := range s.byID {
		if k.canonicalName == name {
			return k
		}
	}
	return nil
}

// Limits returns what the key with that ID may change.
func (s *Store) Limits(id string) (Key, Limits, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	found, err := s.key(id)
	if err != nil {
		return Key{}, Limits{}, err
	}
	return found.Key, found.limits, nil
}

// clockTolerance is by how much the clocks of two nodes may differ before one
// forgets a signature that the other still accepts.
const clockTolerance = 5 * time.Minute

// WasUsed reports whether Use would refuse a signature now, and changes nothing.
func (s *Store) WasUsed(signature string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, used := s.used[signature]
	return used
}

// Use remembers a signature until it is too old to be accepted, and reports
// whether it is new. The times are those of the node that got it, so that every
// node decides the same.
func (s *Store) Use(signature string, received, validUntil int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.used, func(_ string, until int64) bool { return until < received })
	if _, again := s.used[signature]; again {
		return false
	}
	s.used[signature] = validUntil + int64(clockTolerance/time.Second)
	return true
}

type Snapshot struct {
	Keys []Key           `json:"keys,omitempty"`
	Used []UsedSignature `json:"used_signatures,omitempty"`
}

type UsedSignature struct {
	Signature string `json:"signature"`
	Until     int64  `json:"until"`
}

func (s *Store) Snapshot() Snapshot {
	var snapshot Snapshot
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, id := range slices.Sorted(maps.Keys(s.byID)) {
		snapshot.Keys = append(snapshot.Keys, s.byID[id].Key)
	}
	for _, signature := range slices.Sorted(maps.Keys(s.used)) {
		snapshot.Used = append(snapshot.Used, UsedSignature{signature, s.used[signature]})
	}
	return snapshot
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces every key and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot, _ replicated.Others) (replace func(), err error) {
	restored := NewStore()
	for _, from := range snapshot.Keys {
		if _, err := restored.Apply(replicated.By(from.Owner), Change{Operation: CreateKey, Key: &from}); err != nil {
			return nil, fmt.Errorf("update key %s: %w", from.ID, err)
		}
		restored.byID[from.ID].SecretVersion = from.SecretVersion
	}
	for _, used := range snapshot.Used {
		restored.used[used.Signature] = used.Until
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.byID, s.used = restored.byID, restored.used
	}, nil
}
