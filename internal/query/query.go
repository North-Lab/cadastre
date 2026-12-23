// Package query decides how a query is answered: the ordered steps of ADR 0007.
package query

import (
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

// Handler answers from the local zones and refuses everything else.
func Handler(local *zones.Store) wire.Handler {
	return func(q wire.Query) wire.Response {
		if q.Type == wire.TypeAXFR || q.Type == wire.TypeIXFR {
			return wire.Response{Code: wire.Refused}
		}
		if response, found := local.Lookup(q); found {
			return response
		}
		return wire.Response{Code: wire.Refused}
	}
}
