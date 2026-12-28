package wire_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/North-Lab/cadastre/internal/fuzztest"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

const valueZone, valueName = "home.example.", "value.home.example."

// FuzzRecordValue takes a value from the JSON of a request, through the log and a
// snapshot, to a client.
func FuzzRecordValue(f *testing.F) {
	for _, e := range wire.ValuesOfTests() {
		f.Add(uint16(e.Type), e.Text)
	}
	types := wire.StoredTypes()
	errs := fuzztest.NewErrors()
	f.Fuzz(func(t *testing.T, number uint16, value string) {
		fuzztest.EndIfHung(t)
		recordType := wire.Type(number)
		if !recordType.IsStored() {
			recordType = types[int(number)%len(types)]
		}
		name := valueName
		if recordType == wire.TypeNS {
			name = valueZone // Below it, an NS record set is a referral.
		}
		change := throughJSON(t, zones.Change{Operation: zones.CreateRecordSet, RecordSet: &zones.RecordSet{
			ID: "v", ZoneID: "z", Name: name, Type: recordType.String(), TTL: 60, Values: []string{value},
		}})
		value = change.RecordSet.Values[0]
		if err := change.Check(); err != nil {
			var refusal *problem.Problem
			if !errors.As(err, &refusal) || refusal.Field == "" || refusal.Reason == "" {
				t.Errorf("%s %q is refused without a reason: %v", recordType, value, err)
			}
			return
		}
		want, err := wire.ParseData(recordType, value)
		if err != nil {
			t.Fatal(err)
		}

		store := zones.NewStore()
		for _, c := range []zones.Change{
			{Operation: zones.CreateZone, Zone: &zones.Zone{ID: "z", Name: valueZone, SOA: zones.SOA{PrimaryServer: ".", Mailbox: "."}}},
			throughJSON(t, change),
		} {
			if _, err := store.Apply(replicated.By(owners.Owner{}), c); err != nil {
				t.Fatalf("%s %q passes the check, but not the change: %v", recordType, value, err)
			}
		}
		restarted := zones.NewStore()
		replace, err := restarted.PrepareRestore(throughJSON(t, store.Snapshot()), nil)
		if err != nil {
			t.Fatalf("%s %q does not load again: %v", recordType, value, err)
		}
		replace()

		q := wire.Query{Name: wire.Name(name), Type: recordType}
		var answers [2][]byte
		for i, s := range []*zones.Store{store, restarted} {
			handler := func(q wire.Query) wire.Response {
				response, _ := s.Lookup(q)
				return response
			}
			got, _ := overTCP(t, wire.Handlers{Query: handler}, errs.Log(), frame(wire.PackQuery(q)))
			errs.Check(t)
			if len(got) != 1 {
				t.Fatalf("%s %q is not served", recordType, value)
			}
			answers[i] = got[0]
			response, err := wire.DecodeAnswerForTest(q, got[0])
			if err != nil {
				t.Fatalf("%s %q is served as %x, which cannot be decoded: %v", recordType, value, got[0], err)
			}
			if !slices.ContainsFunc(response.Answer, func(r wire.Record) bool { return r.Data.Type() == recordType && r.Data.Equal(want) }) {
				t.Errorf("%s %q is served as another value: %x", recordType, value, got[0])
			}
		}
		if !bytes.Equal(answers[0], answers[1]) {
			t.Errorf("%s %q is served as\n%x, and after a restart as\n%x", recordType, value, answers[0], answers[1])
		}
	})
}

func throughJSON[T any](t *testing.T, value T) (read T) {
	t.Helper()
	text, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal(text, &read)
	}
	if err != nil {
		t.Fatal(err)
	}
	return read
}
