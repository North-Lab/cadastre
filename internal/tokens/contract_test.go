package tokens_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
	"github.com/North-Lab/cadastre/internal/tokens"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	roles := map[bool]access.Role{false: access.ReadOnly, true: access.Admin}
	token := func(operation tokens.Operation, id, name string, role access.Role) replicated.Change {
		return tokens.Change{Operation: operation, Token: &tokens.Token{ID: id, Name: name, Role: role, ExpiresAt: "2999-01-01T00:00:00Z", Hash: "hash-of-" + id}}
	}
	replicatedtest.Run(t, func() replicatedtest.Subject { return replicatedtest.Of(tokens.NewStore(), nil) },
		replicatedtest.Owned[tokens.Operation]{
			Kind: audit.APIToken, Create: tokens.CreateToken, Replace: tokens.ReplaceToken, TakeOver: tokens.TakeOverToken, Delete: tokens.DeleteToken,
			Change: func(operation tokens.Operation, id string, second bool) replicated.Change {
				return token(operation, id, "t", roles[second])
			},
			Named: func(operation tokens.Operation, id, name string) (replicated.Change, owners.Owner) {
				return token(operation, id, name, access.Admin), owners.Owner{Kind: owners.APIToken, Name: name}
			},
			CreatedOnce: true,
		},
	)
}
