package zones

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Update is a DNS update (RFC 2136): changes to one zone that are made together
// or not at all. It is stored in the Raft log, so a node must be able to read
// what an older version wrote.
type Update struct {
	Zone          string         `json:"zone"`
	Prerequisites []Prerequisite `json:"prerequisites,omitempty"`
	Steps         []Step         `json:"steps,omitempty"`
}

type Prerequisite struct {
	Condition wire.Condition `json:"condition"`
	Name      string         `json:"name"`
	Type      string         `json:"type,omitempty"`
	Value     string         `json:"value,omitempty"`
}

type Step struct {
	Action wire.Action `json:"action"`
	Name   string      `json:"name"`
	Type   string      `json:"type,omitempty"`
	TTL    uint32      `json:"ttl,omitempty"`
	Value  string      `json:"value,omitempty"`
	// ID is for the record set that a step creates, because every node must give
	// it the same one.
	ID string `json:"id,omitempty"`
}

// Outcome is what became of an update. The reason says why it was refused.
type Outcome struct {
	Code   wire.Code
	Reason string
	// NotOwned is set if a takeover would have let the update through.
	NotOwned *NotOwned
}

// NotOwned is a record set that an update could not change because of its owner.
type NotOwned struct {
	ZoneID, RecordSetID string
	Refusal             owners.Refusal
}

func refuse(code wire.Code, reason string, about ...any) *Outcome {
	return &Outcome{Code: code, Reason: fmt.Sprintf(reason, about...)}
}

// NewUpdate returns an update in the form that is stored, or why it cannot be
// made in any state of the zones.
func NewUpdate(from wire.Update, newID func() string) (Update, *Outcome) {
	u := Update{Zone: from.Zone.Format()}
	for _, p := range from.Prerequisites {
		wanted, refusal := newPrerequisite(p)
		if refusal != nil {
			return Update{}, refusal
		}
		u.Prerequisites = append(u.Prerequisites, wanted)
	}
	ids := map[place]string{}
	for _, s := range from.Steps {
		wanted, refusal := newStep(s)
		if refusal != nil {
			return Update{}, refusal
		}
		if s.Action == wire.AddValue {
			at := place{s.Name.Key(), s.Type}
			if ids[at] == "" {
				ids[at] = newID()
			}
			wanted.ID = ids[at]
		}
		u.Steps = append(u.Steps, wanted)
	}
	return u, nil
}

func newPrerequisite(from wire.Prerequisite) (Prerequisite, *Outcome) {
	p := Prerequisite{Condition: from.Condition, Name: from.Name.Format()}
	if from.Type != wire.TypeANY {
		p.Type = from.Type.String()
	}
	if from.Condition != wire.SetHolds {
		return p, nil
	}
	if !from.Type.IsStored() && from.Type != wire.TypeSOA {
		// No zone has such a set, with this value or any other.
		p.Condition = wire.SetExists
		return p, nil
	}
	text, err := from.Value.Format()
	if err != nil {
		return Prerequisite{}, refuse(wire.Refused, "%s", err)
	}
	p.Value = text
	return p, nil
}

// newStep leaves out the ID, which the steps for one record set share.
func newStep(from wire.Step) (Step, *Outcome) {
	s := Step{Action: from.Action, Name: from.Name.Format(), TTL: from.TTL}
	if from.Type != wire.TypeANY {
		s.Type = from.Type.String()
	}
	if from.Action != wire.AddValue && from.Action != wire.DeleteValue {
		return s, nil
	}
	if !from.Type.IsStored() {
		if from.Action == wire.AddValue {
			return Step{}, refuse(wire.Refused, "%s: a zone cannot hold records of type %s", s.Name, s.Type)
		}
		// There is none to delete, and the SOA is never deleted.
		s.Action = wire.DeleteSet
		return s, nil
	}
	text, err := from.Value.Format()
	if err != nil {
		return Step{}, refuse(wire.Refused, "%s", err)
	}
	s.Value = text
	if from.Action == wire.AddValue {
		if err := (RecordSet{Name: s.Name, Type: s.Type, TTL: s.TTL, Values: []string{s.Value}}).Check(); err != nil {
			return Step{}, refuse(wire.Refused, "%s %s: %s", s.Name, s.Type, err)
		}
	}
	return s, nil
}

type parsedUpdate struct {
	zone          wire.Name
	prerequisites []parsedPrerequisite
	steps         []parsedStep
}

type parsedPrerequisite struct {
	condition  wire.Condition
	name       wire.Name
	recordType wire.Type
	value      wire.Data
}

type parsedStep struct {
	Step
	name, key  wire.Name
	recordType wire.Type
	value      wire.Data
}

// Check finds an update that this version cannot read.
func (u Update) Check() error {
	_, err := parseUpdate(u)
	return err
}

func parseUpdate(u Update) (parsedUpdate, error) {
	zone, err := wire.ParseName(u.Zone)
	if err != nil {
		return parsedUpdate{}, err
	}
	parsed := parsedUpdate{zone: zone.Key()}
	for _, p := range u.Prerequisites {
		wanted, err := parsePrerequisite(p, parsed.zone)
		if err != nil {
			return parsedUpdate{}, err
		}
		parsed.prerequisites = append(parsed.prerequisites, wanted)
	}
	for _, s := range u.Steps {
		wanted, err := parseStep(s, parsed.zone)
		if err != nil {
			return parsedUpdate{}, err
		}
		parsed.steps = append(parsed.steps, wanted)
	}
	return parsed, nil
}

func parsePrerequisite(p Prerequisite, zone wire.Name) (parsedPrerequisite, error) {
	name, err := parseNameIn(zone, p.Name)
	if err != nil {
		return parsedPrerequisite{}, err
	}
	parsed := parsedPrerequisite{condition: p.Condition, name: name.Key()}
	switch p.Condition {
	case wire.NameExists, wire.NameIsAbsent:
	case wire.SetExists, wire.SetIsAbsent:
		parsed.recordType, err = wire.ParseAnyType(p.Type)
	case wire.SetHolds:
		if parsed.recordType, err = wire.ParseAnyType(p.Type); err == nil {
			parsed.value, err = wire.ParseData(parsed.recordType, p.Value)
		}
	default:
		err = fmt.Errorf("unknown condition %q", p.Condition)
	}
	return parsed, err
}

func parseStep(s Step, zone wire.Name) (parsedStep, error) {
	name, err := parseNameIn(zone, s.Name)
	if err != nil {
		return parsedStep{}, err
	}
	parsed := parsedStep{Step: s, name: name, key: name.Key()}
	switch s.Action {
	case wire.DeleteName:
	case wire.DeleteSet:
		parsed.recordType, err = wire.ParseAnyType(s.Type)
	case wire.AddValue, wire.DeleteValue:
		if s.Action == wire.AddValue && s.ID == "" {
			err = errors.New("a step that adds a value has no ID")
		} else if parsed.recordType, err = wire.ParseType(s.Type); err == nil {
			parsed.value, err = wire.ParseData(parsed.recordType, s.Value)
		}
	default:
		err = fmt.Errorf("unknown action %q", s.Action)
	}
	return parsed, err
}

// parseNameIn takes the zone's name as a Key.
func parseNameIn(zone wire.Name, text string) (wire.Name, error) {
	name, err := wire.ParseName(text)
	if err != nil {
		return "", err
	}
	if _, ok := name.Key().LabelsBelow(zone); !ok {
		return "", fmt.Errorf("%q is not in the zone %q", text, zone)
	}
	return name, nil
}

// Limits say what the writer of an update may change.
type Limits interface {
	AllowsZone(zone wire.Name) bool
	AllowsName(name wire.Name) bool
	AllowsType(recordType wire.Type) bool
}

// ApplyUpdate makes a writer's update, or refuses it and changes nothing. An
// error means that this version cannot read the update.
func (s *Store) ApplyUpdate(writer owners.Owner, limits Limits, u Update) (Outcome, error) {
	parsed, err := parseUpdate(u)
	if err != nil {
		// Only the text, because wrapping a *problem.Problem would make this a refusal.
		return Outcome{}, errors.New(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z := s.byName[parsed.zone]
	if z == nil {
		return *refuse(wire.NotAuthoritative, "there is no zone %q", u.Zone), nil
	}
	if !limits.AllowsZone(parsed.zone) {
		return *refuse(wire.Refused, "the key may not change the zone %q", u.Zone), nil
	}
	if refusal := z.checkPrerequisites(parsed.prerequisites); refusal != nil {
		return *refusal, nil
	}
	e := &edit{zone: z, writer: writer, limits: limits, before: map[place]*recordSet{}}
	for _, step := range parsed.steps {
		if refusal := e.make(step); refusal != nil {
			e.undo()
			return *refusal, nil
		}
	}
	if refusal := e.checkSizes(); refusal != nil {
		e.undo()
		return *refusal, nil
	}
	e.restoreUnchanged()
	if e.hasChanges() {
		z.changed()
	}
	return Outcome{Code: wire.Success}, nil
}

// TouchedBy returns the zone of an update, and the IDs of the record sets that
// the update can make, change or delete, each once and in the same order on every
// node. It returns none if there is no such zone. An error means that this version
// cannot read the update.
func (s *Store) TouchedBy(u Update) (zoneID string, setIDs []string, err error) {
	parsed, err := parseUpdate(u)
	if err != nil {
		// Only the text, because wrapping a *problem.Problem would make this a refusal.
		return "", nil, errors.New(err.Error())
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	z := s.byName[parsed.zone]
	if z == nil {
		return "", nil, nil
	}
	seen := map[string]bool{}
	touch := func(id string) {
		if !seen[id] {
			seen[id] = true
			setIDs = append(setIDs, id)
		}
	}
	for _, step := range parsed.steps {
		if held := z.heldAt(step.key); held != nil {
			for _, recordType := range slices.Sorted(maps.Keys(held.sets)) {
				if step.Action == wire.DeleteName || recordType == step.recordType {
					touch(held.sets[recordType].ID)
				}
			}
		}
		if step.Action == wire.AddValue {
			touch(step.ID)
		}
	}
	return z.ID, setIDs, nil
}

func (z *zone) checkPrerequisites(prerequisites []parsedPrerequisite) *Outcome {
	wanted := map[place][]wire.Data{}
	for _, p := range prerequisites {
		at := place{p.name, p.recordType}
		switch p.condition {
		case wire.NameExists:
			if !z.isInUse(p.name) {
				return refuse(wire.NameError, "a prerequisite failed: %q has no records", p.name)
			}
		case wire.NameIsAbsent:
			if z.isInUse(p.name) {
				return refuse(wire.NameInUse, "a prerequisite failed: %q has records", p.name)
			}
		case wire.SetExists:
			if len(z.values(at)) == 0 {
				return refuse(wire.SetNotInUse, "a prerequisite failed: %q has no %s record set", p.name, p.recordType)
			}
		case wire.SetIsAbsent:
			if len(z.values(at)) > 0 {
				return refuse(wire.SetInUse, "a prerequisite failed: %q has a %s record set", p.name, p.recordType)
			}
		case wire.SetHolds:
			if !slices.ContainsFunc(wanted[at], p.value.Equal) {
				wanted[at] = append(wanted[at], p.value)
			}
		}
	}
	for _, p := range prerequisites {
		at := place{p.name, p.recordType}
		values, isLeft := wanted[at]
		if isLeft && !sameData(z.values(at), values) {
			return refuse(wire.SetNotInUse, "a prerequisite failed: %q has other %s values", p.name, p.recordType)
		}
		// Comparing once for each value would block every lookup for seconds.
		delete(wanted, at)
	}
	return nil
}

// isInUse reports whether the name has records. An empty non-terminal has none.
func (z *zone) isInUse(name wire.Name) bool {
	held := z.heldAt(name)
	return name == z.parsed.key || held != nil && len(held.sets) > 0
}

// heldAt finds a name of the zone, which is a Key, or returns nil if the zone
// holds nothing at or below it.
func (z *zone) heldAt(name wire.Name) *heldName {
	labels, _ := name.LabelsBelow(z.parsed.key)
	return z.apex.find(labels)
}

func (z *zone) values(at place) []wire.Data {
	if at.name == z.parsed.key && at.recordType == wire.TypeSOA {
		return []wire.Data{z.soa(z.parsed.name, z.SOA.TTL).Data}
	}
	if set := z.at(at); set != nil {
		return set.parsed.values
	}
	return nil
}

func (z *zone) at(at place) *recordSet {
	held := z.heldAt(at.name)
	if held == nil {
		return nil
	}
	return held.sets[at.recordType]
}

// sameData compares two lists that have no value twice.
func sameData(a, b []wire.Data) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(value wire.Data) bool { return !slices.ContainsFunc(b, value.Equal) })
}

// place is where a record set is in its zone. The name is a Key.
type place struct {
	name       wire.Name
	recordType wire.Type
}

// edit makes the steps of one update. Each one sees what those before it did, so
// they change the zone itself, whose lock keeps readers away until the end.
type edit struct {
	zone   *zone
	writer owners.Owner
	limits Limits
	// before has every record set that the update touched as it was, or nil for
	// one that did not exist. The sets in the zone that replace them are the
	// edit's own to change.
	before map[place]*recordSet
}

func (e *edit) make(step parsedStep) *Outcome {
	at := place{step.key, step.recordType}
	if !e.limits.AllowsName(at.name) {
		return refuse(wire.Refused, "the key may not change the name %q", step.Name)
	}
	if step.Action == wire.DeleteName {
		return e.deleteName(at.name)
	}
	if !e.limits.AllowsType(at.recordType) {
		return refuse(wire.Refused, "the key may not change records of type %s, such as at %q", at.recordType, step.Name)
	}
	switch step.Action {
	case wire.AddValue:
		return e.add(at, step)
	case wire.DeleteValue:
		return e.deleteValue(at, step.value)
	default:
		return e.deleteSet(at)
	}
}

func (e *edit) add(at place, step parsedStep) *Outcome {
	if e.isIgnored(at) {
		return nil
	}
	set, refusal := e.own(at)
	if refusal != nil {
		return refusal
	}
	if set == nil {
		return e.create(at, step)
	}
	same := slices.IndexFunc(set.parsed.values, step.value.Equal)
	set.TTL = step.TTL
	switch {
	case at.recordType == wire.TypeCNAME || at.recordType == wire.TypeDNAME:
		set.Values, set.parsed.values = []string{step.Value}, []wire.Data{step.value}
	case same < 0:
		set.Values, set.parsed.values = append(set.Values, step.Value), append(set.parsed.values, step.value)
	}
	return nil
}

// isIgnored reports whether adding a value has no effect, because a CNAME would
// be beside other records (RFC 2136, section 3.4.2.2).
func (e *edit) isIgnored(at place) bool {
	held := e.zone.heldAt(at.name)
	if at.recordType != wire.TypeCNAME {
		return held != nil && held.sets[wire.TypeCNAME] != nil
	}
	return at.name == e.zone.parsed.key || held != nil && len(held.sets) > 0 && held.sets[wire.TypeCNAME] == nil
}

func (e *edit) create(at place, step parsedStep) *Outcome {
	wanted := RecordSet{
		ID: step.ID, ZoneID: e.zone.ID, Name: step.Name, Type: step.Type, TTL: step.TTL,
		Values: []string{step.Value}, Owner: e.writer,
	}
	// A record set that the same update deleted comes back as the same object.
	if before := e.before[at]; before != nil {
		wanted.ID, wanted.Name = before.ID, before.Name
	}
	parsed, err := parseSet(wanted)
	if err != nil {
		return refuse(wire.Refused, "%s %s: %s", step.Name, step.Type, err)
	}
	labels, _ := at.name.LabelsBelow(e.zone.parsed.key)
	if err := e.zone.checkPlace(step.name, labels, at.recordType); err != nil {
		return refuse(wire.Refused, "%s", err)
	}
	if _, taken := e.zone.sets[wanted.ID]; taken {
		return refuse(wire.ServerFailure, "the ID %q is taken", wanted.ID)
	}
	e.remember(at, nil)
	e.zone.put(&recordSet{wanted, parsed})
	return nil
}

func (e *edit) deleteValue(at place, value wire.Data) *Outcome {
	set, refusal := e.own(at)
	if set == nil || refusal != nil {
		return refusal
	}
	i := slices.IndexFunc(set.parsed.values, value.Equal)
	switch {
	case i < 0:
	case len(set.Values) > 1:
		set.Values, set.parsed.values = slices.Delete(set.Values, i, i+1), slices.Delete(set.parsed.values, i, i+1)
	case !e.isKept(at):
		e.zone.remove(set)
	}
	return nil
}

func (e *edit) deleteSet(at place) *Outcome {
	if e.isKept(at) {
		return nil
	}
	set, refusal := e.own(at)
	if set != nil {
		e.zone.remove(set)
	}
	return refusal
}

func (e *edit) deleteName(name wire.Name) *Outcome {
	held := e.zone.heldAt(name)
	if held == nil {
		return nil
	}
	for _, recordType := range slices.Sorted(maps.Keys(held.sets)) {
		at := place{name, recordType}
		if !e.isKept(at) && !e.limits.AllowsType(recordType) {
			return refuse(wire.Refused, "the key may not delete the %s record set at %q", recordType, name)
		}
		if refusal := e.deleteSet(at); refusal != nil {
			return refusal
		}
	}
	return nil
}

// isKept reports whether an update never deletes the whole set, because the
// zone's own NS records stay (RFC 2136, section 3.4.2.3). Its SOA is not a set.
func (e *edit) isKept(at place) bool {
	return at.name == e.zone.parsed.key && at.recordType == wire.TypeNS
}

// own returns the record set for the update to change, or nil if there is none.
func (e *edit) own(at place) (*recordSet, *Outcome) {
	set := e.zone.at(at)
	if set == nil {
		return nil, nil
	}
	if err := set.checkWriter(e.writer); err != nil {
		refusal := refuse(wire.Refused, "%q %s: %s", at.name, at.recordType, err)
		if refused, ok := errors.AsType[*owners.RefusedError](err); ok {
			refusal.NotOwned = &NotOwned{e.zone.ID, set.ID, refused.Refusal}
		}
		return nil, refusal
	}
	if e.remember(at, set) {
		changing := *set
		changing.Values, changing.parsed.values = slices.Clone(set.Values), slices.Clone(set.parsed.values)
		set = &changing
		e.zone.put(set)
	}
	return set, nil
}

// remember keeps what was at a place before the update, and reports whether this
// is the first time that the update touches it.
func (e *edit) remember(at place, set *recordSet) bool {
	if _, touched := e.before[at]; touched {
		return false
	}
	e.before[at] = set
	return true
}

func (e *edit) undo() {
	for at, before := range e.before {
		if set := e.zone.at(at); set != nil {
			e.zone.remove(set)
		}
		if before != nil {
			e.zone.put(before)
		}
	}
}

func (e *edit) checkSizes() *Outcome {
	for at := range e.before {
		if set := e.zone.at(at); set != nil && !wire.FitInMessage(set.records(set.parsed.name)) {
			return refuse(wire.Refused, "the %s values of %q do not fit in one DNS message", at.recordType, at.name)
		}
	}
	return nil
}

// restoreUnchanged gives a record set that has the same values as before the
// spelling that it had.
func (e *edit) restoreUnchanged() {
	for at, before := range e.before {
		if before != nil && sameContent(before, e.zone.at(at)) {
			e.zone.put(before)
		}
	}
}

func (e *edit) hasChanges() bool {
	for at, before := range e.before {
		if !sameContent(before, e.zone.at(at)) {
			return true
		}
	}
	return false
}

// sameContent compares what one place had at two times. It had nothing if a set
// is nil.
func sameContent(a, b *recordSet) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.TTL == b.TTL && sameData(a.parsed.values, b.parsed.values)
}

func (z *zone) put(set *recordSet) {
	labels, _ := set.parsed.key.LabelsBelow(z.parsed.key)
	z.sets[set.ID] = set
	z.apex.add(labels, set)
}

func (z *zone) remove(set *recordSet) {
	labels, _ := set.parsed.key.LabelsBelow(z.parsed.key)
	delete(z.sets, set.ID)
	z.apex.remove(labels, set.parsed.recordType)
}
