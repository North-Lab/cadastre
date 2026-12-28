package identity_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	groups := map[bool]string{false: "a", true: "b"}
	replicatedtest.Run(t, func() replicated.Store { return replicated.Untyped(identity.NewStore()) },
		replicatedtest.Unowned(audit.Session),
		replicatedtest.Owned[identity.Operation]{
			Kind: audit.IdentityProvider, Create: identity.CreateProvider, Replace: identity.ReplaceProvider, TakeOver: identity.TakeOverProvider, Delete: identity.DeleteProvider,
			ID: identity.ProviderID, NoDefaults: true, CreatedOnce: true,
			Change: func(operation identity.Operation, _ string, second bool) replicated.Change {
				return identity.Change{Operation: operation, Provider: &identity.Provider{Issuer: "https://id.example.com", ClientID: "cadastre", AdminGroups: []string{groups[second]}}}
			},
		},
	)
}
