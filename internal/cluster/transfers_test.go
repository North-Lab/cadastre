package cluster

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/wire"
)

func TestTransferNeedsTheKeyAsItIsNow(t *testing.T) {
	t.Parallel()
	node, update := openWithKey(t)
	require := func(what string, key wire.Key, want wire.Code) {
		t.Helper()
		records, got, err := node.Transfer(wire.Transfer{Key: key, Zone: "home.example."})
		if err != nil || got.Code != want || (len(records) > 0) != (want == wire.Success) {
			t.Errorf("%s: %d records, %+v, %v, want %s", what, len(records), got, err, want)
		}
	}
	replace := func(transfers bool, secret string) wire.Key {
		t.Helper()
		if _, err := node.ChangeUpdateKeys(origin, updatekeys.Change{Operation: updatekeys.ReplaceKey, Key: &updatekeys.Key{
			ID: "k", Name: "dhcp", Algorithm: wire.HMACSHA256, Zones: []string{"home.example"}, ZoneTransfers: transfers,
		}}, secret); err != nil {
			t.Fatal(err)
		}
		key, err := node.UpdateKey("dhcp.")
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	old := update.Key
	require("without permission", old, wire.Refused)
	replace(true, "")
	require("with permission", old, wire.Success)
	renewed := replace(true, secret(2))
	require("the secret from before", old, wire.BadSignature)
	require("the new secret", renewed, wire.Success)
	replace(false, "")
	require("after the permission is gone", renewed, wire.Refused)
	changeKey(t, node, updatekeys.DeleteKey, "k", "")
	require("after the key is gone", renewed, wire.BadKey)
}
