package zones_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
	"github.com/North-Lab/cadastre/internal/zones"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	home := func(operation zones.Operation, id string, second bool) replicated.Change {
		return zones.Change{Operation: operation, Zone: &zones.Zone{ID: id, Name: "home.example", Overlay: second, SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"}}}
	}
	addresses := map[bool]string{false: "192.0.2.1", true: "192.0.2.2"}
	replicatedtest.Run(t, func() replicatedtest.Subject { return replicatedtest.Of(zones.NewStore(), nil) },
		replicatedtest.Owned[zones.Operation]{
			Kind: audit.Zone, Create: zones.CreateZone, Replace: zones.ReplaceZone, TakeOver: zones.TakeOverZone, Delete: zones.DeleteZone, Change: home,
		},
		replicatedtest.Owned[zones.Operation]{
			Kind: audit.RecordSet, Create: zones.CreateRecordSet, Replace: zones.ReplaceRecordSet, TakeOver: zones.TakeOverRecordSet, Delete: zones.DeleteRecordSet,
			ZoneID: "z", Needs: []replicated.Change{home(zones.CreateZone, "z", false)},
			Change: func(operation zones.Operation, id string, second bool) replicated.Change {
				return zones.Change{Operation: operation, RecordSet: &zones.RecordSet{ID: id, ZoneID: "z", Name: "www.home.example", Type: "A", TTL: 60, Values: []string{addresses[second]}}}
			},
		},
	)
}
