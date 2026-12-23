package query

import (
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/wire"
)

// blockedTTL is short, so that a new allow entry works almost at once.
const blockedTTL = 10

var (
	zeroIPv4  = mustParse(wire.TypeA, "0.0.0.0")
	zeroIPv6  = mustParse(wire.TypeAAAA, "::")
	nobody, _ = wire.ParseMailbox("nobody.invalid.")
)

func mustParse(t wire.Type, text string) wire.Data {
	data, err := wire.ParseData(t, text)
	if err != nil {
		panic(err)
	}
	return data
}

// filtered asks elsewhere, unless the rules block the name or what the CNAMEs in
// the answer lead to. The first name with an entry decides, so that a name is
// answered like the one that its CNAME leads to.
func filtered(q wire.Query, rules *filtering.Rules, elsewhere func(wire.Query) wire.Response) wire.Response {
	switch rules.Judge(q.Name) {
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
		switch rules.Judge(target) {
		case filtering.Blocked:
			return blocked(q, rules)
		case filtering.Allowed:
			return response
		}
		name = target
	}
	return response
}

func blocked(q wire.Query, rules *filtering.Rules) wire.Response {
	var response wire.Response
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
