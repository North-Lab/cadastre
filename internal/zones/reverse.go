package zones

import (
	"cmp"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Reverse records are never stored. Every node works them out from the record
// sets that ask for them, after each change and after a restore (ADR 0015).

// ReverseConflict says why an address of a record set has no reverse record,
// although its reverse zone exists.
type ReverseConflict struct {
	Address string
	Reason  string
}

// maxReverseNames bounds the names of one address, so that a generated record
// set always fits in one DNS message.
const maxReverseNames = 100

type nameSet map[wire.Name]bool

type reverseRecords struct {
	// wanted has the record sets that ask for a reverse record, by its name.
	wanted map[wire.Name]map[*recordSet]bool
	// generated has the PTR record sets that exist because of them.
	generated map[wire.Name]*recordSet
}

func newReverseRecords() reverseRecords {
	return reverseRecords{map[wire.Name]map[*recordSet]bool{}, map[wire.Name]*recordSet{}}
}

func (p parsedSet) reverseNames() []wire.Name {
	if !p.wantsReverse {
		return nil
	}
	names := make([]wire.Name, 0, len(p.values))
	for _, value := range p.values {
		if address, ok := value.Address(); ok {
			names = append(names, wire.ReverseName(address))
		}
	}
	return names
}

func (r reverseRecords) want(set *recordSet) {
	for _, name := range set.parsed.reverseNames() {
		if r.wanted[name] == nil {
			r.wanted[name] = map[*recordSet]bool{}
		}
		r.wanted[name][set] = true
	}
}

func (r reverseRecords) unwant(set *recordSet) {
	for _, name := range set.parsed.reverseNames() {
		delete(r.wanted[name], set)
		if len(r.wanted[name]) == 0 {
			delete(r.wanted, name)
		}
	}
}

// addWantedBySetsBelow adds the reverse names that record sets at or below top want.
func (r reverseRecords) addWantedBySetsBelow(top wire.Name, names nameSet) {
	for name, sets := range r.wanted {
		for set := range sets {
			if _, ok := set.parsed.key.LabelsBelow(top); ok {
				names[name] = true
			}
		}
	}
}

// addReverseNamesBelow adds the wanted reverse names that are at or below top.
func (r reverseRecords) addReverseNamesBelow(top wire.Name, names nameSet) {
	for name := range r.wanted {
		if _, ok := name.LabelsBelow(top); ok {
			names[name] = true
		}
	}
}

// reverseNamesOf returns every name whose generated records a change could
// affect. It does not look at the operation or the record type, because settle
// leaves a result that stays the same alone, while a name that is missing here
// would keep a stale record until the next restore.
func (s *Store) reverseNamesOf(c Change) nameSet {
	names := nameSet{}
	addZone := func(z parsedZone) {
		s.reverse.addReverseNamesBelow(z.key, names)
		s.reverse.addWantedBySetsBelow(z.key, names)
	}
	addSet := func(set parsedSet) {
		s.reverse.addReverseNamesBelow(set.key, names)
		for _, name := range set.reverseNames() {
			names[name] = true
		}
	}
	// A deletion or takeover has only the ID of its object, so it does not parse.
	if c.Zone != nil {
		if parsed, err := parseZone(*c.Zone); err == nil {
			addZone(parsed)
		}
		if z := s.byID[c.Zone.ID]; z != nil {
			addZone(z.parsed)
		}
	}
	if c.RecordSet != nil {
		if parsed, err := parseSet(*c.RecordSet); err == nil {
			addSet(parsed)
		}
		if set := s.existing(*c.RecordSet); set != nil {
			addSet(set.parsed)
		}
	}
	return names
}

// reverseNamesOfSteps does for an update of one zone what reverseNamesOf does for a change.
func (s *Store) reverseNamesOfSteps(z *zone, steps []parsedStep) nameSet {
	names, touched := nameSet{}, nameSet{}
	for _, step := range steps {
		if address, ok := step.value.Address(); ok {
			names[wire.ReverseName(address)] = true
		}
		if touched[step.key] {
			continue
		}
		touched[step.key] = true
		if held := z.heldAt(step.key); held != nil {
			for _, set := range held.sets {
				for _, name := range set.parsed.reverseNames() {
					names[name] = true
				}
			}
		}
	}
	if !z.parsed.key.IsReverse() {
		return names
	}
	// Going through the wanted names once for each step would block every lookup for long.
	for name := range s.reverse.wanted {
		for above, ok := name, true; ok; above, ok = above.Parent() {
			if touched[above] {
				names[name] = true
				break
			}
		}
	}
	return names
}

func (s *Store) existing(set RecordSet) *recordSet {
	if z := s.byID[set.ZoneID]; z != nil {
		return z.sets[set.ID]
	}
	return nil
}

// checkNotGenerated refuses to change a generated record set.
func (s *Store) checkNotGenerated(c Change) error {
	if c.RecordSet == nil || c.Operation == CreateRecordSet {
		return nil
	}
	set := s.existing(*c.RecordSet)
	if set == nil || !set.generated {
		return nil
	}
	return problem.New(problem.Conflict, "", fmt.Sprintf("%s, or create a PTR record set for %q to replace it", generatedRefusal(set), set.Name))
}

func generatedRefusal(set *recordSet) string {
	return fmt.Sprintf("the record set is generated from the addresses of %s; change those record sets instead", strings.Join(set.Values, ", "))
}

// lift takes the generated record sets of these names away, so that none is in
// the way of what a person writes.
func (s *Store) lift(names nameSet) map[wire.Name]*recordSet {
	lifted := map[wire.Name]*recordSet{}
	for name := range names {
		set := s.reverse.generated[name]
		if set == nil {
			continue
		}
		lifted[name] = set
		delete(s.reverse.generated, name)
		s.byID[set.ZoneID].remove(set)
	}
	return lifted
}

// settle generates the record sets of these names. It returns the zones in which
// they differ from those that were lifted, which need a new serial number.
func (s *Store) settle(names nameSet, lifted map[wire.Name]*recordSet) map[*zone]bool {
	changed := map[*zone]bool{}
	for name := range names {
		before := lifted[name]
		// An error is not lost: checkReverse gives it to every reader.
		after, _ := s.generate(name)
		if after != nil {
			s.byID[after.ZoneID].put(after)
			s.reverse.generated[name] = after
		}
		if before != nil && after != nil && before.ZoneID == after.ZoneID && before.sameSettings(after.RecordSet) {
			continue
		}
		for _, set := range []*recordSet{before, after} {
			if set == nil {
				continue
			}
			if z := s.byID[set.ZoneID]; z != nil {
				changed[z] = true
			}
		}
	}
	return changed
}

// generate returns the record set that a reverse name should have, or nil. The
// error says what is in the way of one that record sets want.
func (s *Store) generate(name wire.Name) (*recordSet, error) {
	sources := s.sources(name)
	if len(sources) == 0 {
		return nil, nil
	}
	z, err := s.reverseZone(name)
	if z == nil || err != nil {
		return nil, err
	}
	set := RecordSet{ID: generatedID(z.ID, name), ZoneID: z.ID, Name: string(name), Type: wire.TypePTR.String(), TTL: sources[0].TTL}
	for _, source := range sources {
		set.Values = append(set.Values, source.parsed.name.ZoneFileText())
		set.TTL = min(set.TTL, source.TTL)
	}
	parsed, err := parseSet(set)
	if err != nil {
		return nil, fmt.Errorf("the PTR record set for %q cannot be generated: %w", name, err)
	}
	return &recordSet{RecordSet: set, parsed: parsed, generated: true, sources: sources}, nil
}

// generatedID stays the same for as long as the zone exists, on every node.
func generatedID(zoneID string, name wire.Name) string {
	sum := sha256.Sum256([]byte(zoneID + " " + string(name)))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:16]))
}

// reverseZone returns the zone for a reverse name, or nil while there is none.
// The error says why the name cannot have a generated record set there.
func (s *Store) reverseZone(name wire.Name) (*zone, error) {
	z := s.closest(name)
	if z == nil || !z.parsed.key.IsReverse() {
		return nil, nil
	}
	if cut := z.delegation(wire.Query{Name: name, Type: wire.TypePTR}); cut != nil {
		return z, fmt.Errorf("%q is delegated to other servers by the NS record set of %q", name, cut.Name)
	}
	labels, _ := name.LabelsBelow(z.parsed.key)
	if place := z.apex.find(labels); place != nil {
		if set := place.sets[wire.TypePTR]; set != nil && !set.generated {
			return z, fmt.Errorf("%q already has a PTR record set that was not generated, with the ID %q, and it belongs to %s", name, set.ID, set.Owner)
		}
	}
	return z, z.checkPlace(name, labels, wire.TypePTR)
}

// sources returns the record sets whose names an address gets, in an order that
// does not depend on when they were made.
func (s *Store) sources(name wire.Name) []*recordSet {
	var sources []*recordSet
	for set := range s.reverse.wanted[name] {
		if s.hiddenBy(set) == nil {
			sources = append(sources, set)
		}
	}
	slices.SortFunc(sources, func(a, b *recordSet) int { return cmp.Compare(a.parsed.key, b.parsed.key) })
	return sources[:min(len(sources), maxReverseNames)]
}

// hiddenBy returns the more specific zone that answers for the name of a record
// set instead of its own zone, or nil.
func (s *Store) hiddenBy(set *recordSet) *zone {
	if z := s.closest(set.parsed.key); z.ID != set.ZoneID {
		return z
	}
	return nil
}

// shown returns a record set as readers see it.
func (s *Store) shown(set *recordSet) ShownRecordSet {
	shown := ShownRecordSet{RecordSet: set.RecordSet, Generated: set.generated}
	for i, name := range set.parsed.reverseNames() {
		if err := s.checkReverse(name, set); err != nil {
			shown.ReverseConflicts = append(shown.ReverseConflicts, ReverseConflict{set.Values[i], err.Error()})
		}
	}
	return shown
}

func (s *Store) checkReverse(name wire.Name, set *recordSet) error {
	z, err := s.reverseZone(name)
	if z == nil {
		return nil
	}
	if other := s.hiddenBy(set); other != nil {
		return fmt.Errorf("the zone %q answers for this name instead", other.Name)
	}
	var refusal *problem.Problem
	if errors.As(err, &refusal) {
		return errors.New(refusal.Reason)
	}
	if err != nil {
		return err
	}
	generated := s.reverse.generated[name]
	if generated == nil {
		_, err := s.generate(name)
		return err
	}
	if !slices.Contains(generated.sources, set) {
		return fmt.Errorf("%q already has %d names, which is the most that are generated", name, maxReverseNames)
	}
	return nil
}

func checkReverseRecords(wanted bool, name wire.Name, recordType wire.Type) error {
	switch {
	case !wanted:
		return nil
	case recordType != wire.TypeA && recordType != wire.TypeAAAA:
		return invalid("reverse_records", fmt.Errorf("only A and AAAA record sets have addresses to make reverse records for, and this one has the type %s", recordType))
	case isWildcard(name):
		return invalid("reverse_records", errors.New("a wildcard has no name of its own for a reverse record to give"))
	}
	return nil
}
