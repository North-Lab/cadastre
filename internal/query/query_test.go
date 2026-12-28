package query_test

import (
	"net/netip"
	"testing"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/forward"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

const fromUpstream = wire.Code(4095)

type answerer struct{ enabled bool }

func (a answerer) Enabled() bool { return a.enabled }

func (a answerer) Answer(wire.Query) wire.Response {
	if !a.enabled {
		return wire.Response{Code: wire.Refused, Reason: forward.NoUpstream}
	}
	return wire.Response{Code: fromUpstream, Reason: forward.FromUpstream}
}

func TestStepsOfAQuery(t *testing.T) {
	t.Parallel()
	local := zones.NewStore()
	for _, zone := range []zones.Zone{{ID: "z", Name: "home.example"}, {ID: "o", Name: "over.example", Overlay: true}} {
		zone.SOA = zones.SOA{PrimaryServer: zone.Name, Mailbox: "nobody.invalid"}
		if _, err := local.Apply(replicated.By(owners.Owner{}), zones.Change{Operation: zones.CreateZone, Zone: &zone}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := local.Apply(replicated.By(owners.Owner{}), zones.Change{Operation: zones.CreateRecordSet, RecordSet: &zones.RecordSet{
		ID: "alias", ZoneID: "z", Name: "alias.home.example", Type: "CNAME", Values: []string{"elsewhere.example."},
	}}); err != nil {
		t.Fatal(err)
	}
	const inside, outside = "192.168.1.1", "192.0.2.1"
	type answered struct {
		code   wire.Code
		reason wire.Reason
	}
	var (
		found       = answered{wire.Success, query.FromLocalZone}
		absent      = answered{wire.NameError, query.FromLocalZone}
		forwarded   = answered{fromUpstream, forward.FromUpstream}
		noUpstream  = answered{wire.Refused, forward.NoUpstream}
		leadsAway   = answered{wire.Success, forward.NoUpstream}
		unsupported = answered{wire.Refused, wire.Unsupported}
		unknown     = answered{wire.NotImplemented, wire.Unsupported}
		denied      = answered{wire.Refused, query.ClientRefused}
		selfChecked = answered{code: wire.NameError}
	)
	for _, test := range []struct {
		client     string
		name       wire.Name
		recordType wire.Type
		alone      answered
		forwarding answered
	}{
		{inside, "home.example.", wire.TypeSOA, found, found},
		{inside, "absent.home.example.", wire.TypeA, absent, absent},
		{inside, "alias.home.example.", wire.TypeA, leadsAway, forwarded},
		{inside, "over.example.", wire.TypeSOA, found, found},
		{inside, "absent.over.example.", wire.TypeA, noUpstream, forwarded},
		{inside, "over.example.", wire.TypeAXFR, unsupported, unsupported},
		{outside, "absent.over.example.", wire.TypeA, denied, denied},
		{inside, "elsewhere.example.", wire.TypeA, noUpstream, forwarded},
		{inside, "elsewhere.example.", wire.TypeANY, noUpstream, forwarded},
		{inside, "elsewhere.example.", 64999, noUpstream, forwarded},
		{inside, "home.example.", wire.TypeAXFR, unsupported, unsupported},
		{inside, "home.example.", wire.TypeIXFR, unsupported, unsupported},
		{inside, "elsewhere.example.", wire.TypeAXFR, unsupported, unsupported},
		{inside, "elsewhere.example.", wire.TypeOPT, unknown, unknown},
		{inside, "home.example.", 0, unknown, unknown},
		{inside, "elsewhere.example.", 249, unknown, unknown},
		{outside, "elsewhere.example.", 249, denied, denied},
		{outside, "home.example.", wire.TypeSOA, denied, denied},
		{outside, "elsewhere.example.", wire.TypeA, denied, denied},
		{inside, query.SelfCheck, wire.TypeA, selfChecked, selfChecked},
	} {
		for enabled, want := range map[bool]answered{false: test.alone, true: test.forwarding} {
			handler := query.Handler(settings.NewStore(), local, filtering.NewStore(networks.NewStore(nil)), nil, answerer{enabled})
			got := handler(wire.Query{Name: test.name, Type: test.recordType, Client: netip.MustParseAddr(test.client)})
			if got.Code != want.code || got.Reason != want.reason || got.RecursionAvailable != (enabled && test.client == inside) {
				t.Errorf("%s asks %s type %d, forwarding %v: %+v, want code %s and reason %s", test.client, test.name, test.recordType, enabled, got, want.code, want.reason)
			}
		}
	}
}
