package zones

import (
	"maps"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/wire"
)

const wildcard = "*"

func isWildcard(name wire.Name) bool { return strings.HasPrefix(string(name), wildcard+".") }

// heldName is one name in a zone. It exists while it or a name below it has a
// record set, so one without any is an empty non-terminal.
type heldName struct {
	sets     map[wire.Type]*recordSet
	children map[string]*heldName
}

// find returns the name for labels, which are in the order they are written,
// or nil.
func (n *heldName) find(labels []string) *heldName {
	for _, label := range slices.Backward(labels) {
		if n = n.children[label]; n == nil {
			return nil
		}
	}
	return n
}

func (n *heldName) add(labels []string, set *recordSet) {
	for _, label := range slices.Backward(labels) {
		child := n.children[label]
		if child == nil {
			child = &heldName{}
			if n.children == nil {
				n.children = map[string]*heldName{}
			}
			n.children[label] = child
		}
		n = child
	}
	if n.sets == nil {
		n.sets = map[wire.Type]*recordSet{}
	}
	n.sets[set.parsed.recordType] = set
}

func (n *heldName) remove(labels []string, recordType wire.Type) {
	if len(labels) == 0 {
		delete(n.sets, recordType)
		return
	}
	last := len(labels) - 1
	child := n.children[labels[last]]
	child.remove(labels[:last], recordType)
	if len(child.sets) == 0 && len(child.children) == 0 {
		delete(n.children, labels[last])
	}
}

// Lookup answers a question from the zones, following CNAMEs from zone to
// zone. It also returns the name to ask elsewhere, if there is one: that is the
// name in the question or what CNAMEs lead to, when no zone answers for it. The
// response then has only those CNAMEs.
func (s *Store) Lookup(q wire.Query) (response wire.Response, elsewhere wire.Name) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	asked := map[wire.Name]bool{}
	for q.Name != "" && !asked[q.Name.Key()] {
		z := s.closest(q.Name)
		if z == nil {
			return response, q.Name
		}
		parent := s.parentSide(q, z)
		found := z.locate(q)
		unanswered := z.Overlay && !z.holds(found, q.Type)
		if parent != nil {
			unanswered = parent.Overlay
		}
		if unanswered {
			return response, q.Name
		}
		if len(asked) == 0 {
			response.Authoritative = true
		}
		asked[q.Name.Key()] = true
		if parent != nil {
			response.Authority = parent.negativeSOA()
			break
		}
		q.Name = z.answer(q, found, &response)
	}
	return response, ""
}

// parentSide returns the zone above z when it has to answer instead of z. That
// is so for DS at the top of z (RFC 4035, section 3.1.4.1), which no zone holds
// because local zones are unsigned. Above an overlay, the public answer can
// prove to a client that z may be unsigned.
func (s *Store) parentSide(q wire.Query, z *zone) *zone {
	above, ok := z.parsed.key.Parent()
	if q.Type != wire.TypeDS || q.Name.Key() != z.parsed.key || !ok {
		return nil
	}
	return s.closest(above)
}

// HasNamesIn reports whether a zone has the domain's own name or one below it.
func (s *Store) HasNamesIn(domain wire.Name) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	domain = domain.Key()
	for name := range s.byName {
		if _, in := name.LabelsBelow(domain); in {
			return true
		}
	}
	z := s.closest(domain)
	if z == nil {
		return false
	}
	labels, _ := domain.LabelsBelow(z.parsed.key)
	return z.apex.find(labels) != nil
}

// closest returns the most specific zone that holds the name, or nil.
func (s *Store) closest(name wire.Name) *zone {
	for name, ok := name.Key(), true; ok; name, ok = name.Parent() {
		if z := s.byName[name]; z != nil {
			return z
		}
	}
	return nil
}

// location is where a zone looks for the answer to a question.
type location struct {
	// name is nil when nothing in the zone matches.
	name *heldName
	// delegated means that name is a zone cut, and that the servers of the zone
	// below it have the answer.
	delegated bool
}

func (z *zone) locate(q wire.Query) location {
	labels, _ := q.Name.Key().LabelsBelow(z.parsed.key)
	place := z.apex
	for i, label := range slices.Backward(labels) {
		child := place.children[label]
		if child == nil {
			// The closest name that exists is place, so only its wildcard can match (RFC 4592).
			return location{name: place.children[wildcard]}
		}
		place = child
		// The parent's side of a zone cut answers for DS itself (RFC 4035, section 3.1.4.1).
		if place.sets[wire.TypeNS] != nil && (i > 0 || q.Type != wire.TypeDS) {
			return location{place, true}
		}
	}
	return location{name: place}
}

// holds reports whether an overlay answers a question itself. The SOA that every
// zone has does not count for other types, or an overlay would always hide the
// public addresses, mail servers and DNSSEC keys of its own name.
func (z *zone) holds(found location, asked wire.Type) bool {
	return found.name != nil && (len(found.name.sets) > 0 || found.name == z.apex && asked == wire.TypeSOA)
}

// answer adds what the zone says about the question to the response. When that
// is a CNAME to follow, it returns the target.
func (z *zone) answer(q wire.Query, found location, response *wire.Response) (target wire.Name) {
	place := found.name
	if place == nil {
		response.Code = wire.NameError
		response.Authority = z.negativeSOA()
		return ""
	}
	if found.delegated {
		z.refer(place.sets[wire.TypeNS], response)
		return ""
	}

	records := z.matching(place, q)
	if alias := place.sets[wire.TypeCNAME]; alias != nil && len(records) == 0 {
		records = alias.records(q.Name)
		target = alias.parsed.values[0].Target()
	}
	if len(records) == 0 {
		response.Authority = z.negativeSOA()
	}
	response.Answer = append(response.Answer, records...)
	return target
}

func (z *zone) matching(place *heldName, q wire.Query) []wire.Record {
	var records []wire.Record
	if place == z.apex && (q.Type == wire.TypeSOA || q.Type == wire.TypeANY) {
		records = append(records, z.soa(q.Name, z.SOA.TTL))
	}
	for _, recordType := range slices.Sorted(maps.Keys(place.sets)) {
		if q.Type == recordType || q.Type == wire.TypeANY {
			records = append(records, place.sets[recordType].records(q.Name)...)
		}
	}
	return records
}

func (set *recordSet) records(owner wire.Name) []wire.Record {
	return set.parsed.records(owner, set.TTL)
}

// refer sends the client to the servers of a zone below this one, with the
// addresses of those servers that this zone knows.
func (z *zone) refer(cut *recordSet, response *wire.Response) {
	if len(response.Answer) == 0 {
		response.Authoritative = false
	}
	response.Authority = cut.records(cut.parsed.name)
	for _, server := range cut.parsed.values {
		labels, inZone := server.Target().Key().LabelsBelow(z.parsed.key)
		if !inZone {
			continue
		}
		place := z.apex.find(labels)
		if place == nil {
			continue
		}
		for _, recordType := range []wire.Type{wire.TypeA, wire.TypeAAAA} {
			if set := place.sets[recordType]; set != nil {
				response.Additional = append(response.Additional, set.records(server.Target())...)
			}
		}
	}
}

func (z *zone) soa(owner wire.Name, ttl uint32) wire.Record {
	soa := z.parsed.soa
	soa.Serial = z.Serial
	return wire.Record{Name: owner, TTL: ttl, Data: soa.Data()}
}

// negativeSOA tells a client how long to remember a negative answer (RFC 2308, section 3).
func (z *zone) negativeSOA() []wire.Record {
	return []wire.Record{z.soa(z.parsed.name, min(z.SOA.TTL, z.SOA.NegativeTTL))}
}
