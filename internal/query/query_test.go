package query_test

import (
	"net/netip"
	"testing"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

const fromUpstream = wire.Code(4095)

type answerer struct{ enabled bool }

func (a answerer) Enabled() bool { return a.enabled }

func (a answerer) Answer(wire.Query) wire.Response { return wire.Response{Code: fromUpstream} }

func TestStepsOfAQuery(t *testing.T) {
	t.Parallel()
	local := zones.NewStore()
	if _, err := local.Apply(owners.Owner{}, zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}}); err != nil {
		t.Fatal(err)
	}
	const inside, outside = "192.168.1.1", "192.0.2.1"
	for _, test := range []struct {
		client     string
		name       wire.Name
		recordType wire.Type
		alone      wire.Code
		forwarding wire.Code
	}{
		{inside, "home.example.", wire.TypeSOA, wire.Success, wire.Success},
		{inside, "absent.home.example.", wire.TypeA, wire.NameError, wire.NameError},
		{inside, "elsewhere.example.", wire.TypeA, wire.Refused, fromUpstream},
		{inside, "elsewhere.example.", wire.TypeANY, wire.Refused, fromUpstream},
		{inside, "elsewhere.example.", 64999, wire.Refused, fromUpstream},
		{inside, "home.example.", wire.TypeAXFR, wire.Refused, wire.Refused},
		{inside, "home.example.", wire.TypeIXFR, wire.Refused, wire.Refused},
		{inside, "elsewhere.example.", wire.TypeAXFR, wire.Refused, wire.Refused},
		{inside, "elsewhere.example.", wire.TypeOPT, wire.Refused, wire.Refused},
		{inside, "elsewhere.example.", 249, wire.Refused, wire.Refused},
		{outside, "home.example.", wire.TypeSOA, wire.Refused, wire.Refused},
		{outside, "elsewhere.example.", wire.TypeA, wire.Refused, wire.Refused},
	} {
		for enabled, want := range map[bool]wire.Code{false: test.alone, true: test.forwarding} {
			handler := query.Handler(settings.NewStore(), local, answerer{enabled})
			got := handler(wire.Query{Name: test.name, Type: test.recordType, Client: netip.MustParseAddr(test.client)})
			if got.Code != want || got.RecursionAvailable != (enabled && test.client == inside) {
				t.Errorf("%s asks %s type %d, forwarding %v: %+v, want code %s", test.client, test.name, test.recordType, enabled, got, want)
			}
		}
	}
}
