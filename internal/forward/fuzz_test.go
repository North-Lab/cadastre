package forward

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/fuzztest"
	"github.com/North-Lab/cadastre/internal/wire"
)

// saying is an upstream that answers everything with one message.
type saying []byte

func (s saying) Exchange(_ context.Context, q wire.Query) (wire.Response, error) {
	response, err := wire.DecodeAnswer(q, s)
	if err != nil {
		// Any other error would take it out of use, and start a check.
		return response, fmt.Errorf("%w: %w", wire.ErrUnusable, err)
	}
	return response, nil
}

// exampleAnswers are messages like those of other tests.
func exampleAnswers() (messages [][]byte) {
	const asked = "www.example."
	name := dnsmessage.MustNewName
	header := func(owner string) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: name(owner), Class: dnsmessage.ClassINET, TTL: 3600}
	}
	address := func(owner string) dnsmessage.Resource { return addressOf(name(owner)) }
	alias := func(owner, target string) dnsmessage.Resource {
		return dnsmessage.Resource{Header: header(owner), Body: &dnsmessage.CNAMEResource{CNAME: name(target)}}
	}
	server := func(zone string) dnsmessage.Resource {
		return dnsmessage.Resource{Header: header(zone), Body: &dnsmessage.NSResource{NS: name("ns." + zone)}}
	}
	other := func(owner string, recordType dnsmessage.Type, data []byte) dnsmessage.Resource {
		return dnsmessage.Resource{Header: header(owner), Body: &dnsmessage.UnknownResource{Type: recordType, Data: data}}
	}
	signature := func(owner string, covered byte) dnsmessage.Resource {
		data := append(make([]byte, 18), fuzztest.RawName("example")...)
		data[1] = covered
		return other(owner, 46, append(data, make([]byte, 64)...))
	}
	add := func(recordType dnsmessage.Type, code dnsmessage.RCode, answers, authorities []dnsmessage.Resource) {
		m := dnsmessage.Message{
			Header:    dnsmessage.Header{Response: true, RecursionAvailable: true, RCode: code, AuthenticData: true},
			Questions: []dnsmessage.Question{{Name: name(asked), Type: recordType, Class: dnsmessage.ClassINET}},
			Answers:   answers, Authorities: authorities,
			Additionals: []dnsmessage.Resource{address("ns.example.")},
		}
		packed, err := m.Pack()
		if err != nil {
			panic(err)
		}
		messages = append(messages, packed)
	}
	type records = []dnsmessage.Resource
	const typeA, typeNSEC, typeDNAME, nsec, a = dnsmessage.TypeA, 47, 39, 47, 1
	soa := soaOf("example.", 300)
	proof := other("a.example.", typeNSEC, fuzztest.RecordData()["NSEC"].Data)
	add(typeA, 0, records{address(asked), signature(asked, a), address("bank.example.")}, records{server("example.")})
	add(typeA, 0, records{address("b.example."), alias("a.example.", "b.example."), alias("WWW.example.", "a.example.")}, nil)
	add(typeA, 0, records{alias(asked, "a.example."), alias("a.example.", asked)}, records{soa})
	add(typeA, 0, records{alias(asked, "a.other."), other("example.", typeDNAME, fuzztest.RawName("other"))}, nil)
	add(typeA, 0, nil, records{server("example.")})
	add(typeA, 0, nil, nil)
	add(typeA, 0, nil, records{soa})
	add(typeA, dnsmessage.RCodeNameError, nil, records{soaOf("other.", 300), soa, proof, signature("a.example.", nsec), signature("example.", 6)})
	add(typeA, dnsmessage.RCodeNameError, records{alias(asked, "a.example.")}, records{soa})
	add(typeA, dnsmessage.RCodeServerFailure, nil, nil)
	add(dnsmessage.TypeALL, 0, records{address(asked), soaOf(asked, 60)}, nil)
	for _, data := range fuzztest.RecordData() {
		add(dnsmessage.Type(data.Type), 0, records{other(asked, dnsmessage.Type(data.Type), data.Data), other(asked, dnsmessage.Type(data.Type), data.Data)}, nil)
	}
	for _, data := range [][]byte{make([]byte, 5000), slices.Repeat([]byte{2, 1, 2}, 2000)} {
		add(dnsmessage.TypeTXT, 0, records{other(asked, dnsmessage.TypeTXT, data)}, nil)
	}
	return messages
}

func FuzzAnswerFromUpstream(f *testing.F) {
	for _, m := range exampleAnswers() {
		f.Add(m, false)
		f.Add(m, true)
	}
	server := wire.Server{Protocol: wire.Plain}
	settings := testSettings{defaults: func() []wire.Server { return []wire.Server{server} }}
	errs := fuzztest.NewErrors()
	f.Fuzz(func(t *testing.T, message []byte, dnssec bool) {
		fuzztest.EndIfHung(t)
		// The question is the one that the message answers, or nothing would be read.
		var p dnsmessage.Parser
		if _, err := p.Start(message); err != nil {
			return
		}
		asked, err := p.Question()
		if err != nil {
			return
		}
		message = slices.Clone(message)
		binary.BigEndian.PutUint16(message[2:], binary.BigEndian.Uint16(message[2:])|1<<15)
		q := wire.Query{Name: wire.Name(asked.Name.String()), Type: wire.Type(asked.Type), DNSSEC: dnssec, RecursionDesired: true}

		answerer := New(t.Context(), settings, errs.Log())
		answerer.upstreams.known[server] = &upstream{server: server, client: saying(message)}
		response := answerer.Answer(q)
		errs.Check(t)
		checkBelongs(t, q, response)
		if again := answerer.Answer(q); again.Code != response.Code {
			t.Errorf("the answer is %s at first, and then %s", response.Code, again.Code)
		}
		if len(answerer.cache.entries) > 1 {
			t.Errorf("one answer made %d entries", len(answerer.cache.entries))
		}
		for k, element := range answerer.cache.entries {
			e := element.Value.(*entry)
			if k.name != q.Name.Key() || k.recordType != q.Type && k.recordType != anyType {
				t.Errorf("the answer about %s %s is kept for %s", q.Name, q.Type, k)
			}
			checkBelongs(t, q, e.response)
			checkSize(t, e)
		}
	})
}

// checkBelongs finds records that nobody asked for. Unlike the code, it does not
// choose one chain, but takes every name that CNAMEs can lead to.
func checkBelongs(t *testing.T, q wire.Query, response wire.Response) {
	t.Helper()
	reached := []wire.Name{q.Name.Key()}
	for i := 0; i < len(reached); i++ {
		for _, r := range response.Answer {
			if target := r.Data.Target().Key(); r.Data.Type() == wire.TypeCNAME && r.Name.Key() == reached[i] && !slices.Contains(reached, target) {
				reached = append(reached, target)
			}
		}
	}
	isAbove := func(domain wire.Name) bool {
		return slices.ContainsFunc(reached, func(name wire.Name) bool { _, ok := name.LabelsBelow(domain); return ok })
	}
	for _, r := range response.Answer {
		owner, recordType := r.Name.Key(), r.Data.Type()
		if covered, _, signed := r.Data.Signature(); signed && q.Type != wire.TypeRRSIG && q.Type != wire.TypeANY {
			if !q.DNSSEC {
				t.Errorf("there is a signature of %s, and nobody asked for one", owner)
			}
			recordType = covered
		}
		switch {
		case recordType == wire.TypeDNAME && isAbove(owner):
		case !slices.Contains(reached, owner):
			t.Errorf("%s %s has an answer about %s", q.Name, q.Type, owner)
		case recordType != q.Type && recordType != wire.TypeCNAME && q.Type != wire.TypeANY:
			t.Errorf("%s %s has an answer of type %s", q.Name, q.Type, recordType)
		}
	}
	hasSignature := func(owner wire.Name, recordType wire.Type) bool {
		return slices.ContainsFunc(response.Authority, func(r wire.Record) bool {
			covered, signer, signed := r.Data.Signature()
			_, isIn := owner.LabelsBelow(signer.Key())
			return signed && covered == recordType && r.Name.Key() == owner && isIn && isAbove(signer.Key())
		})
	}
	for _, r := range response.Authority {
		covered, signer, signed := r.Data.Signature()
		switch recordType := r.Data.Type(); {
		case recordType == wire.TypeSOA && isAbove(r.Name.Key()):
		case q.DNSSEC && (recordType == wire.TypeNSEC || recordType == wire.TypeNSEC3) && hasSignature(r.Name.Key(), recordType):
		case q.DNSSEC && signed && covered == wire.TypeSOA && isAbove(r.Name.Key()):
		case q.DNSSEC && signed && (covered == wire.TypeNSEC || covered == wire.TypeNSEC3) && isAbove(signer.Key()):
		default:
			t.Errorf("%s %s has %s %s in the authority section", q.Name, q.Type, r.Name, recordType)
		}
	}
	if len(response.Additional) > 0 {
		t.Errorf("%s %s has additional records", q.Name, q.Type)
	}
}

// checkSize compares what the cache counts with what the entry really takes. Only a test of
// package wire, which measures the heap, sees room that the library leaves behind a text.
func checkSize(t *testing.T, e *entry) {
	t.Helper()
	// A slot of the map with its key, and an element of the list.
	const around = 200
	held := around + fuzztest.Held(e)
	if e.size < held*4/5 || e.size > held*4 {
		t.Errorf("an entry counts as %d bytes, and takes %d: %+v", e.size, held, e.response)
	}
}
