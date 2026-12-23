// Package query decides how a query is answered: the ordered steps of ADR 0007.
// The last two, special names and upstreams, are in package forward, because one
// lookup of the forwarding rule has to decide both.
package query

import (
	"crypto/rand"
	"net/netip"
	"strings"

	"github.com/North-Lab/cadastre/internal/filtering"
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
	// Answer refuses a question that needs an upstream if there is none.
	Answer(q wire.Query) wire.Response
}

// SelfCheck is a name with which a node asks itself whether its DNS works. It takes the
// same way as any other, but no upstream is asked. Nobody can own a name below
// invalid (RFC 6761), but a forwarding rule could still send this one away. No client
// can know it, because these questions are in no metric and in no query log.
var SelfCheck = wire.Name(strings.ToLower(rand.Text()) + ".self-check.cadastre.invalid.")

type withSelfCheck struct{ Answerer }

func (a withSelfCheck) Answer(q wire.Query) wire.Response {
	if q.Name == SelfCheck {
		return wire.Response{Code: wire.NameError}
	}
	return a.Answerer.Answer(q)
}

// Handler answers allowed clients from the local zones first, and then from
// elsewhere, which knows the special names and asks upstreams for the others, if
// the filter does not block the name. A local CNAME can lead from one to the other.
func Handler(access Access, local zones.Reader, filter Filter, downloads filtering.Downloads, elsewhere Answerer) wire.Handler {
	elsewhere = withSelfCheck{elsewhere}
	return func(q wire.Query) wire.Response {
		if !access.Allows(q.Client) {
			return wire.Response{Code: wire.Refused, Reason: ClientRefused}
		}
		filters := func(q wire.Query, ask wire.Handler) wire.Response {
			return filtered(q, filter.RulesFor(q.Client), downloads, ask)
		}
		response := wire.Response{Reason: wire.Unsupported}
		switch {
		case q.Type.IsForOneAnswer():
			response = resolve(q, local, filters, elsewhere)
		case q.Type == wire.TypeAXFR || q.Type == wire.TypeIXFR:
			response.Code = wire.Refused
		default:
			// RFC 8906, section 7. REFUSED would say that we know the type.
			response.Code = wire.NotImplemented
		}
		response.RecursionAvailable = elsewhere.Enabled()
		return response
	}
}

// Unfiltered answers the node's own questions as if a client asked them for which
// nothing is filtered, or a blocklist could stop its own updates.
func Unfiltered(local zones.Reader, elsewhere Answerer) wire.Handler {
	return func(q wire.Query) wire.Response {
		return resolve(q, local, func(q wire.Query, ask wire.Handler) wire.Response { return ask(q) }, elsewhere)
	}
}

func resolve(q wire.Query, local zones.Reader, filters func(q wire.Query, ask wire.Handler) wire.Response, elsewhere Answerer) wire.Response {
	found, elsewhereName := local.Lookup(q)
	found.Reason = FromLocalZone
	if elsewhereName == "" {
		return found
	}
	q.Name = elsewhereName
	var response wire.Response
	if len(found.Answer) == 0 {
		response = filters(q, elsewhere.Answer)
	} else {
		// The name asked for is local, so filtering must not break where it leads.
		response = elsewhere.Answer(q)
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
