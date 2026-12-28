package tokens_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
	"github.com/North-Lab/cadastre/internal/tokens"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	roles := map[bool]access.Role{false: access.ReadOnly, true: access.Admin}
	replicatedtest.Run(t, func() replicated.Store { return replicated.Untyped(tokens.NewStore()) },
		replicatedtest.Owned[tokens.Operation]{
			Kind: audit.APIToken, Create: tokens.CreateToken, Replace: tokens.ReplaceToken, TakeOver: tokens.TakeOverToken, Delete: tokens.DeleteToken,
			Change: func(operation tokens.Operation, id string, second bool) replicated.Change {
				return tokens.Change{Operation: operation, Token: &tokens.Token{ID: id, Name: "t", Role: roles[second], ExpiresAt: "2999-01-01T00:00:00Z", Hash: "hash-of-" + id}}
			},
			CreatedOnce: true,
		},
	)
}
