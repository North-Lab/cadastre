package nodes_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	replicatedtest.Run(t, func() replicatedtest.Subject { return replicatedtest.Of(nodes.NewStore(), nil) },
		replicatedtest.Unowned(audit.Node), replicatedtest.Unowned(audit.JoinToken), replicatedtest.Unowned(audit.ClusterCA), replicatedtest.Unowned(audit.Format),
	)
}
