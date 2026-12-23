// Package update decides what to answer to the messages that an update key signs:
// DNS updates and zone transfers.
package update

import (
	"log/slog"
	"time"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/logs"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Updater makes the updates that a node gets over DNS.
type Updater struct {
	keys
	// repeatable is for refusals that anyone who saw a signed message can cause.
	repeatable logs.Throttle
}

func New(access Access, node *cluster.Node, log *slog.Logger) *Updater {
	return &Updater{keys: keys{Access: access, node: node, log: log, kind: "a DNS update"}}
}

// Update logs why an update was refused, because the answer has only a code.
func (u *Updater) Update(wanted wire.Update) wire.Code {
	outcome, err := u.node.Update(wanted)
	switch {
	case err != nil:
		return u.fail(wanted.KeyName, err)
	case outcome.Code != wire.Success && (!outcome.IsRepeatable || u.repeatable.Allows(time.Now())):
		u.log.Warn("a DNS update was refused", "client", wanted.Client.Unmap().String(), "key", string(wanted.KeyName),
			"zone", string(wanted.Zone), "code", outcome.Code.String(), "reason", outcome.Reason)
	}
	return outcome.Code
}
