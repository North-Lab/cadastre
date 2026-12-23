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

// Answerer answers questions that no local zone answers.
type Answerer interface {
	// Enabled reports whether there is an upstream to ask.
	Enabled() bool
	Answer(q wire.Query) wire.Response
}

// Handler answers allowed clients from the local zones first, and then from
// elsewhere, which asks upstreams. A local CNAME can lead from one to the other.
func Handler(access Access, local zones.Reader, elsewhere Answerer) wire.Handler {
	return func(q wire.Query) wire.Response {
		if !access.Allows(q.Client) {
			return wire.Response{Code: wire.Refused}
		}
		forwards := elsewhere.Enabled()
		response := wire.Response{Code: wire.Refused}
		if q.Type.IsForOneAnswer() {
			response = resolve(q, local, elsewhere, forwards)
		}
		response.RecursionAvailable = forwards
		return response
	}
}

func resolve(q wire.Query, local zones.Reader, elsewhere Answerer, forwards bool) wire.Response {
	found, elsewhereName := local.Lookup(q)
	if elsewhereName == "" {
		return found
	}
	response := wire.Response{Code: wire.Refused}
	if forwards {
		q.Name = elsewhereName
		response = elsewhere.Answer(q)
		// A name error would also deny the local names below this one (RFC 8020).
		// With CNAMEs in the answer, it is about the name that they lead to.
		if response.Code == wire.NameError && len(response.Answer) == 0 && local.HasNamesIn(elsewhereName) {
			response.Code, response.AuthenticatedData = wire.Success, false
		}
	}
	switch {
	case len(found.Answer) == 0:
		return response
	case response.Code == wire.Refused:
		// The CNAMEs alone are a correct answer, which the client can follow.
		return found
	}
	// The local CNAMEs are not signed, so the AD flag cannot hold (RFC 4035, section 3.2.3).
	return wire.Response{
		Code:          response.Code,
		Authoritative: found.Authoritative,
		Answer:        append(found.Answer, response.Answer...),
		Authority:     response.Authority,
	}
}
