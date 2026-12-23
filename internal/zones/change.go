package zones

import (
	"cmp"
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

// Applied has the object of a change as readers now see it.
type Applied struct {
	Zone      *Zone
	RecordSet *ShownRecordSet
}

// Apply makes a writer's change, or refuses it and changes nothing. It returns
// the object as it now is: a repeated creation returns the one that already
// exists. A deletion returns no object. A refusal is a
// *problem.Problem, and any other error means that this version cannot read the change.
//
// Whoever wrote the change checked it, so one that fails its Check has something
// that only another version knows, such as a new record type.
func (s *Store) Apply(writer owners.Owner, c Change) (Applied, error) {
	if err := c.Check(); err != nil {
		// Only the text, because wrapping a *problem.Problem would make this a refusal.
		return Applied{}, errors.New(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkNotGenerated(c); err != nil {
		return Applied{}, err
	}
	names := s.reverseNamesOf(c)
	lifted := s.lift(names)
	z, set, err := s.change(writer, c)
	s.settle(names, lifted)
	if err != nil {
		return Applied{}, err
	}
	var applied Applied
	// Generating records can raise a serial number after the change itself.
	if z != nil {
		zone := z.Zone
		applied.Zone = &zone
	}
	if set != nil {
		shown := s.shown(set)
		applied.RecordSet = &shown
	}
	return applied, nil
}

// change returns the zone or the record set that the change was about, or
// neither after a deletion.
func (s *Store) change(writer owners.Owner, c Change) (*zone, *recordSet, error) {
	ofZone := func(z *zone, err error) (*zone, *recordSet, error) { return z, nil, err }
	ofSet := func(set *recordSet, err error) (*zone, *recordSet, error) { return nil, set, err }
	switch c.Operation {
	case CreateZone:
		return ofZone(s.createZone(c.Zone.ownedBy(writer)))
	case ReplaceZone:
		return ofZone(s.replaceZone(writer, *c.Zone))
	case TakeOverZone:
		return ofZone(s.takeOverZone(writer, c.Zone.ID))
	case CreateRecordSet:
		return ofSet(s.createRecordSet(c.RecordSet.ownedBy(writer)))
	case ReplaceRecordSet:
		return ofSet(s.replaceRecordSet(writer, *c.RecordSet))
	case TakeOverRecordSet:
		return ofSet(s.takeOverRecordSet(writer, c.RecordSet.ZoneID, c.RecordSet.ID))
	case DeleteZone:
		return nil, nil, s.deleteZone(writer, c.Zone.ID, c.Force)
	case DeleteRecordSet:
		return nil, nil, s.deleteRecordSet(writer, c.RecordSet.ZoneID, c.RecordSet.ID)
	default:
		return nil, nil, unknownChange(c.Operation)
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

func (s *Store) createZone(wanted Zone) (*zone, error) {
	parsed, err := parseZone(wanted)
	if err != nil {
		return nil, err
	}
	if existing, ok := s.byName[parsed.key]; ok {
		if existing.Owner != wanted.Owner {
			return nil, problem.New(problem.Conflict, "name", fmt.Sprintf("the zone already exists with the ID %q, and belongs to %s", existing.ID, existing.Owner))
		}
		if existing.sameSettings(wanted) {
			return existing, nil
		}
		return nil, problem.New(problem.Conflict, "name", fmt.Sprintf("the zone already exists with other settings and the ID %q", existing.ID))
	}
	if _, taken := s.byID[wanted.ID]; taken {
		return nil, problem.New(problem.Conflict, "", fmt.Sprintf("the ID %q is taken", wanted.ID))
	}
	wanted.Serial = 1
	z := &zone{Zone: wanted, parsed: parsed, sets: map[string]*recordSet{}, apex: &heldName{}}
	s.byID[z.ID] = z
	s.byName[parsed.key] = z
	return z, nil
}

func (s *Store) replaceZone(writer owners.Owner, wanted Zone) (*zone, error) {
	z, err := s.zone(wanted.ID)
	if err != nil {
		return nil, err
	}
	if err := z.checkWriter(writer); err != nil {
		return nil, err
	}
	parsed, err := parseZone(wanted)
	if err != nil {
		return nil, err
	}
	if parsed.key != z.parsed.key {
		return nil, problem.New(problem.Invalid, "name", fmt.Sprintf("a zone keeps its name, which is %q; create another zone instead", z.Name))
	}
	if z.sameSettings(wanted) {
		return z, nil
	}
	z.Name, z.Overlay, z.SOA, z.parsed = wanted.Name, wanted.Overlay, wanted.SOA, parsed
	z.changed()
	return z, nil
}

func (z *zone) checkWriter(writer owners.Owner) error { return z.Owner.Check("the zone", writer) }

func (s *Store) takeOverZone(writer owners.Owner, id string) (*zone, error) {
	z, err := s.zone(id)
	if err != nil {
		return nil, err
	}
	z.Owner = writer
	return z, nil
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
	for _, set := range z.sets {
		s.reverse.unwant(set)
	}
	delete(s.byID, id)
	delete(s.byName, z.parsed.key)
	return nil
}

func (z *zone) checkHoldsNoOthers() error {
	var others []owners.Owner
	for _, set := range z.sets {
		if set.Owner != z.Owner {
			others = append(others, set.Owner)
		}
	}
	if len(others) == 0 {
		return nil
	}
	sets := len(others)
	slices.SortFunc(others, func(a, b owners.Owner) int {
		return cmp.Or(strings.Compare(string(a.Kind), string(b.Kind)), strings.Compare(a.Name, b.Name))
	})
	others = slices.Compact(others)
	names := make([]string, len(others))
	for i, owner := range others {
		names[i] = owner.String()
	}
	return owners.Refuse(owners.Refusal{Type: problem.ZoneHoldsOthers, Owners: others},
		fmt.Sprintf("the zone has %d record sets of others: %s; force=true deletes them too", sets, strings.Join(names, ", ")))
}

func (s *Store) createRecordSet(wanted RecordSet) (*recordSet, error) {
	z, err := s.zone(wanted.ZoneID)
	if err != nil {
		return nil, err
	}
	parsed, err := parseSet(wanted)
	if err != nil {
		return nil, err
	}
	labels, ok := parsed.key.LabelsBelow(z.parsed.key)
	if !ok {
		return nil, problem.New(problem.Invalid, "name", fmt.Sprintf("%q is not in the zone %q", wanted.Name, z.Name))
	}
	place := z.apex.find(labels)
	if place != nil {
		if existing := place.sets[parsed.recordType]; existing != nil {
			if existing.Owner != wanted.Owner {
				return nil, problem.New(problem.Conflict, "name", fmt.Sprintf("the zone already has a %s record set for %q, with the ID %q, and it belongs to %s", wanted.Type, wanted.Name, existing.ID, existing.Owner))
			}
			if existing.sameSettings(wanted) {
				return existing, nil
			}
			return nil, problem.New(problem.Conflict, "name", fmt.Sprintf("the zone already has a %s record set for %q, with the ID %q", wanted.Type, wanted.Name, existing.ID))
		}
	}
	if err := z.checkPlace(parsed.name, labels, parsed.recordType); err != nil {
		return nil, err
	}
	if _, taken := z.sets[wanted.ID]; taken {
		return nil, problem.New(problem.Conflict, "", fmt.Sprintf("the ID %q is taken", wanted.ID))
	}
	set := &recordSet{RecordSet: wanted, parsed: parsed}
	z.sets[set.ID] = set
	z.apex.add(labels, set)
	s.reverse.want(set)
	z.changed()
	return set, nil
}

// checkPlace refuses a type that cannot be at a name, or beside what is there.
func (z *zone) checkPlace(name wire.Name, labels []string, wanted wire.Type) error {
	atApex := len(labels) == 0
	refuse := func(reason string, about ...any) error {
		return problem.New(problem.Conflict, "type", fmt.Sprintf(reason, about...))
	}
	switch {
	case wanted == wire.TypeCNAME && atApex:
		return refuse("%q cannot have a CNAME, because it is the zone's own name and has an SOA", name)
	case wanted == wire.TypeDS && atApex:
		return refuse("%q cannot have a DS, because it is the zone's own name and a DS belongs in the zone above", name)
	}
	// Nothing can exist below a DNAME (RFC 6672, section 2.4).
	for i := range labels {
		if above := z.apex.find(labels[i+1:]); above != nil && above.sets[wire.TypeDNAME] != nil {
			return problem.New(problem.Conflict, "name", fmt.Sprintf("%q is below %q, whose DNAME redirects every name below it", name, above.sets[wire.TypeDNAME].Name))
		}
	}
	place := z.apex.find(labels)
	if place == nil {
		return nil
	}
	has := func(t wire.Type) bool { return place.sets[t] != nil }
	switch {
	// A CNAME is the only record set of its name (RFC 2181, section 10.1).
	case wanted == wire.TypeCNAME && len(place.sets) > 0:
		return refuse("%q cannot have a CNAME, because it has other record sets: %s", name, place.types())
	case has(wire.TypeCNAME):
		return refuse("%q cannot have a record set of type %s, because it has a CNAME", name, wanted)
	case wanted == wire.TypeDNAME && len(place.children) > 0:
		return refuse("%q cannot have a DNAME while names below it have record sets", name)
	// RFC 6672, section 2.3.
	case !atApex && (wanted == wire.TypeDNAME && has(wire.TypeNS) || wanted == wire.TypeNS && has(wire.TypeDNAME)):
		return refuse("%q cannot have both a DNAME and an NS record set, because it is not the zone's own name", name)
	}
	return nil
}

func (s *Store) replaceRecordSet(writer owners.Owner, wanted RecordSet) (*recordSet, error) {
	z, err := s.zone(wanted.ZoneID)
	if err != nil {
		return nil, err
	}
	set, err := z.set(wanted.ID)
	if err != nil {
		return nil, err
	}
	if err := set.checkWriter(writer); err != nil {
		return nil, err
	}
	parsed, err := parseSet(wanted)
	if err != nil {
		return nil, err
	}
	if parsed.key != set.parsed.key {
		return nil, problem.New(problem.Invalid, "name", fmt.Sprintf("a record set keeps its name, which is %q; create another one instead", set.Name))
	}
	if parsed.recordType != set.parsed.recordType {
		return nil, problem.New(problem.Invalid, "type", fmt.Sprintf("a record set keeps its type, which is %s; create another one instead", set.Type))
	}
	if set.sameSettings(wanted) {
		return set, nil
	}
	s.reverse.unwant(set)
	set.RecordSet, set.parsed = wanted.ownedBy(set.Owner), parsed
	s.reverse.want(set)
	z.changed()
	return set, nil
}

func (s *recordSet) checkWriter(writer owners.Owner) error {
	return s.Owner.Check("the record set", writer)
}

func (s *Store) takeOverRecordSet(writer owners.Owner, zoneID, id string) (*recordSet, error) {
	z, err := s.zone(zoneID)
	if err != nil {
		return nil, err
	}
	set, err := z.set(id)
	if err != nil {
		return nil, err
	}
	set.Owner = writer
	return set, nil
}

// OwnedBy lists what RenameOwner would change.
func (s *Store) OwnedBy(owner owners.Owner) (zones []Zone, sets []RecordSet) {
	for _, zone := range s.Zones() {
		if zone.Owner == owner {
			zones = append(zones, zone)
		}
		held, _ := s.RecordSets(zone.ID)
		for _, set := range held {
			if set.Owner == owner {
				sets = append(sets, set.RecordSet)
			}
		}
	}
	return zones, sets
}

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
	s.reverse.unwant(set)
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
	name, key    wire.Name
	recordType   wire.Type
	values       []wire.Data
	wantsReverse bool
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
	if isWildcard(name) && (recordType == wire.TypeNS || recordType == wire.TypeDNAME) {
		return parsedSet{}, invalid("type", fmt.Errorf("a wildcard cannot have %s records, because their meaning is not defined (RFC 4592)", recordType))
	}
	if err := checkReverseRecords(set.ReverseRecords, name, recordType); err != nil {
		return parsedSet{}, err
	}
	values, err := parseValues(recordType, set.Values)
	if err != nil {
		return parsedSet{}, err
	}
	parsed := parsedSet{name, name.Key(), recordType, values, set.ReverseRecords}
	if !wire.FitInMessage(parsed.records(name, set.TTL)) {
		return parsedSet{}, invalid("values", errors.New("the values do not fit in one DNS message"))
	}
	return parsed, nil
}

func parseValues(recordType wire.Type, texts []string) ([]wire.Data, error) {
	if len(texts) == 0 {
		return nil, invalid("values", errors.New("a record set needs at least one value"))
	}
	if (recordType == wire.TypeCNAME || recordType == wire.TypeDNAME) && len(texts) > 1 {
		return nil, invalid("values", fmt.Errorf("a name can have only one %s", recordType))
	}
	var values []wire.Data
	for i, text := range texts {
		field := fmt.Sprintf("values[%d]", i)
		value, err := wire.ParseData(recordType, text)
		if err != nil {
			return nil, invalid(field, err)
		}
		if slices.ContainsFunc(values, value.Equal) {
			return nil, invalid(field, fmt.Errorf("%q is there more than once", text))
		}
		values = append(values, value)
	}
	return values, nil
}

func (p parsedSet) records(owner wire.Name, ttl uint32) []wire.Record {
	records := make([]wire.Record, len(p.values))
	for i, value := range p.values {
		records[i] = wire.Record{Name: owner, TTL: ttl, Data: value}
	}
	return records
}

// SameValues reports whether two lists of valid values of one type mean the
// same, in any order and spelling.
func SameValues(recordType string, a, b []string) bool {
	t, err := wire.ParseType(recordType)
	if err != nil {
		return false
	}
	valuesA, errA := parseValues(t, a)
	valuesB, errB := parseValues(t, b)
	if errA != nil || errB != nil || len(valuesA) != len(valuesB) {
		return false
	}
	return !slices.ContainsFunc(valuesA, func(value wire.Data) bool { return !slices.ContainsFunc(valuesB, value.Equal) })
}
