package zones

import "github.com/North-Lab/cadastre/internal/wire"

// Transfer returns every record of the zone with that name, with its SOA record
// at both ends (RFC 5936, section 2.2), or false if there is no such zone. All
// are from the same version. They include what the zone holds but does not answer
// for, such as the names below a delegation (section 3.5).
func (s *Store) Transfer(name wire.Name) ([]wire.Record, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	z := s.byName[name.Key()]
	if z == nil {
		return nil, false
	}
	soa := z.soa(z.parsed.name, z.SOA.TTL)
	records := []wire.Record{soa}
	for _, set := range z.sortedSets() {
		records = append(records, set.records(set.parsed.name)...)
	}
	return append(records, soa), true
}
