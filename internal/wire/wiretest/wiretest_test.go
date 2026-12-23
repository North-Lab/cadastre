package wiretest_test

import (
	"encoding/binary"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/fuzztest"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/wire/wiretest"
)

func TestOnlyWhatBelongsToTheQuestionPasses(t *testing.T) {
	t.Parallel()
	record := func(name wire.Name, recordType wire.Type, value string) wire.Record {
		data, err := wire.ParseData(recordType, value)
		if err != nil {
			t.Fatal(err)
		}
		return wire.Record{Name: name, Data: data}
	}
	address := func(name wire.Name) wire.Record { return record(name, wire.TypeA, "192.0.2.1") }
	alias := record("www.example.", wire.TypeCNAME, "a.other.")
	signature := func(covered wire.Type) wire.Record { return signatureOf(t, "www.example.", covered) }
	text := record("www.example.", wire.TypeTXT, "x")
	plain := wire.Query{Name: "www.example.", Type: wire.TypeA}
	dnssec := wire.Query{Name: "www.example.", Type: wire.TypeA, DNSSEC: true}
	all := wire.Query{Name: "www.example.", Type: wire.TypeANY}
	signatures := wire.Query{Name: "www.example.", Type: wire.TypeRRSIG}
	for name, test := range map[string]struct {
		query   wire.Query
		records []wire.Record
		belongs bool
	}{
		"the name itself":             {plain, []wire.Record{address("WWW.example.")}, true},
		"behind a CNAME, before it":   {plain, []wire.Record{address("a.other."), alias}, true},
		"a DNAME above the name":      {plain, []wire.Record{record("example.", wire.TypeDNAME, "other."), alias}, true},
		"another name":                {plain, []wire.Record{address("bank.example.")}, false},
		"another type":                {plain, []wire.Record{text}, false},
		"a DNAME at the name":         {plain, []wire.Record{record("www.example.", wire.TypeDNAME, "other.")}, false},
		"a DNAME beside the name":     {plain, []wire.Record{record("b.example.", wire.TypeDNAME, "other.")}, false},
		"a stray after one that fits": {plain, []wire.Record{address("www.example."), address("a.other.")}, false},
		"a signature without DNSSEC":  {plain, []wire.Record{address("www.example."), signature(wire.TypeA)}, false},
		"a signature with DNSSEC":     {dnssec, []wire.Record{address("www.example."), signature(wire.TypeA)}, true},
		"a signature of a CNAME":      {dnssec, []wire.Record{alias, signature(wire.TypeCNAME)}, true},
		"a signature of another type": {dnssec, []wire.Record{address("www.example."), signature(wire.TypeTXT)}, false},
		"a signature at another name": {dnssec, []wire.Record{signatureOf(t, "bank.example.", wire.TypeA)}, false},
		"signatures that are asked":   {signatures, []wire.Record{signature(wire.TypeA), signature(wire.TypeTXT)}, true},
		"ANY with several types":      {all, []wire.Record{address("www.example."), text, signature(wire.TypeTXT)}, true},
		"ANY with another name":       {all, []wire.Record{address("bank.example.")}, false},
	} {
		if err := wiretest.CheckAnswer(test.query, test.records); (err == nil) != test.belongs {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// signatureOf decodes an RRSIG, because no API makes one: a node only passes them on.
func signatureOf(t *testing.T, owner wire.Name, covered wire.Type) wire.Record {
	t.Helper()
	name := dnsmessage.MustNewName(string(owner))
	data := append(make([]byte, 18), fuzztest.RawName("example")...)
	binary.BigEndian.PutUint16(data, uint16(covered))
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{Response: true},
		Questions: []dnsmessage.Question{{Name: name, Type: dnsmessage.Type(wire.TypeRRSIG), Class: dnsmessage.ClassINET}},
		Answers: []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET},
			Body:   &dnsmessage.UnknownResource{Type: dnsmessage.Type(wire.TypeRRSIG), Data: append(data, make([]byte, 64)...)},
		}},
	}
	packed, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	response, err := wire.DecodeAnswerForTest(wire.Query{Name: owner, Type: wire.TypeRRSIG}, packed)
	if err != nil || len(response.Answer) != 1 {
		t.Fatalf("%d records: %v", len(response.Answer), err)
	}
	return response.Answer[0]
}
