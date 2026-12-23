package test

import (
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/dns/dnsmessage"
)

type asker func(network string, packet []byte) reply

type comparison struct {
	comparedMessage
	ours, theirs          reply
	askNode, askReference asker
}

// difference is one that we accept between Cadastre and the reference server.
type difference struct {
	what, reason, reference string
	applies                 func(comparison) bool
	// change makes the reference server's reply the one that Cadastre must give.
	change func(comparison, *reply)
}

// yxDomain says that a DNAME leads to a name that is too long, so there is nothing more.
const yxDomain = dnsmessage.RCode(6)

var extendedError = regexp.MustCompile(`, option 15 [0-9a-f]*`)

// differences apply in this order.
var differences = []difference{
	{
		what:      "test. has no data",
		reason:    "Cadastre answers for the special names itself, and never asks an upstream for them. The name has other names below it here, so it does exist.",
		reference: "RFC 6761, section 6.2; ADR 0007",
		applies:   func(c comparison) bool { return c.name == "test." },
		change: func(_ comparison, r *reply) {
			r.code, r.aa = dnsmessage.RCodeSuccess, true
			r.authority = []string{"test. 10800 soa test. nobody.invalid. 1 3600 1200 604800 10800"}
		},
	},
	{
		what:      "no Extended DNS Errors",
		reason:    "They are optional.",
		reference: "RFC 8914, section 2",
		applies:   func(c comparison) bool { return true },
		change:    func(_ comparison, r *reply) { r.edns = extendedError.ReplaceAllString(r.edns, "") },
	},
	{
		what:      "no addresses of the name servers beside an answer that has their names",
		reason:    "Only a referral needs them. The client can ask for the others.",
		reference: "RFC 1034, section 4.3.2, step 6; RFC 9471, section 3.1",
		applies:   func(c comparison) bool { return c.recordType == dnsmessage.TypeNS && len(c.theirs.authority) == 0 },
		change:    func(_ comparison, r *reply) { r.additional = nil },
	},
	{
		what:      "ANY gets every record set of the name",
		reason:    "The reference server gives one of them. Both are allowed. ANY matches a CNAME, so nothing follows it.",
		reference: "RFC 8482, section 4.1; RFC 1034, section 4.3.2, step 3a",
		applies: func(c comparison) bool {
			return c.recordType == dnsmessage.TypeALL && c.theirs.aa && c.theirs.code != yxDomain
		},
		change: everyRecordSet,
	},
	{
		what:      "a shorter answer below a long DNAME",
		reason:    "The reference server truncates an answer that fits in the client's limit once its names are compressed.",
		reference: "RFC 2181, section 9",
		applies: func(c comparison) bool {
			return c.recordType != dnsmessage.TypeALL && strings.HasSuffix(c.name, ".dname-long.home.test.") && c.theirs.tc && !c.ours.tc
		},
		change: func(c comparison, r *reply) {
			edns := r.edns
			*r = c.askReference("tcp", c.packet)
			r.edns = edns
		},
	},
	{
		what:      "no records at all in a truncated answer",
		reason:    "The reference server leaves the CNAME in. The client has to ask again over TCP either way.",
		reference: "RFC 2181, section 9",
		applies:   func(c comparison) bool { return c.name == "alias-big.home.test." && c.theirs.tc && c.ours.tc },
		change:    func(_ comparison, r *reply) { r.answer = nil },
	},

	{
		what:      "silence when the question cannot be read",
		reason:    "The DNS library drops these. No client sends them, and it could not match a reply to its question.",
		reference: "RFC 1035, section 4.1.1, which names a code but demands no reply",
		applies: unusual("a label of an unknown kind", "a missing question", "half a question", "a name of 256 bytes",
			"a pointer to itself"),
		change: func(_ comparison, r *reply) { *r = reply{none: true} },
	},
	{
		what:      "an answer in spite of what else is in the query",
		reason:    "The question is clear, and none of the rest changes the answer.",
		reference: "RFC 1035, section 4.1.1; RFC 6891, sections 6.1.1 and 6.1.2, which say where a client puts the OPT record",
		applies: unusual("a response code", "an answer in the query", "an authority in the query", "an additional record",
			"an OPT record as an answer", "an OPT record with a name"),
		change: func(c comparison, r *reply) {
			size := uint16(0)
			if c.what == "an OPT record with a name" {
				size = 1232
			}
			*r = c.askReference("tcp", comparedQuestion("www.home.test.", dnsmessage.TypeA, size, 0))
		},
	},
	{
		what:      "FORMERR for bytes after the message",
		reason:    "The counts and the length contradict each other, so the message is not what its sender meant.",
		reference: "RFC 1035, section 4.1.1",
		applies:   unusual("bytes after the message"),
		change:    func(_ comparison, r *reply) { r.code, r.aa, r.answer = dnsmessage.RCodeFormatError, false, nil },
	},
	{
		what:      "REFUSED for a compressed question that points into the header",
		reason:    "The pointer goes back, as it must, and gives a readable name that no zone has.",
		reference: "RFC 1035, section 4.1.4",
		applies:   unusual("a compressed question"),
		change:    func(_ comparison, r *reply) { r.code, r.question = dnsmessage.RCodeRefused, "www.TypeAClassINET" },
	},
	{
		what:      "FORMERR for no question",
		reason:    "The reference server ends the connection, or takes the message for a request for a cookie. Cadastre has no cookies.",
		reference: "RFC 7873, section 5.4; RFC 9619, section 4",
		applies:   unusual("no question", "no question, with EDNS"),
		change:    func(_ comparison, r *reply) { *r = reply{id: 1, code: dnsmessage.RCodeFormatError, edns: r.edns} },
	},
	{
		what:      "an OPT record in the reply when that of the query has a mistake",
		reason:    "It says that the server knows EDNS. The reference server leaves it out.",
		reference: "RFC 6891, sections 6.1.1 and 7",
		applies:   unusual("two OPT records", "an EDNS option cut off"),
		change:    func(_ comparison, r *reply) { r.edns = "version 0, DO false, size 1232" },
	},
	{
		what:      "the question in an error reply",
		reason:    "The reference server leaves out a question that it does not use. A client can match the reply better with it.",
		reference: "RFC 5452, section 4.2",
		applies:   func(c comparison) bool { return questionLeftOut[c.what] != "" },
		change:    func(c comparison, r *reply) { r.question = questionLeftOut[c.what] },
	},
	{
		what:      "NOTIMP for NOTIFY",
		reason:    "Cadastre is no secondary server of any zone, so it does not know NOTIFY at all.",
		reference: "RFC 8906, section 3.1.4",
		applies:   unusual("opcode NOTIFY"),
		change:    func(_ comparison, r *reply) { r.code = dnsmessage.RCodeNotImplemented },
	},
	{
		what:      "REFUSED for an update without a key",
		reason:    "Cadastre knows UPDATE and the reference server does not.",
		reference: "RFC 2136, section 3.3; RFC 3007, section 3",
		applies:   unusual("opcode UPDATE"),
		change:    func(_ comparison, r *reply) { r.code = dnsmessage.RCodeRefused },
	},
	{
		what:      "NOTIMP for a DNS Stateful Operation",
		reason:    "The reference server says nothing.",
		reference: "RFC 8490, section 5.1.1",
		applies:   unusual("opcode DSO"),
		change:    func(_ comparison, r *reply) { *r = reply{id: 1, opcode: 6, code: dnsmessage.RCodeNotImplemented} },
	},
	{
		what:      "the CD flag comes back",
		reason:    "A name server copies it from the query.",
		reference: "RFC 4035, section 3.2.2 (section 3.1.6 lets an authoritative answer clear it)",
		applies:   unusual("checking disabled"),
		change:    func(_ comparison, r *reply) { r.cd = true },
	},
	{
		what:      "only class IN",
		reason:    "The other classes have no zones, and the version of the server is nobody's business.",
		reference: "RFC 1035, section 3.2.4; RFC 4892, section 2",
		applies:   unusual("class ANY", "class CH, version.bind"),
		change:    func(_ comparison, r *reply) { r.code, r.answer = dnsmessage.RCodeRefused, nil },
	},
	{
		what:      "no padding",
		reason:    "It must not be used without encryption, and there is none between a client and Cadastre.",
		reference: "RFC 7830, section 6",
		applies:   unusual("padding"),
		change:    func(_ comparison, r *reply) { r.edns, _, _ = strings.Cut(r.edns, ", option 12 ") },
	},
	{
		what:      "REFUSED for a transfer without a key",
		reason:    "It is the same for every name and over UDP, so it does not tell which zones there are.",
		reference: "RFC 5936, sections 2.2.1 and 5",
		applies:   unusual("a transfer without a key", "a transfer of no zone", "IXFR without a key or serial"),
		change:    func(_ comparison, r *reply) { r.code = dnsmessage.RCodeRefused },
	},
	{
		what:      "NOTIMP for a type that no record can have",
		reason:    "The reference server says that the name has none, which is allowed too.",
		reference: "RFC 8906, section 7; RFC 6895, section 3.1",
		applies:   unusual("type 0", "type 41", "type 128", "type 249", "type 250", "type 253", "type 254"),
		change:    func(_ comparison, r *reply) { r.code, r.aa, r.authority = dnsmessage.RCodeNotImplemented, false, nil },
	},
}

// questionLeftOut has the questions that the reference server leaves out.
var questionLeftOut = map[string]string{
	"class 0": "www.home.test.TypeA0", "class NONE": "www.home.test.TypeA254", "class HS": "www.home.test.TypeAClassHESIOD",
	"opcode 15": "www.home.test.TypeAClassINET", "opcode IQUERY": "www.home.test.TypeAClassINET", "opcode STATUS": "www.home.test.TypeAClassINET",
	"opcode NOTIFY": "home.test.TypeSOAClassINET", "opcode UPDATE": "home.test.TypeSOAClassINET", "two OPT records": "www.home.test.TypeAClassINET",
}

func unusual(what ...string) func(comparison) bool {
	return func(c comparison) bool { return c.name == "" && slices.Contains(what, c.what) }
}

// everyRecordSet puts together what the reference server answers for each type.
func everyRecordSet(c comparison, r *reply) {
	var all []string
	for _, recordType := range comparedTypes {
		// The DS set of a zone is in the zone above it.
		if recordType == dnsmessage.TypeALL || recordType == typeDS {
			continue
		}
		for _, record := range c.askReference("tcp", comparedQuestion(c.name, recordType, 0, 0)).answer {
			ofName := strings.HasPrefix(record, strings.ToLower(c.name)+" ") || strings.Contains(record, "unknownresource{type: 39,")
			if ofName && !slices.Contains(all, record) {
				all = append(all, record)
			}
		}
	}
	if len(all) == 0 {
		return
	}
	slices.Sort(all)
	r.code, r.tc, r.answer, r.authority, r.additional = dnsmessage.RCodeSuccess, false, all, nil, nil
	if c.ours.tc && c.askNode("tcp", c.packet).size > c.limit {
		r.tc, r.answer = true, nil
	}
}
