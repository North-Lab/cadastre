package cluster

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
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

// A client can ask any node, so the order must not differ between them either.
func TestEveryStateGivesTheSameTransfer(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	const soa = `"soa":{"primary_server":"home.example","mailbox":"nobody.invalid","ttl":60,"negative_ttl":60}`
	fmt.Fprintf(&log, `{"zones":{"operation":"create-zone","zone":{"id":"home","name":"home.example",%s}}}`+"\n", soa)
	fmt.Fprintf(&log, `{"zones":{"operation":"create-zone","zone":{"id":"net","name":"2.0.192.in-addr.arpa",%s}}}`+"\n", soa)
	log.WriteString(`{"update_keys":{"operation":"create-update-key","key":{"id":"k","name":"k","algorithm":"hmac-sha256","zones":["home.example"],"sealed_secret":"s"}}}` + "\n")
	const names = 20
	for i := range names {
		// Two names share each address, so a PTR record set has two values.
		fmt.Fprintf(&log, `{"zones":{"operation":"create-record-set","record_set":{"id":"a%d","zone_id":"home","name":"n%d.home.example","type":"A","ttl":60,"values":["192.0.2.%d","192.0.2.%d"],"reverse_records":true}}}`+"\n",
			i, i, 200-i/2, 100+i/2)
		fmt.Fprintf(&log, `{"time":"2027-01-01T00:00:00Z","route":"dns-update","update":{"key_id":"k","secret_version":1,"signature":"%02x","received":1,"valid_until":301,"zone":"home.example","steps":[{"action":"add-value","name":"n%d.home.example","type":"TXT","ttl":60,"value":"\"b\"","id":"t%d"},{"action":"add-value","name":"n%d.home.example","type":"TXT","ttl":60,"value":"\"a\"","id":"t%d"}]}}`+"\n",
			i, i, i, i, i)
	}
	first, second, restored := replay(t, log.Bytes()), replay(t, log.Bytes()), newState()
	saved, err := json.Marshal(first.current())
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Restore(io.NopCloser(bytes.NewReader(saved))); err != nil {
		t.Fatal(err)
	}
	for zone, count := range map[wire.Name]int{"home.example.": 2 + 4*names, "2.0.192.in-addr.arpa.": 2 + 2*names} {
		want, ok := first.zones.Transfer(zone)
		if !ok || len(want) != count {
			t.Fatalf("the transfer of %s has %d records, want %d: %+v", zone, len(want), count, want)
		}
		for what, state := range map[string]*replicatedState{"another state with the same log": second, "a state from a snapshot": restored} {
			if got, _ := state.zones.Transfer(zone); !reflect.DeepEqual(got, want) {
				t.Errorf("%s gives %s as %+v, want %+v", what, zone, got, want)
			}
		}
	}
}
