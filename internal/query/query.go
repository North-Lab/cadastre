// Package query decides how a query is answered: the ordered steps of ADR 0007.
package query

import (
	"net/netip"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/forward"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

const (
	FromLocalZone wire.Reason = "local"
	Blocked       wire.Reason = "blocked"
	// ClientRefused is for a client that client access does not have.
	ClientRefused wire.Reason = "client-refused"
)

// Access says which clients may ask.
type Access interface {
	Allows(client netip.Addr) bool
}

// Filter says which names a client is refused.
type Filter interface {
	RulesFor(client netip.Addr) *filtering.Rules
}

// Answerer answers questions that no local zone answers.
type Answerer interface {
	// Enabled reports whether there is an upstream to ask.
	Enabled() bool
	Answer(q wire.Query) wire.Response
}

// Handler answers allowed clients from the local zones first, and then from
// elsewhere, which asks upstreams, if the filter does not block the name. A local
// CNAME can lead from one to the other.
func Handler(access Access, local zones.Reader, filter Filter, downloads filtering.Downloads, elsewhere Answerer) wire.Handler {
	return func(q wire.Query) wire.Response {
		if !access.Allows(q.Client) {
			return wire.Response{Code: wire.Refused, Reason: ClientRefused}
		}
		filters := func(q wire.Query, ask wire.Handler) wire.Response {
			return filtered(q, filter.RulesFor(q.Client), downloads, ask)
		}
		forwards := elsewhere.Enabled()
		response := wire.Response{Code: wire.Refused, Reason: wire.Unsupported}
		if q.Type.IsForOneAnswer() {
			response = resolve(q, local, filters, elsewhere, forwards)
		}
		response.RecursionAvailable = forwards
		return response
	}
}

// Unfiltered answers the node's own questions as if a client asked them for which
// nothing is filtered, or a blocklist could stop its own updates.
func Unfiltered(local zones.Reader, elsewhere Answerer) wire.Handler {
	return func(q wire.Query) wire.Response {
		return resolve(q, local, func(q wire.Query, ask wire.Handler) wire.Response { return ask(q) }, elsewhere, elsewhere.Enabled())
	}
}

func resolve(q wire.Query, local zones.Reader, filters func(q wire.Query, ask wire.Handler) wire.Response, elsewhere Answerer, forwards bool) wire.Response {
	found, elsewhereName := local.Lookup(q)
	found.Reason = FromLocalZone
	if elsewhereName == "" {
		return found
	}
	q.Name = elsewhereName
	ask := func(q wire.Query) wire.Response {
		if !forwards {
			return wire.Response{Code: wire.Refused, Reason: forward.NoUpstream}
		}
		return elsewhere.Answer(q)
	}
	var response wire.Response
	if len(found.Answer) == 0 {
		response = filters(q, ask)
	} else {
		// The name asked for is local, so filtering must not break where it leads.
		response = ask(q)
	}
	// A name error would also deny the local names below this one (RFC 8020).
	// With CNAMEs in the answer, it is about the name that they lead to.
	if response.Code == wire.NameError && len(response.Answer) == 0 && local.HasNamesIn(elsewhereName) {
		response.Code, response.AuthenticatedData = wire.Success, false
	}
	switch {
	case len(found.Answer) == 0:
		return response
	case response.Code == wire.Refused:
		// The CNAMEs alone are a correct answer, which the client can follow.
		found.Reason = response.Reason
		return found
	}
	// The local CNAMEs are not signed, so the AD flag cannot hold (RFC 4035, section 3.2.3).
	return wire.Response{
		Code:          response.Code,
		Reason:        response.Reason,
		Authoritative: found.Authoritative,
		Answer:        append(found.Answer, response.Answer...),
		Authority:     response.Authority,
	}
}
