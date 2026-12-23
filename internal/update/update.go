// Package update decides what to answer to a DNS update.
package update

import (
	"errors"
	"log/slog"
	"net/netip"
	"time"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/logs"
	"github.com/North-Lab/cadastre/internal/problem"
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
	// refused is for updates that any client can send, such as those without a
	// good signature.
	refused, failed logs.Throttle
}

func New(access Access, node *cluster.Node, log *slog.Logger) *Updater {
	return &Updater{Access: access, node: node, log: log}
}

func (u *Updater) Key(name wire.Name) (wire.Key, wire.Code) {
	key, err := u.node.UpdateKey(name)
	var refusal *problem.Problem
	switch {
	case errors.As(err, &refusal):
		return wire.Key{}, wire.BadKey
	case err != nil:
		return wire.Key{}, u.fail(name, err)
	}
	return key, wire.Success
}

// Update logs why an update was refused, because the answer has only a code.
func (u *Updater) Update(wanted wire.Update) wire.Code {
	outcome, err := u.node.Update(wanted)
	switch {
	case err != nil:
		return u.fail(wanted.KeyName, err)
	case outcome.Code.IsAboutSignature():
		// Such as a replay, for which nobody needs the key.
		u.Refused(wanted.Client, wanted.KeyName, outcome.Code)
	case outcome.Code != wire.Success:
		u.log.Warn("a DNS update was refused", "client", wanted.Client.Unmap().String(), "key", string(wanted.KeyName),
			"zone", string(wanted.Zone), "code", outcome.Code.String(), "reason", outcome.Reason)
	}
	return outcome.Code
}

func (u *Updater) fail(key wire.Name, err error) wire.Code {
	if u.failed.Allows(time.Now()) {
		u.log.Error("a DNS update failed", "key", string(key), "error", err)
	}
	return wire.ServerFailure
}

func (u *Updater) Refused(client netip.Addr, key wire.Name, code wire.Code) {
	if u.refused.Allows(time.Now()) {
		u.log.Warn("a DNS update was refused for its signature or form",
			"client", client.Unmap().String(), "key", string(key), "code", code.String())
	}
}
