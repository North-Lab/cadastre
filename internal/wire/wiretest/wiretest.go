// Package wiretest has what the tests of several packages say about DNS messages.
package wiretest

import (
	"errors"
	"fmt"
	"slices"

	"github.com/North-Lab/cadastre/internal/wire"
)

// Reachable returns, as Keys, a name and every name that CNAMEs can lead to from there.
func Reachable(name wire.Name, records []wire.Record) []wire.Name {
	names := []wire.Name{name.Key()}
	for i := 0; i < len(names); i++ {
		for _, r := range records {
			target := r.Data.Target().Key()
			if r.Data.Type() == wire.TypeCNAME && r.Name.Key() == names[i] && !slices.Contains(names, target) {
				names = append(names, target)
			}
		}
	}
	return names
}

// CheckAnswer names each record of an answer section that does not belong to the
// question. Unlike the code under test, it does not choose one chain of CNAMEs.
func CheckAnswer(q wire.Query, records []wire.Record) error {
	reached := Reachable(q.Name, records)
	var strays []error
	for _, r := range records {
		owner, recordType := r.Name.Key(), r.Data.Type()
		if covered, _, signed := r.Data.Signature(); signed && q.Type != wire.TypeRRSIG && q.Type != wire.TypeANY {
			if !q.DNSSEC {
				strays = append(strays, fmt.Errorf("%s %s has a signature of %s, which nobody asked for", q.Name, q.Type, owner))
			}
			recordType = covered
		}
		isAboveReached := slices.ContainsFunc(reached, func(name wire.Name) bool {
			labels, ok := name.LabelsBelow(owner)
			return ok && len(labels) > 0
		})
		switch {
		case recordType == wire.TypeDNAME && isAboveReached:
		case !slices.Contains(reached, owner):
			strays = append(strays, fmt.Errorf("%s %s has an answer about %s", q.Name, q.Type, owner))
		case recordType != q.Type && recordType != wire.TypeCNAME && q.Type != wire.TypeANY:
			strays = append(strays, fmt.Errorf("%s %s has an answer of type %s", q.Name, q.Type, recordType))
		}
	}
	return errors.Join(strays...)
}
