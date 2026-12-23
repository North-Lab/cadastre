package zones

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/wire"
)

func invalid(field string, err error) error {
	return problem.New(problem.Invalid, field, err.Error())
}

type Operation string

const (
	CreateZone        Operation = "create-zone"
	ReplaceZone       Operation = "replace-zone"
	DeleteZone        Operation = "delete-zone"
	TakeOverZone      Operation = "take-over-zone"
	CreateRecordSet   Operation = "create-record-set"
	ReplaceRecordSet  Operation = "replace-record-set"
	DeleteRecordSet   Operation = "delete-record-set"
	TakeOverRecordSet Operation = "take-over-record-set"
)

// Change is one change to the zones. It is stored in the Raft log, so a node
// must be able to read what an older version wrote. The writer chooses the ID
// of a new object, because every node must give it the same one.
type Change struct {
	Operation Operation  `json:"operation"`
	Zone      *Zone      `json:"zone,omitempty"`
	RecordSet *RecordSet `json:"record_set,omitempty"`
	// Force lets the deletion of a zone take record sets of other owners along.
	Force bool `json:"force,omitempty"`
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	if err := c.checkForm(); err != nil {
		return err
	}
	switch c.Operation {
	case CreateZone, ReplaceZone:
		return c.Zone.Check()
	case CreateRecordSet, ReplaceRecordSet:
		return c.RecordSet.Check()
	}
	return nil
}

// Check finds the mistakes that do not depend on what else exists.
func (z Zone) Check() error {
	_, err := parseZone(z)
	return err
}

// Check finds the mistakes that do not depend on what else exists, including
// the zone.
func (s RecordSet) Check() error {
	_, err := parseSet(s)
	return err
}

// checkForm refuses an unknown operation, and one without its object.
func (c Change) checkForm() error {
	var hasObject bool
	switch c.Operation {
	case CreateZone, ReplaceZone, DeleteZone, TakeOverZone:
		hasObject = c.Zone != nil
	case CreateRecordSet, ReplaceRecordSet, DeleteRecordSet, TakeOverRecordSet:
		hasObject = c.RecordSet != nil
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
// *problem.Problem, and any other error means that this version cannot read the change.
func (s *Store) Apply(writer owners.Owner, c Change) (Change, error) {
	if err := c.checkForm(); err != nil {
		return Change{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ofZone := func(z Zone, err error) (Change, error) { return Change{Operation: c.Operation, Zone: &z}, err }
	ofSet := func(set RecordSet, err error) (Change, error) {
		return Change{Operation: c.Operation, RecordSet: &set}, err
	}
	switch c.Operation {
	case CreateZone:
		return ofZone(s.createZone(c.Zone.ownedBy(writer)))
	case ReplaceZone:
		return ofZone(s.replaceZone(c.Zone.ownedBy(writer)))
	case TakeOverZone:
		return ofZone(s.takeOverZone(writer, c.Zone.ID))
	case CreateRecordSet:
		return ofSet(s.createRecordSet(c.RecordSet.ownedBy(writer)))
	case ReplaceRecordSet:
		return ofSet(s.replaceRecordSet(c.RecordSet.ownedBy(writer)))
	case TakeOverRecordSet:
		return ofSet(s.takeOverRecordSet(writer, c.RecordSet.ZoneID, c.RecordSet.ID))
	case DeleteZone:
		return Change{Operation: c.Operation}, s.deleteZone(writer, c.Zone.ID, c.Force)
	case DeleteRecordSet:
		return Change{Operation: c.Operation}, s.deleteRecordSet(writer, c.RecordSet.ZoneID, c.RecordSet.ID)
	default:
		return Change{}, unknownChange(c.Operation)
	}
}

func (z Zone) ownedBy(owner owners.Owner) Zone {
	z.Owner = owner
	return z
}

func (s RecordSet) ownedBy(owner owners.Owner) RecordSet {
	s.Owner = owner
	return s
}

func (s *Store) createZone(wanted Zone) (Zone, error) {
	parsed, err := parseZone(wanted)
	if err != nil {
		return Zone{}, err
	}
	if existing, ok := s.byName[parsed.key]; ok {
		if existing.Owner != wanted.Owner {
			return Zone{}, problem.New(problem.Conflict, "name", fmt.Sprintf("the zone already exists with the ID %q, and belongs to %s", existing.ID, existing.Owner))
		}
		if existing.Name == wanted.Name && existing.SOA == wanted.SOA {
			return existing.Zone, nil
		}
		return Zone{}, problem.New(problem.Conflict, "name", fmt.Sprintf("the zone already exists with other settings and the ID %q", existing.ID))
	}
	if _, taken := s.byID[wanted.ID]; taken {
		return Zone{}, problem.New(problem.Conflict, "", fmt.Sprintf("the ID %q is taken", wanted.ID))
	}
	wanted.Serial = 1
	z := &zone{Zone: wanted, parsed: parsed, sets: map[string]*recordSet{}, apex: &heldName{}}
	s.byID[z.ID] = z
	s.byName[parsed.key] = z
	return z.Zone, nil
}

func (s *Store) replaceZone(wanted Zone) (Zone, error) {
	z, err := s.zone(wanted.ID)
	if err != nil {
		return Zone{}, err
	}
	if err := z.checkWriter(wanted.Owner); err != nil {
		return Zone{}, err
	}
	parsed, err := parseZone(wanted)
	if err != nil {
		return Zone{}, err
	}
	if parsed.key != z.parsed.key {
		return Zone{}, problem.New(problem.Invalid, "name", fmt.Sprintf("a zone keeps its name, which is %q; create another zone instead", z.Name))
	}
	if z.Name == wanted.Name && z.SOA == wanted.SOA {
		return z.Zone, nil
	}
	z.Name, z.SOA, z.parsed = wanted.Name, wanted.SOA, parsed
	z.changed()
	return z.Zone, nil
}

func (z *zone) checkWriter(writer owners.Owner) error { return z.Owner.Check("the zone", writer) }

func (s *Store) takeOverZone(writer owners.Owner, id string) (Zone, error) {
	z, err := s.zone(id)
	if err != nil {
		return Zone{}, err
	}
	z.Owner = writer
	return z.Zone, nil
}

func (s *Store) deleteZone(writer owners.Owner, id string, force bool) error {
	z, err := s.zone(id)
	if err != nil {
		return err
	}
	if err := z.checkWriter(writer); err != nil {
		return err
	}
	if !force {
		if err := z.checkHoldsNoOthers(); err != nil {
			return err
		}
	}
	delete(s.byID, id)
	delete(s.byName, z.parsed.key)
	return nil
}

func (z *zone) checkHoldsNoOthers() error {
	others := 0
	var names []string
	for _, set := range z.sets {
		if set.Owner != z.Owner {
			others++
			names = append(names, set.Owner.String())
		}
	}
	if others == 0 {
		return nil
	}
	slices.Sort(names)
	return problem.New(problem.Conflict, "", fmt.Sprintf("the zone has %d record sets of others: %s; force=true deletes them too", others, strings.Join(slices.Compact(names), ", ")))
}

func (s *Store) createRecordSet(wanted RecordSet) (RecordSet, error) {
	z, err := s.zone(wanted.ZoneID)
	if err != nil {
		return RecordSet{}, err
	}
	parsed, err := parseSet(wanted)
	if err != nil {
		return RecordSet{}, err
	}
	labels, ok := parsed.key.LabelsBelow(z.parsed.key)
	if !ok {
		return RecordSet{}, problem.New(problem.Invalid, "name", fmt.Sprintf("%q is not in the zone %q", wanted.Name, z.Name))
	}
	place := z.apex.find(labels)
	if place != nil {
		if existing := place.sets[parsed.recordType]; existing != nil {
			if existing.Owner != wanted.Owner {
				return RecordSet{}, problem.New(problem.Conflict, "name", fmt.Sprintf("the zone already has a %s record set for %q, with the ID %q, and it belongs to %s", wanted.Type, wanted.Name, existing.ID, existing.Owner))
			}
			if existing.sameSettings(wanted) {
				return existing.RecordSet, nil
			}
			return RecordSet{}, problem.New(problem.Conflict, "name", fmt.Sprintf("the zone already has a %s record set for %q, with the ID %q", wanted.Type, wanted.Name, existing.ID))
		}
	}
	if err := checkCNAME(place, len(labels) == 0, parsed.recordType); err != nil {
		return RecordSet{}, err
	}
	if _, taken := z.sets[wanted.ID]; taken {
		return RecordSet{}, problem.New(problem.Conflict, "", fmt.Sprintf("the ID %q is taken", wanted.ID))
	}
	set := &recordSet{wanted, parsed}
	z.sets[set.ID] = set
	z.apex.add(labels, set)
	z.changed()
	return set.RecordSet, nil
}

// checkCNAME keeps a CNAME the only record set of its name (RFC 2181, section 10.1).
func checkCNAME(place *heldName, atApex bool, wanted wire.Type) error {
	switch {
	case wanted == wire.TypeCNAME && atApex:
		return problem.New(problem.Conflict, "type", "a zone's own name cannot have a CNAME, because it has an SOA")
	case place == nil:
		return nil
	case wanted == wire.TypeCNAME && len(place.sets) > 0:
		return problem.New(problem.Conflict, "type", "a name with other record sets cannot have a CNAME")
	case place.sets[wire.TypeCNAME] != nil:
		return problem.New(problem.Conflict, "type", "a name with a CNAME cannot have other record sets")
	}
	return nil
}

func (s *Store) replaceRecordSet(wanted RecordSet) (RecordSet, error) {
	z, err := s.zone(wanted.ZoneID)
	if err != nil {
		return RecordSet{}, err
	}
	set, err := z.set(wanted.ID)
	if err != nil {
		return RecordSet{}, err
	}
	if err := set.checkWriter(wanted.Owner); err != nil {
		return RecordSet{}, err
	}
	parsed, err := parseSet(wanted)
	if err != nil {
		return RecordSet{}, err
	}
	if parsed.key != set.parsed.key {
		return RecordSet{}, problem.New(problem.Invalid, "name", fmt.Sprintf("a record set keeps its name, which is %q; create another one instead", set.Name))
	}
	if parsed.recordType != set.parsed.recordType {
		return RecordSet{}, problem.New(problem.Invalid, "type", fmt.Sprintf("a record set keeps its type, which is %s; create another one instead", set.Type))
	}
	if set.sameSettings(wanted) {
		return set.RecordSet, nil
	}
	set.RecordSet, set.parsed = wanted, parsed
	z.changed()
	return set.RecordSet, nil
}

func (s *recordSet) checkWriter(writer owners.Owner) error {
	return s.Owner.Check("the record set", writer)
}

func (s *Store) takeOverRecordSet(writer owners.Owner, zoneID, id string) (RecordSet, error) {
	z, err := s.zone(zoneID)
	if err != nil {
		return RecordSet{}, err
	}
	set, err := z.set(id)
	if err != nil {
		return RecordSet{}, err
	}
	set.Owner = writer
	return set.RecordSet, nil
}

// RenameOwner gives everything that one owner has to another.
func (s *Store) RenameOwner(from, to owners.Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, z := range s.byID {
		if z.Owner == from {
			z.Owner = to
		}
		for _, set := range z.sets {
			if set.Owner == from {
				set.Owner = to
			}
		}
	}
}

func (s *Store) deleteRecordSet(writer owners.Owner, zoneID, id string) error {
	z, err := s.zone(zoneID)
	if err != nil {
		return err
	}
	set, err := z.set(id)
	if err != nil {
		return err
	}
	if err := set.checkWriter(writer); err != nil {
		return err
	}
	labels, _ := set.parsed.key.LabelsBelow(z.parsed.key)
	delete(z.sets, id)
	z.apex.remove(labels, set.parsed.recordType)
	z.changed()
	return nil
}

// changed gives the zone its next serial number. RFC 1982 numbers wrap, and
// some servers read 0 as "none".
func (z *zone) changed() {
	if z.Serial++; z.Serial == 0 {
		z.Serial = 1
	}
}

type parsedZone struct {
	name, key wire.Name
	soa       wire.SOA
}

func parseZone(z Zone) (parsedZone, error) {
	name, err := wire.ParseName(z.Name)
	if err != nil {
		return parsedZone{}, invalid("name", err)
	}
	primary, err := wire.ParseName(z.SOA.PrimaryServer)
	if err != nil {
		return parsedZone{}, invalid("soa.primary_server", err)
	}
	mailbox, err := wire.ParseMailbox(z.SOA.Mailbox)
	if err != nil {
		return parsedZone{}, invalid("soa.mailbox", err)
	}
	return parsedZone{name, name.Key(), wire.SOA{
		PrimaryServer: primary, Mailbox: mailbox,
		Refresh: z.SOA.Refresh, Retry: z.SOA.Retry, Expire: z.SOA.Expire, NegativeTTL: z.SOA.NegativeTTL,
	}}, nil
}

type parsedSet struct {
	name, key  wire.Name
	recordType wire.Type
	values     []wire.Data
}

func parseSet(set RecordSet) (parsedSet, error) {
	name, err := wire.ParseName(set.Name)
	if err != nil {
		return parsedSet{}, invalid("name", err)
	}
	recordType, err := wire.ParseType(set.Type)
	if err != nil {
		return parsedSet{}, invalid("type", err)
	}
	if recordType == wire.TypeNS && isWildcard(name) {
		return parsedSet{}, invalid("type", errors.New("a wildcard cannot have NS records, because their meaning is not defined (RFC 4592)"))
	}
	if len(set.Values) == 0 {
		return parsedSet{}, invalid("values", errors.New("a record set needs at least one value"))
	}
	if recordType == wire.TypeCNAME && len(set.Values) > 1 {
		return parsedSet{}, invalid("values", errors.New("a name can have only one CNAME"))
	}
	parsed := parsedSet{name: name, key: name.Key(), recordType: recordType}
	for i, text := range set.Values {
		field := fmt.Sprintf("values[%d]", i)
		value, err := wire.ParseData(recordType, text)
		if err != nil {
			return parsedSet{}, invalid(field, err)
		}
		if slices.ContainsFunc(parsed.values, value.Equal) {
			return parsedSet{}, invalid(field, fmt.Errorf("%q is there more than once", text))
		}
		parsed.values = append(parsed.values, value)
	}
	if !wire.FitInMessage(parsed.records(name, set.TTL)) {
		return parsedSet{}, invalid("values", errors.New("the values do not fit in one DNS message"))
	}
	return parsed, nil
}

func (p parsedSet) records(owner wire.Name, ttl uint32) []wire.Record {
	records := make([]wire.Record, len(p.values))
	for i, value := range p.values {
		records[i] = wire.Record{Name: owner, TTL: ttl, Data: value}
	}
	return records
}
