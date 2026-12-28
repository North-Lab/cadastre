package networks_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	ranges := map[bool]string{false: "192.0.2.0/24", true: "198.51.100.0/24"}
	replicatedtest.Run(t, func() replicatedtest.Subject { return replicatedtest.Of(networks.NewStore(nil), nil) },
		replicatedtest.Owned[networks.Operation]{
			Kind: audit.Network, Create: networks.CreateNetwork, Replace: networks.ReplaceNetwork, TakeOver: networks.TakeOverNetwork, Delete: networks.DeleteNetwork,
			Change: func(operation networks.Operation, id string, second bool) replicated.Change {
				return networks.Change{Operation: operation, Network: &networks.Network{ID: id, Name: "n", AddressRange: ranges[second]}}
			},
		},
		replicatedtest.Owned[networks.Operation]{
			Kind: audit.ClientGroup, Create: networks.CreateClientGroup, Replace: networks.ReplaceClientGroup, TakeOver: networks.TakeOverClientGroup, Delete: networks.DeleteClientGroup,
			Change: func(operation networks.Operation, id string, second bool) replicated.Change {
				return networks.Change{Operation: operation, ClientGroup: &networks.ClientGroup{ID: id, Name: "g", AddressRanges: []string{ranges[second]}}}
			},
		},
	)
}
