package query

import (
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/wire"
)

// blockedTTL is short, so that a new allow entry works almost at once.
const blockedTTL = 10

var (
	zeroIPv4 = must(wire.ParseData(wire.TypeA, "0.0.0.0"))
	zeroIPv6 = must(wire.ParseData(wire.TypeAAAA, "::"))
	nobody   = must(wire.ParseMailbox("nobody.invalid."))
)

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

// filtered asks elsewhere, unless the rules block the name or what the CNAMEs in
// the answer lead to. An allow entry for the name asked for covers what it leads to.
// One for a target covers only that target, or allowing a shared name would allow
// everything that any name reaches through it.
func filtered(q wire.Query, rules *filtering.Rules, downloads filtering.Downloads, elsewhere wire.Handler) wire.Response {
	switch rules.Judge(q.Name, downloads) {
	case filtering.Blocked:
		return blocked(q, rules)
	case filtering.Allowed:
		return elsewhere(q)
	}
	response := elsewhere(q)
	targets := map[wire.Name]wire.Name{}
	for _, r := range response.Answer {
		if r.Data.Type() == wire.TypeCNAME {
			targets[r.Name.Key()] = r.Data.Target().Key()
		}
	}
	name := q.Name.Key()
	// Each step uses up a CNAME, so that a loop ends.
	for range len(targets) {
		target, ok := targets[name]
		if !ok {
			break
		}
		if rules.Judge(target, downloads) == filtering.Blocked {
			return blocked(q, rules)
		}
		name = target
	}
	return response
}

func blocked(q wire.Query, rules *filtering.Rules) wire.Response {
	response := wire.Response{Reason: wire.Blocked}
	switch {
	case rules.Answer == filtering.NXDOMAIN:
		// A name error would also deny the allowed names below this one (RFC 8020).
		if !rules.AllowsBelow(q.Name) {
			response.Code = wire.NameError
		}
	case q.Type == wire.TypeA:
		response.Answer = []wire.Record{{Name: q.Name, TTL: blockedTTL, Data: zeroIPv4}}
	case q.Type == wire.TypeAAAA:
		response.Answer = []wire.Record{{Name: q.Name, TTL: blockedTTL, Data: zeroIPv6}}
	}
	if len(response.Answer) == 0 {
		// Without an SOA, clients would not remember the answer and ask again and again (RFC 2308).
		soa := wire.SOA{PrimaryServer: q.Name, Mailbox: nobody, Serial: 1, Refresh: 3600, Retry: 1200, Expire: 604800, NegativeTTL: blockedTTL}
		response.Authority = []wire.Record{{Name: q.Name, TTL: blockedTTL, Data: soa.Data()}}
	}
	return response
}
