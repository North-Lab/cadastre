package update

import (
	"log/slog"
	"time"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/logs"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Transferrer gives the zones that a node is asked for over DNS.
type Transferrer struct {
	keys
	// notAllowed is for requests with a good signature. Anyone who saw one can
	// send it again.
	notAllowed logs.Throttle
}

func NewTransferrer(access Access, node *cluster.Node, log *slog.Logger) *Transferrer {
	return &Transferrer{keys: keys{Access: access, node: node, log: log, kind: "a zone transfer"}}
}

// Transfer logs why a transfer was refused, because the answer has only a code.
func (t *Transferrer) Transfer(wanted wire.Transfer) ([]wire.Record, wire.Code) {
	records, outcome, err := t.node.Transfer(wanted)
	switch {
	case err != nil:
		return nil, t.fail(wanted.KeyName, err)
	case outcome.Code != wire.Success && t.notAllowed.Allows(time.Now()):
		t.log.Warn("a zone transfer was refused", "client", wanted.Client.Unmap().String(), "key", string(wanted.KeyName),
			"zone", string(wanted.Zone), "code", outcome.Code.String(), "reason", outcome.Reason)
	}
	return records, outcome.Code
}
