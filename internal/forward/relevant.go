package forward

import (
	"errors"
	"slices"

	"github.com/North-Lab/cadastre/internal/wire"
)

// maxNegativeTTL keeps a mistake in a zone from hiding a new name for long.
// RFC 2308, section 5, asks for a limit and suggests one to three hours.
const maxNegativeTTL = 3 * 60 * 60

var errReferral = errors.New("it referred to other servers instead of answering, so it does not resolve names for others")

type nameAndType struct {
	name       wire.Name
	recordType wire.Type
}

// relevant returns what belongs to the question in an upstream's response, and
// for how many seconds that may be kept. Everything else is left out, because
// a server could use it to plant records of other names (RFC 5452, section 6).
func relevant(q wire.Query, response wire.Response) (wire.Response, uint32, error) {
	chain, answered := follow(q, response.Answer)
	last := chain[len(chain)-1]
	kept := wire.Response{Code: response.Code, AuthenticatedData: response.AuthenticatedData}
	for _, r := range response.Answer {
		if answers(r, q, chain) {
			kept.Answer = append(kept.Answer, r)
		}
	}

	soa := slices.IndexFunc(response.Authority, func(r wire.Record) bool {
		return r.Data.Type() == wire.TypeSOA && isIn(last, r.Name.Key())
	})
	if !answered && soa < 0 {
		if response.Code == wire.Success && len(kept.Answer) == 0 && slices.ContainsFunc(response.Authority, func(r wire.Record) bool { return r.Data.Type() == wire.TypeNS }) {
			return wire.Response{}, 0, errReferral
		}
		// RFC 2308, section 5: without an SOA, nothing says how long it holds.
		return kept, 0, nil
	}
	if !answered {
		negative := response.Authority[soa]
		minimum, _ := negative.Data.NegativeTTL()
		negative.TTL = min(negative.TTL, minimum, maxNegativeTTL)
		kept.Authority = append(kept.Authority, negative)
	}
	if q.DNSSEC {
		kept.Authority = append(kept.Authority, proofs(response.Authority, chain, kept.Authority)...)
	}
	// The cache counts records, and not the spare room that append leaves.
	kept.Answer, kept.Authority = slices.Clone(kept.Answer), slices.Clone(kept.Authority)
	return kept, shortestTTL(kept), nil
}

// follow returns the name asked for and the names its CNAMEs lead to, as Keys,
// and whether the last one has records of the type asked for.
func follow(q wire.Query, records []wire.Record) (chain []wire.Name, answered bool) {
	name := q.Name.Key()
	for {
		chain = append(chain, name)
		var target wire.Name
		for _, r := range records {
			if r.Name.Key() != name {
				continue
			}
			if r.Data.Type() == q.Type || q.Type == wire.TypeANY {
				return chain, true
			}
			if r.Data.Type() == wire.TypeCNAME {
				target = r.Data.Target().Key()
			}
		}
		if target == "" || slices.Contains(chain, target) {
			return chain, false
		}
		name = target
	}
}

// answers reports whether a record of the answer section belongs there.
func answers(r wire.Record, q wire.Query, chain []wire.Name) bool {
	recordType := r.Data.Type()
	if covered, _, signed := r.Data.Signature(); signed && q.Type != wire.TypeRRSIG && q.Type != wire.TypeANY {
		if !q.DNSSEC {
			return false
		}
		recordType = covered
	}
	owner := r.Name.Key()
	last := chain[len(chain)-1]
	switch {
	case owner == last && (recordType == q.Type || q.Type == wire.TypeANY):
		return true
	case recordType == wire.TypeDNAME:
		return slices.ContainsFunc(chain[:len(chain)-1], func(name wire.Name) bool { return name != owner && isIn(name, owner) })
	default:
		return recordType == wire.TypeCNAME && owner != last && slices.Contains(chain, owner)
	}
}

// proofs returns the signatures of the records already kept from the authority
// section, and the signed records that prove what does not exist.
func proofs(authority []wire.Record, chain []wire.Name, kept []wire.Record) []wire.Record {
	proven := map[nameAndType]bool{}
	for _, r := range kept {
		proven[nameAndType{r.Name.Key(), r.Data.Type()}] = true
	}
	for _, r := range authority {
		covered, signer, signed := r.Data.Signature()
		signer = signer.Key()
		if signed && (covered == wire.TypeNSEC || covered == wire.TypeNSEC3) && isIn(r.Name.Key(), signer) &&
			slices.ContainsFunc(chain, func(name wire.Name) bool { return isIn(name, signer) }) {
			proven[nameAndType{r.Name.Key(), covered}] = true
		}
	}
	var found []wire.Record
	for _, r := range authority {
		recordType := r.Data.Type()
		if covered, _, signed := r.Data.Signature(); signed {
			recordType = covered
		} else if recordType == wire.TypeSOA {
			continue
		}
		if proven[nameAndType{r.Name.Key(), recordType}] {
			found = append(found, r)
		}
	}
	return found
}

// isIn reports whether a name is a domain's own name or below it. Both must be Keys.
func isIn(name, domain wire.Name) bool {
	_, ok := name.LabelsBelow(domain)
	return ok
}

// shortestTTL is 0 without records.
func shortestTTL(response wire.Response) uint32 {
	if len(response.Answer)+len(response.Authority) == 0 {
		return 0
	}
	shortest := ^uint32(0)
	for _, section := range [][]wire.Record{response.Answer, response.Authority} {
		for _, r := range section {
			shortest = min(shortest, r.TTL)
		}
	}
	return shortest
}
