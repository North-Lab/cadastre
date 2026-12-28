package zones

import (
	"slices"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Name is the name of this store.
const Name = "zones"

func (c Change) Action() string { return string(c.Operation) }

func (s *Store) Kinds() []audit.Kind { return []audit.Kind{audit.Zone, audit.RecordSet} }

func zoneObject(z Zone) audit.Object { return audit.Object{Kind: audit.Zone, ID: z.ID} }

func (s RecordSet) object() audit.Object {
	return audit.Object{Kind: audit.RecordSet, ID: s.ID, ZoneID: s.ZoneID}
}

func (s *Store) Touches(change Change, _ time.Time) (replicated.Touched, error) {
	switch change.Operation {
	case CreateRecordSet, ReplaceRecordSet, DeleteRecordSet, TakeOverRecordSet:
		if change.RecordSet != nil {
			return replicated.Touched{Objects: []audit.Object{change.RecordSet.object()}}, nil
		}
	case CreateZone, ReplaceZone, TakeOverZone:
		if change.Zone != nil {
			return replicated.Touched{Objects: []audit.Object{zoneObject(*change.Zone)}}, nil
		}
	case DeleteZone:
		if change.Zone == nil {
			break
		}
		touched := []audit.Object{zoneObject(*change.Zone)}
		s.mu.RLock()
		defer s.mu.RUnlock()
		if z := s.byID[change.Zone.ID]; z != nil {
			for _, set := range z.storedSets() {
				touched = append(touched, set.object())
			}
		}
		return replicated.Touched{Objects: touched}, nil
	}
	return replicated.Touched{}, replicated.UnknownOperation(change)
}

func (s *Store) Held(object audit.Object) (replicated.Held, error) {
	switch object.Kind {
	case audit.Zone:
		zone, err := s.Zone(object.ID)
		return replicated.Held{Name: zone.Name, Value: zoneValue{Zone: zone, Overlay: zone.Overlay}}, err
	case audit.RecordSet:
		set, err := s.RecordSet(object.ZoneID, object.ID)
		_, held := set.RecordSet.Held()
		return held, err
	default:
		return replicated.Held{}, replicated.UnknownKind(object)
	}
}

// Held returns the record set as the audit history shows it.
func (s RecordSet) Held() (audit.Object, replicated.Held) {
	return s.object(), replicated.Held{Name: s.Name, Type: s.Type, Value: recordSetValue{s, s.ReverseRecords}}
}

// zoneValue leaves out the serial number, which every change to a record set
// raises without an entry for the zone. It always has the kind of zone, which
// the state leaves out for an authoritative one.
type zoneValue struct {
	Zone
	Overlay bool      `json:"overlay"`
	Serial  *struct{} `json:"serial,omitempty"`
}

// recordSetValue always has the wish for reverse records, which the state leaves out
// while it is off.
type recordSetValue struct {
	RecordSet
	ReverseRecords bool `json:"reverse_records"`
}

func (s *Store) OwnedBy(owner owners.Owner) []audit.Object {
	var owned, sets []audit.Object
	zones := s.Zones()
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, zone := range zones {
		if zone.Owner == owner {
			owned = append(owned, zoneObject(zone))
		}
		for _, set := range s.byID[zone.ID].storedSets() {
			if set.Owner == owner {
				sets = append(sets, set.object())
			}
		}
	}
	return slices.Concat(owned, sets)
}
