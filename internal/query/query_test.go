package query_test

import (
	"net/netip"
	"testing"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/forward"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

const fromUpstream = wire.Code(4095)

type answerer struct{ enabled bool }

func (a answerer) Enabled() bool { return a.enabled }

func (a answerer) Answer(wire.Query) wire.Response {
	return wire.Response{Code: fromUpstream, Reason: forward.FromUpstream}
}

func TestStepsOfAQuery(t *testing.T) {
	t.Parallel()
	local := zones.NewStore()
	for _, zone := range []zones.Zone{{ID: "z", Name: "home.example"}, {ID: "o", Name: "over.example", Overlay: true}} {
		zone.SOA = zones.SOA{PrimaryServer: zone.Name, Mailbox: "nobody.invalid"}
		if _, err := local.Apply(owners.Owner{}, zones.Change{Operation: zones.CreateZone, Zone: &zone}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := local.Apply(owners.Owner{}, zones.Change{Operation: zones.CreateRecordSet, RecordSet: &zones.RecordSet{
		ID: "alias", ZoneID: "z", Name: "alias.home.example", Type: "CNAME", Values: []string{"elsewhere.example."},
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
		{inside, "alias.home.example.", wire.TypeA, wire.Success, fromUpstream},
		{inside, "over.example.", wire.TypeSOA, wire.Success, wire.Success},
		{inside, "absent.over.example.", wire.TypeA, wire.Refused, fromUpstream},
		{inside, "over.example.", wire.TypeAXFR, wire.Refused, wire.Refused},
		{outside, "absent.over.example.", wire.TypeA, wire.Refused, wire.Refused},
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
			reason := query.FromLocalZone
			switch {
			case test.client == outside:
				reason = query.ClientRefused
			case !test.recordType.IsForOneAnswer():
				reason = wire.Unsupported
			case test.forwarding == fromUpstream && enabled:
				reason = forward.FromUpstream
			case test.forwarding == fromUpstream:
				reason = forward.NoUpstream
			}
			handler := query.Handler(settings.NewStore(), local, filtering.NewStore(networks.NewStore()), nil, answerer{enabled})
			got := handler(wire.Query{Name: test.name, Type: test.recordType, Client: netip.MustParseAddr(test.client)})
			if got.Code != want || got.Reason != reason || got.RecursionAvailable != (enabled && test.client == inside) {
				t.Errorf("%s asks %s type %d, forwarding %v: %+v, want code %s and reason %s", test.client, test.name, test.recordType, enabled, got, want, reason)
			}
		}
	}
}
