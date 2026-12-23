// Package query decides how a query is answered: the ordered steps of ADR 0007.
package query

import (
	"net/netip"

	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

// Access says which clients may ask.
type Access interface {
	Allows(client netip.Addr) bool
}

// Answerer answers questions about names that are in no local zone.
type Answerer interface {
	// Enabled reports whether there is an upstream to ask.
	Enabled() bool
	Answer(q wire.Query) wire.Response
}

// Handler answers allowed clients from the local zones first, and then from
// elsewhere, which asks upstreams.
func Handler(access Access, local zones.Reader, elsewhere Answerer) wire.Handler {
	return func(q wire.Query) wire.Response {
		if !access.Allows(q.Client) {
			return wire.Response{Code: wire.Refused}
		}
		response := wire.Response{Code: wire.Refused}
		forwards := elsewhere.Enabled()
		if !q.Type.IsForOneAnswer() {
			response.RecursionAvailable = forwards
			return response
		}
		if found, ok := local.Lookup(q); ok {
			response = found
		} else if forwards {
			response = elsewhere.Answer(q)
		}
		response.RecursionAvailable = forwards
		return response
	}
}
