package filtering_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	policy := func(operation filtering.Operation, id, name, block string) replicated.Change {
		return filtering.Change{Operation: operation, Policy: &filtering.Policy{ID: id, Name: name, Block: []string{block}, BlockedAnswer: filtering.NXDOMAIN}}
	}
	blocked := map[bool]string{false: "a.example", true: "b.example"}
	replicatedtest.Run(t, func() replicatedtest.Subject {
		_, policies := filtering.NewStores()
		return replicatedtest.Of(policies, replicated.Others{networks.Name: networks.Snapshot{}})
	},
		replicatedtest.Owned[filtering.Operation]{
			Kind: audit.FilteringPolicy, Create: filtering.CreatePolicy, Replace: filtering.ReplacePolicy, TakeOver: filtering.TakeOverPolicy, Delete: filtering.DeletePolicy,
			Change: func(operation filtering.Operation, id string, second bool) replicated.Change {
				return policy(operation, id, "p", blocked[second])
			},
		},
		replicatedtest.Owned[filtering.Operation]{
			Kind: audit.Blocklist, Create: filtering.CreateBlocklist, Replace: filtering.ReplaceBlocklist, TakeOver: filtering.TakeOverBlocklist, Delete: filtering.DeleteBlocklist,
			Change: func(operation filtering.Operation, id string, second bool) replicated.Change {
				return filtering.Change{Operation: operation, Blocklist: &filtering.Blocklist{ID: id, Name: "l", URL: "https://lists.example/" + blocked[second]}}
			},
		},
		replicatedtest.Owned[filtering.Operation]{
			Kind: audit.DefaultFilteringPolicy, Create: filtering.CreateDefaultPolicy, Replace: filtering.ReplaceDefaultPolicy, TakeOver: filtering.TakeOverDefaultPolicy, Delete: filtering.ResetDefaultPolicy,
			ID: filtering.DefaultPolicyID, CreatedOnce: true,
			Needs: []replicated.Change{policy(filtering.CreatePolicy, "a.example", "p", "x.example"), policy(filtering.CreatePolicy, "b.example", "q", "x.example")},
			Change: func(operation filtering.Operation, _ string, second bool) replicated.Change {
				return filtering.Change{Operation: operation, DefaultPolicy: &filtering.DefaultPolicy{PolicyID: blocked[second]}}
			},
		},
	)
}
