package wiretest_test

import (
	"testing"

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
	for name, test := range map[string]struct {
		records []wire.Record
		belongs bool
	}{
		"the name itself":             {[]wire.Record{address("WWW.example.")}, true},
		"behind a CNAME, before it":   {[]wire.Record{address("a.other."), alias}, true},
		"a DNAME above the name":      {[]wire.Record{record("example.", wire.TypeDNAME, "other."), alias}, true},
		"another name":                {[]wire.Record{address("bank.example.")}, false},
		"another type":                {[]wire.Record{record("www.example.", wire.TypeTXT, "x")}, false},
		"a DNAME at the name":         {[]wire.Record{record("www.example.", wire.TypeDNAME, "other.")}, false},
		"a DNAME beside the name":     {[]wire.Record{record("b.example.", wire.TypeDNAME, "other.")}, false},
		"a stray after one that fits": {[]wire.Record{address("www.example."), address("a.other.")}, false},
	} {
		err := wiretest.CheckAnswer(wire.Query{Name: "www.example.", Type: wire.TypeA}, test.records)
		if (err == nil) != test.belongs {
			t.Errorf("%s: %v", name, err)
		}
	}
}
