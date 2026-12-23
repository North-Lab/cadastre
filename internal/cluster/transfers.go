package cluster

import (
	"fmt"

	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

// Transfer returns every record of a zone for a request that has a good
// signature. The outcome says whether it was refused. An error means that this
// node cannot give any zone now.
func (n *Node) Transfer(from wire.Transfer) ([]wire.Record, zones.Outcome, error) {
	keys, err := n.UpdateKeys()
	if err != nil {
		return nil, zones.Outcome{}, err
	}
	key, limits, err := keys.Limits(from.Key.ID)
	switch {
	case err != nil:
		return nil, zones.Outcome{Code: wire.BadKey, Reason: err.Error()}, nil
	case from.Key.Version != key.SecretVersion:
		return nil, zones.Outcome{Code: wire.BadSignature, Reason: "the key has a new secret"}, nil
	case !key.ZoneTransfers:
		return nil, zones.Outcome{Code: wire.Refused, Reason: "the key has no permission for zone transfers"}, nil
	case !limits.AllowsZone(from.Zone):
		return nil, zones.Outcome{Code: wire.Refused, Reason: fmt.Sprintf("the key is not for the zone %q", from.Zone)}, nil
	}
	records, ok := n.state.zones.Transfer(from.Zone)
	if !ok {
		return nil, zones.Outcome{Code: wire.NotAuthoritative, Reason: fmt.Sprintf("there is no zone %q", from.Zone)}, nil
	}
	return records, zones.Outcome{Code: wire.Success}, nil
}
