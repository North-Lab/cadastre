// Package zones holds the zones and their record sets, and finds the answer to
// a question about them. It is part of the replicated state, so the same
// changes in the same order give the same zones on every node.
package zones

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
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

// RecordSet is a record set as it was written, with its owner. The Raft log and
// snapshots hold it in this form.
type RecordSet struct {
	ID     string   `json:"id"`
	ZoneID string   `json:"zone_id"`
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	TTL    uint32   `json:"ttl"`
	Values []string `json:"values"`
	// ReverseRecords asks for a PTR record for each address.
	ReverseRecords bool         `json:"reverse_records,omitempty"`
	Owner          owners.Owner `json:"owner,omitzero"`
}

// ShownRecordSet is a record set as readers see it, with what the node works out
// about it and never stores (ADR 0015).
type ShownRecordSet struct {
	RecordSet
	// Generated is set for a PTR record set that other ones ask for. It has no owner.
	Generated        bool
	ReverseConflicts []ReverseConflict
}

func (s RecordSet) sameSettings(other RecordSet) bool {
	return s.Name == other.Name && s.Type == other.Type && s.TTL == other.TTL && s.ReverseRecords == other.ReverseRecords &&
		slices.Equal(s.Values, other.Values)
}

// Reader is a Store without the means to change it.
type Reader interface {
	Zones() []Zone
	Zone(id string) (Zone, error)
	RecordSets(zoneID string) ([]ShownRecordSet, error)
	RecordSet(zoneID, id string) (ShownRecordSet, error)
	Lookup(q wire.Query) (response wire.Response, elsewhere wire.Name)
	HasNamesIn(domain wire.Name) bool
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	mu      sync.RWMutex
	byID    map[string]*zone
	byName  map[wire.Name]*zone
	reverse reverseRecords
}

func NewStore() *Store {
	return &Store{byID: map[string]*zone{}, byName: map[wire.Name]*zone{}, reverse: newReverseRecords()}
}

type zone struct {
	Zone
	parsed parsedZone
	sets   map[string]*recordSet
	apex   *heldName
}

type recordSet struct {
	RecordSet
	parsed    parsedSet
	generated bool
	// sources are the record sets whose names a generated one has.
	sources []*recordSet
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

func (s *Store) RecordSets(zoneID string) ([]ShownRecordSet, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	z, err := s.zone(zoneID)
	if err != nil {
		return nil, err
	}
	var shown []ShownRecordSet
	for _, set := range z.sortedSets() {
		shown = append(shown, s.shown(set))
	}
	return shown, nil
}

func (z *zone) sortedSets() []*recordSet {
	return slices.SortedFunc(maps.Values(z.sets), func(a, b *recordSet) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.Type, b.Type), strings.Compare(a.ID, b.ID))
	})
}

// storedSets leaves out what is generated.
func (z *zone) storedSets() []RecordSet {
	sets := []RecordSet{}
	for _, set := range z.sortedSets() {
		if !set.generated {
			sets = append(sets, set.RecordSet)
		}
	}
	return sets
}

func (s *Store) RecordSet(zoneID, id string) (ShownRecordSet, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	z, err := s.zone(zoneID)
	if err != nil {
		return ShownRecordSet{}, err
	}
	set, err := z.set(id)
	if err != nil {
		return ShownRecordSet{}, err
	}
	return s.shown(set), nil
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
		snapshot = append(snapshot, ZoneSnapshot{z.Zone, z.storedSets()})
	}
	slices.SortFunc(snapshot, func(a, b ZoneSnapshot) int { return strings.Compare(a.Zone.ID, b.Zone.ID) })
	return snapshot
}

// RaiseSerials adds to the serial number of every zone, and skips 0 as a change does.
func (s Snapshot) RaiseSerials(by uint32) {
	for i := range s {
		if s[i].Zone.Serial += by; s[i].Zone.Serial == 0 {
			s[i].Zone.Serial = 1
		}
	}
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces every zone and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot, _ replicated.Others) (replace func(), err error) {
	restored := NewStore()
	for _, from := range snapshot {
		if _, err := restored.createZone(from.Zone); err != nil {
			return nil, fmt.Errorf("zone %s: %w", from.Zone.ID, err)
		}
		for _, set := range from.RecordSets {
			if _, err := restored.createRecordSet(set); err != nil {
				return nil, fmt.Errorf("record set %s: %w", set.ID, err)
			}
		}
	}
	names := nameSet{}
	restored.reverse.addReverseNamesBelow(".", names)
	restored.settle(names, nil)
	for _, from := range snapshot {
		restored.byID[from.Zone.ID].Serial = from.Zone.Serial
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.byID, s.byName, s.reverse = restored.byID, restored.byName, restored.reverse
	}, nil
}
