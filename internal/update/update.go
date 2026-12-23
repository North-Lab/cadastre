// Package update decides what to answer to a DNS update.
package update

import (
	"log/slog"
	"net/netip"
	"time"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/logs"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Access says which clients may ask.
type Access interface {
	Allows(client netip.Addr) bool
}

// Updater makes the updates that a node gets over DNS.
type Updater struct {
	Access
	node *cluster.Node
	log  *slog.Logger
	// refused is for updates without a good signature, which any client can send.
	refused, failed logs.Throttle
}

func New(access Access, node *cluster.Node, log *slog.Logger) *Updater {
	return &Updater{Access: access, node: node, log: log}
}

func (u *Updater) Key(name wire.Name) (wire.Key, bool) {
	key, err := u.node.UpdateKey(name)
	return key, err == nil
}

// Update logs why an update was refused, because the answer has only a code.
func (u *Updater) Update(wanted wire.Update) wire.Code {
	outcome, err := u.node.Update(wanted)
	if err != nil {
		if u.failed.Allows(time.Now()) {
			u.log.Error("a DNS update failed", "key", string(wanted.Key), "zone", string(wanted.Zone), "error", err)
		}
		return wire.ServerFailure
	}
	if outcome.Code != wire.Success {
		u.log.Warn("a DNS update was refused", "client", wanted.Client.Unmap().String(), "key", string(wanted.Key),
			"zone", string(wanted.Zone), "code", outcome.Code.String(), "reason", outcome.Reason)
	}
	return outcome.Code
}

func (u *Updater) Refused(client netip.Addr, key wire.Name, code wire.Code) {
	if u.refused.Allows(time.Now()) {
		u.log.Warn("a DNS update was refused before its signature was accepted, or has a wrong form",
			"client", client.Unmap().String(), "key", string(key), "code", code.String())
	}
}
