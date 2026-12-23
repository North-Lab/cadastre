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

// types lists the types of the name's record sets.
func (n *heldName) types() string {
	var names []string
	for _, t := range slices.Sorted(maps.Keys(n.sets)) {
		names = append(names, t.String())
	}
	return strings.Join(names, ", ")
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

// maxAsked bounds the names in one answer. A DNAME that points below itself makes
// a new name every time. The client can ask again from where the answer ends.
const maxAsked = 16

// Lookup answers a question from the zones, following CNAMEs and DNAMEs from
// zone to zone. It returns false when the name is in none of them.
func (s *Store) Lookup(q wire.Query) (wire.Response, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	z := s.closest(q.Name)
	if z == nil {
		return wire.Response{}, false
	}
	response := wire.Response{Authoritative: true}
	asked := map[wire.Name]bool{}
	for z != nil && !asked[q.Name.Key()] && len(asked) < maxAsked {
		asked[q.Name.Key()] = true
		if parent := s.parentSide(q, z); parent != nil {
			parent.answerDS(q, &response)
			break
		}
		target := z.answer(q, &response)
		if target == "" {
			break
		}
		q.Name = target
		z = s.closest(target)
	}
	return response, true
}

// parentSide returns the zone above z when it has to answer instead of z, which
// is so for DS at the top of z (RFC 4035, section 3.1.4.1).
func (s *Store) parentSide(q wire.Query, z *zone) *zone {
	above, ok := z.parsed.key.Parent()
	if q.Type != wire.TypeDS || q.Name.Key() != z.parsed.key || !ok {
		return nil
	}
	return s.closest(above)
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

// answer adds what the zone says about the question to the response. When that
// is a CNAME or a DNAME to follow, it returns the target.
func (z *zone) answer(q wire.Query, response *wire.Response) (target wire.Name) {
	if cut := z.delegation(q); cut != nil {
		z.refer(cut, response)
		return ""
	}
	labels, _ := q.Name.Key().LabelsBelow(z.parsed.key)
	place := z.apex
	for _, label := range slices.Backward(labels) {
		if dname := place.sets[wire.TypeDNAME]; dname != nil {
			return dname.redirect(q, response)
		}
		child := place.children[label]
		if child == nil {
			// The closest name that exists is place, so only its wildcard can match (RFC 4592).
			if child = place.children[wildcard]; child == nil {
				response.Code = wire.NameError
				response.Authority = z.negativeSOA()
				return ""
			}
			place = child
			break
		}
		place = child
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

// delegation returns the NS record set that takes the question out of this zone,
// or nil. The parent's side of a zone cut answers for DS itself (RFC 4035,
// section 3.1.4.1).
func (z *zone) delegation(q wire.Query) *recordSet {
	labels, _ := q.Name.Key().LabelsBelow(z.parsed.key)
	if q.Type == wire.TypeDS && len(labels) > 0 {
		labels = labels[1:]
	}
	place := z.apex
	for _, label := range slices.Backward(labels) {
		if place = place.children[label]; place == nil {
			return nil
		}
		if ns := place.sets[wire.TypeNS]; ns != nil {
			return ns
		}
	}
	return nil
}

// answerDS answers for the name of a zone that is held apart from this one. The
// name exists even if this zone has nothing for it.
func (z *zone) answerDS(q wire.Query, response *wire.Response) {
	if cut := z.delegation(q); cut != nil {
		z.refer(cut, response)
		return
	}
	labels, _ := q.Name.Key().LabelsBelow(z.parsed.key)
	if place := z.apex.find(labels); place != nil && place.sets[wire.TypeDS] != nil {
		response.Answer = append(response.Answer, place.sets[wire.TypeDS].records(q.Name)...)
		return
	}
	response.Authority = z.negativeSOA()
}

// redirect answers for a name below a DNAME, with the CNAME that it stands for
// (RFC 6672, section 3.2). It returns the target when that is to be followed.
func (set *recordSet) redirect(q wire.Query, response *wire.Response) (target wire.Name) {
	itself := set.records(set.parsed.name)[0]
	isSame := func(r wire.Record) bool { return r.Name == itself.Name && r.Data.Equal(itself.Data) }
	if !slices.ContainsFunc(response.Answer, isSame) {
		response.Answer = append(response.Answer, itself)
	}
	target, fits := q.Name.Move(set.parsed.name, set.parsed.values[0].Target())
	if !fits {
		response.Code = wire.NameTooLong
		return ""
	}
	response.Answer = append(response.Answer, wire.Record{Name: q.Name, TTL: set.TTL, Data: wire.Alias(target)})
	if q.Type == wire.TypeCNAME || q.Type == wire.TypeANY {
		return ""
	}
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
