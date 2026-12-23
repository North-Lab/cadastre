package forward

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/fuzztest"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/wire/wiretest"
)

// saying is an upstream that answers everything with one message.
type saying []byte

func (s saying) Exchange(_ context.Context, q wire.Query) (wire.Response, error) {
	response, err := wire.DecodeAnswerForTest(q, s)
	if err != nil {
		// Any other error would take it out of use, and start a check.
		return response, fmt.Errorf("%w: %w", wire.ErrUnusable, err)
	}
	return response, nil
}

// exampleAnswers are messages like those of other tests.
func exampleAnswers() (messages [][]byte) {
	const asked, typeHTTPS = "www.example.", 65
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
	other := func(owner string, recordType wire.Type, data []byte) dnsmessage.Resource {
		return dnsmessage.Resource{Header: header(owner), Body: &dnsmessage.UnknownResource{Type: dnsmessage.Type(recordType), Data: data}}
	}
	signature := func(owner string, covered wire.Type) dnsmessage.Resource {
		data := append(make([]byte, 18), fuzztest.RawName("example")...)
		binary.BigEndian.PutUint16(data, uint16(covered))
		return other(owner, wire.TypeRRSIG, append(data, make([]byte, 64)...))
	}
	add := func(recordType wire.Type, code dnsmessage.RCode, answers, authorities []dnsmessage.Resource) {
		m := dnsmessage.Message{
			Header:    dnsmessage.Header{Response: true, RecursionAvailable: true, RCode: code, AuthenticData: true},
			Questions: []dnsmessage.Question{{Name: name(asked), Type: dnsmessage.Type(recordType), Class: dnsmessage.ClassINET}},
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
	soa := soaOf("example.", 300)
	proof := other("a.example.", wire.TypeNSEC, fuzztest.RecordData()["NSEC"].Data)
	add(wire.TypeA, 0, records{address(asked), signature(asked, wire.TypeA), address("bank.example.")}, records{server("example.")})
	add(wire.TypeA, 0, records{address("b.example."), alias("a.example.", "b.example."), alias("WWW.example.", "a.example.")}, nil)
	add(wire.TypeA, 0, records{alias(asked, "a.example."), alias("a.example.", asked)}, records{soa})
	add(wire.TypeA, 0, records{alias(asked, "a.other."), other("example.", wire.TypeDNAME, fuzztest.RawName("other"))}, nil)
	add(wire.TypeA, 0, nil, records{server("example.")})
	add(wire.TypeA, 0, nil, nil)
	add(wire.TypeA, 0, nil, records{soa})
	add(wire.TypeA, dnsmessage.RCodeNameError, nil, records{soaOf("other.", 300), soa, proof, signature("a.example.", wire.TypeNSEC), signature("example.", wire.TypeSOA)})
	add(wire.TypeA, dnsmessage.RCodeNameError, records{alias(asked, "a.example.")}, records{soa})
	add(wire.TypeA, dnsmessage.RCodeServerFailure, nil, nil)
	add(wire.TypeANY, 0, records{address(asked), soaOf(asked, 60)}, nil)
	for _, data := range fuzztest.RecordData() {
		add(wire.Type(data.Type), 0, records{other(asked, wire.Type(data.Type), data.Data), other(asked, wire.Type(data.Type), data.Data)}, nil)
	}
	for _, data := range [][]byte{make([]byte, 5000), slices.Repeat([]byte{2, 1, 2}, 2000)} {
		add(wire.TypeTXT, 0, records{other(asked, wire.TypeTXT, data)}, nil)
	}
	parameters := []byte{0, 1, 0}
	for key := range uint16(1000) {
		parameters = append(binary.BigEndian.AppendUint16(parameters, 1000+key), 0, 0)
	}
	add(typeHTTPS, 0, records{other(asked, typeHTTPS, parameters)}, nil)
	add(wire.TypeCAA, 0, records{other(asked, wire.TypeCAA, append([]byte("\x00\x05issue"), bytes.Repeat([]byte{1}, 3000)...))}, nil)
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

		answerer := New(t.Context(), settings, events.NewStream(), errs.Log())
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

// checkBelongs finds records that nobody asked for.
func checkBelongs(t *testing.T, q wire.Query, response wire.Response) {
	t.Helper()
	if err := wiretest.CheckAnswer(q, response.Answer); err != nil {
		t.Error(err)
	}
	reached := wiretest.Reachable(q.Name, response.Answer)
	isAbove := func(domain wire.Name) bool {
		return slices.ContainsFunc(reached, func(name wire.Name) bool { _, ok := name.LabelsBelow(domain); return ok })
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
	if e.size < held*4/5 || e.size > held*5/2 {
		t.Errorf("an entry counts as %d bytes, and takes %d: %+v", e.size, held, e.response)
	}
}
