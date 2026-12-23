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

// keys finds the key that signed a message of one kind.
type keys struct {
	Access
	node *cluster.Node
	log  *slog.Logger
	// kind starts each line in the log, such as "a DNS update".
	kind string
	// refused is for messages that any client can send, such as those without a
	// good signature.
	refused, failed logs.Throttle
}

func (k *keys) Key(name wire.Name) (wire.Key, wire.Code) {
	key, err := k.node.UpdateKey(name)
	var refusal *problem.Problem
	switch {
	case errors.As(err, &refusal):
		return wire.Key{}, wire.BadKey
	case err != nil:
		return wire.Key{}, k.fail(name, err)
	}
	return key, wire.Success
}

func (k *keys) fail(key wire.Name, err error) wire.Code {
	if k.failed.Allows(time.Now()) {
		k.log.Error(k.kind+" failed", "key", string(key), "error", err)
	}
	return wire.ServerFailure
}

func (k *keys) LogRefusal(client netip.Addr, key wire.Name, code wire.Code) {
	if k.refused.Allows(time.Now()) {
		k.log.Warn(k.kind+" was refused for its signature or form",
			"client", client.Unmap().String(), "key", string(key), "code", code.String())
	}
}
