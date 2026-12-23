package query_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func TestOnlyLocalZonesAreAnswered(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	if _, err := store.Apply(owners.Owner{}, zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}}); err != nil {
		t.Fatal(err)
	}
	handler := query.Handler(store)
	for _, test := range []struct {
		name       wire.Name
		recordType wire.Type
		code       wire.Code
	}{
		{"home.example.", wire.TypeSOA, wire.Success},
		{"absent.home.example.", wire.TypeA, wire.NameError},
		{"home.example.", wire.TypeAXFR, wire.Refused},
		{"home.example.", wire.TypeIXFR, wire.Refused},
		{"elsewhere.example.", wire.TypeA, wire.Refused},
	} {
		if got := handler(wire.Query{Name: test.name, Type: test.recordType}); got.Code != test.code {
			t.Errorf("%s type %d: code %d, want %d", test.name, test.recordType, got.Code, test.code)
		}
	}
}
