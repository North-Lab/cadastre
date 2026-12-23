// Package zones holds the zones and their record sets, and finds the answer to
// a question about them. It is part of the replicated state, so the same
// changes in the same order give the same zones on every node.
package zones

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Zone is a zone as it was written, with its serial number and its owner.
type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Overlay sends the names that the zone does not hold to an upstream.
	Overlay bool         `json:"overlay,omitempty"`
	SOA     SOA          `json:"soa"`
	Serial  uint32       `json:"serial"`
	Owner   owners.Owner `json:"owner,omitzero"`
}

func (z Zone) sameSettings(other Zone) bool {
	return z.Name == other.Name && z.Overlay == other.Overlay && z.SOA == other.SOA
}

type SOA struct {
	PrimaryServer string `json:"primary_server"`
	Mailbox       string `json:"mailbox"`
	Refresh       uint32 `json:"refresh"`
	Retry         uint32 `json:"retry"`
	Expire        uint32 `json:"expire"`
	NegativeTTL   uint32 `json:"negative_ttl"`
	TTL           uint32 `json:"ttl"`
}

// RecordSet is a record set as it was written, with its owner.
type RecordSet struct {
	ID     string       `json:"id"`
	ZoneID string       `json:"zone_id"`
	Name   string       `json:"name"`
	Type   string       `json:"type"`
	TTL    uint32       `json:"ttl"`
	Values []string     `json:"values"`
	Owner  owners.Owner `json:"owner,omitzero"`
}

func (s RecordSet) sameSettings(other RecordSet) bool {
	return s.Name == other.Name && s.Type == other.Type && s.TTL == other.TTL && slices.Equal(s.Values, other.Values)
}

// Reader is a Store without the means to change it.
type Reader interface {
	Zones() []Zone
	Zone(id string) (Zone, error)
	RecordSets(zoneID string) ([]RecordSet, error)
	RecordSet(zoneID, id string) (RecordSet, error)
	Lookup(q wire.Query) (response wire.Response, elsewhere wire.Name)
	HasNamesIn(domain wire.Name) bool
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	mu     sync.RWMutex
	byID   map[string]*zone
	byName map[wire.Name]*zone
}

func NewStore() *Store {
	return &Store{byID: map[string]*zone{}, byName: map[wire.Name]*zone{}}
}

type zone struct {
	Zone
	parsed parsedZone
	sets   map[string]*recordSet
	apex   *heldName
}

type recordSet struct {
	RecordSet
	parsed parsedSet
}

func (s *Store) Zones() []Zone {
	s.mu.RLock()
	defer s.mu.RUnlock()
	zones := make([]Zone, 0, len(s.byID))
	for _, z := range s.byID {
		zones = append(zones, z.Zone)
	}
	slices.SortFunc(zones, func(a, b Zone) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.ID, b.ID))
	})
	return zones
}

func (s *Store) Zone(id string) (Zone, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	z, err := s.zone(id)
	if err != nil {
		return Zone{}, err
	}
	return z.Zone, nil
}

func (s *Store) RecordSets(zoneID string) ([]RecordSet, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	z, err := s.zone(zoneID)
	if err != nil {
		return nil, err
	}
	return z.recordSets(), nil
}

func (z *zone) recordSets() []RecordSet {
	sets := make([]RecordSet, 0, len(z.sets))
	for _, set := range z.sets {
		sets = append(sets, set.RecordSet)
	}
	slices.SortFunc(sets, func(a, b RecordSet) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.Type, b.Type), strings.Compare(a.ID, b.ID))
	})
	return sets
}

func (s *Store) RecordSet(zoneID, id string) (RecordSet, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	z, err := s.zone(zoneID)
	if err != nil {
		return RecordSet{}, err
	}
	set, err := z.set(id)
	if err != nil {
		return RecordSet{}, err
	}
	return set.RecordSet, nil
}

func (s *Store) zone(id string) (*zone, error) {
	z, ok := s.byID[id]
	if !ok {
		return nil, problem.New(problem.NotFound, "", fmt.Sprintf("there is no zone with the ID %q", id))
	}
	return z, nil
}

func (z *zone) set(id string) (*recordSet, error) {
	set, ok := z.sets[id]
	if !ok {
		return nil, problem.New(problem.NotFound, "", fmt.Sprintf("the zone has no record set with the ID %q", id))
	}
	return set, nil
}

type Snapshot []ZoneSnapshot

type ZoneSnapshot struct {
	Zone       Zone        `json:"zone"`
	RecordSets []RecordSet `json:"record_sets"`
}

func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snapshot := make(Snapshot, 0, len(s.byID))
	for _, z := range s.byID {
		snapshot = append(snapshot, ZoneSnapshot{z.Zone, z.recordSets()})
	}
	slices.SortFunc(snapshot, func(a, b ZoneSnapshot) int { return strings.Compare(a.Zone.ID, b.Zone.ID) })
	return snapshot
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces every zone and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot) (replace func(), err error) {
	restored := NewStore()
	for _, from := range snapshot {
		if _, err := restored.createZone(from.Zone); err != nil {
			return nil, fmt.Errorf("zone %s: %w", from.Zone.ID, err)
		}
		z := restored.byID[from.Zone.ID]
		for _, set := range from.RecordSets {
			if _, err := restored.createRecordSet(set); err != nil {
				return nil, fmt.Errorf("record set %s: %w", set.ID, err)
			}
		}
		z.Serial = from.Zone.Serial
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.byID, s.byName = restored.byID, restored.byName
	}, nil
}
