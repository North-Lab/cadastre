package updatekeys_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/wire"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	allowed := map[bool]string{false: "a.example", true: "b.example"}
	replicatedtest.Run(t, func() replicatedtest.Subject { return replicatedtest.Of(updatekeys.NewStore(), nil) },
		replicatedtest.Owned[updatekeys.Operation]{
			Kind: audit.UpdateKey, Create: updatekeys.CreateKey, Replace: updatekeys.ReplaceKey, TakeOver: updatekeys.TakeOverKey, Delete: updatekeys.DeleteKey,
			Change: func(operation updatekeys.Operation, id string, second bool) replicated.Change {
				return updatekeys.Change{Operation: operation, Key: &updatekeys.Key{ID: id, Name: "k", Algorithm: wire.HMACSHA256, Zones: []string{allowed[second]}, SealedSecret: "sealed"}}
			},
		},
	)
}
