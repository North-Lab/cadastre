package virtualips_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
	"github.com/North-Lab/cadastre/internal/virtualips"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	addresses := map[bool]string{false: "192.0.2.53", true: "192.0.2.54"}
	replicatedtest.Run(t, func() replicatedtest.Subject { return replicatedtest.Of(virtualips.NewStore(), nil) },
		replicatedtest.Owned[virtualips.Operation]{
			Kind: audit.VirtualIP, Create: virtualips.Create, Replace: virtualips.Replace, TakeOver: virtualips.TakeOver, Delete: virtualips.Delete,
			Change: func(operation virtualips.Operation, id string, second bool) replicated.Change {
				return virtualips.Change{Operation: operation, VirtualIP: &virtualips.VirtualIP{ID: id, Name: "v", Address: addresses[second], RouterID: 1, TakeBackAfter: 1}}
			},
		},
	)
}
