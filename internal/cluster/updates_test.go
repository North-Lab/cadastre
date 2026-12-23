package cluster

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func secret(fill byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32))
}

// openWithKey returns a node with a zone, and an update that its key has signed.
func openWithKey(t *testing.T) (*Node, wire.Update) {
	t.Helper()
	node := openReady(t, t.TempDir())
	t.Cleanup(func() { node.Close() })
	if _, err := node.ChangeZones(origin, zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}}); err != nil {
		t.Fatal(err)
	}
	changeKey(t, node, updatekeys.CreateKey, "k", secret(1))
	key, err := node.UpdateKey("dhcp.")
	if err != nil {
		t.Fatal(err)
	}
	return node, wire.Update{
		KeyName: "dhcp.", Key: key, Signature: "aa", ValidUntil: time.Now().Add(time.Minute), Zone: "home.example.",
		Steps: []wire.Step{{Action: wire.DeleteName, Name: "www.home.example."}},
	}
}

func changeKey(t *testing.T, node *Node, operation updatekeys.Operation, id, secret string) {
	t.Helper()
	if _, err := node.ChangeUpdateKeys(origin, updatekeys.Change{Operation: operation, Key: &updatekeys.Key{
		ID: id, Name: "dhcp", Algorithm: wire.HMACSHA256, Zones: []string{"home.example"},
	}}, secret); err != nil {
		t.Fatal(err)
	}
}

func requireOutcome(t *testing.T, what string, node *Node, update wire.Update, want wire.Code) {
	t.Helper()
	if got, err := node.Update(update); err != nil || got.Code != want {
		t.Errorf("%s gave %+v, %v, want %s", what, got, err, want)
	}
}

func TestReplayIsNotWrittenToTheLog(t *testing.T) {
	t.Parallel()
	node, update := openWithKey(t)
	requireOutcome(t, "the first message", node, update, wire.Success)
	before := node.raft.LastIndex()
	requireOutcome(t, "a replay", node, update, wire.BadTime)
	if after := node.raft.LastIndex(); after != before {
		t.Errorf("the log went from %d to %d entries", before, after)
	}
}

// The key can change after a signature was checked and before the update is applied.
func TestUpdateCheckedWithAnOlderSecretIsRefused(t *testing.T) {
	t.Parallel()
	node, update := openWithKey(t)
	changeKey(t, node, updatekeys.ReplaceKey, "k", secret(2))
	requireOutcome(t, "an update signed with the old secret", node, update, wire.BadSignature)

	changeKey(t, node, updatekeys.DeleteKey, "k", "")
	changeKey(t, node, updatekeys.CreateKey, "k2", secret(3))
	update.Signature = "bb"
	requireOutcome(t, "an update signed with a deleted key", node, update, wire.BadKey)
}

func applyText(t *testing.T, state *replicatedState, entry string) any {
	t.Helper()
	applied := state.Apply(&raft.Log{Index: 1, Data: []byte(entry)}).(result)
	if applied.err != nil {
		t.Fatal(applied.err)
	}
	return applied.change
}

// Another node can delete the key while the update is on its way to the log.
func TestUpdateWhoseKeyIsGoneIsRefusedWithoutAnEntry(t *testing.T) {
	t.Parallel()
	state := newState()
	const update = `{"time":"2027-01-01T00:00:00Z","route":"dns-update","update":{"key_id":"gone","secret_version":1,"signature":"aa","received":1,"valid_until":301,"zone":"home.example","steps":[{"action":"delete-name","name":"a.home.example"}]}}`
	if got := applyText(t, state, update).(zones.Outcome); got.Code != wire.BadKey {
		t.Errorf("the update gave %+v", got)
	}
	if entries := state.audit.Snapshot().Entries; len(entries) != 0 {
		t.Errorf("the history has %+v", entries)
	}
	if err := state.unreadable(); err != nil {
		t.Errorf("the state stopped: %v", err)
	}
}

func TestGeneratedRecordSetsHaveNoEntriesFromUpdates(t *testing.T) {
	t.Parallel()
	state := newState()
	const soa = `"soa":{"primary_server":"home.example","mailbox":"nobody.invalid"}`
	for _, entry := range []string{
		`{"zones":{"operation":"create-zone","zone":{"id":"home","name":"home.example",` + soa + "}}}",
		`{"zones":{"operation":"create-zone","zone":{"id":"net","name":"2.0.192.in-addr.arpa",` + soa + "}}}",
		`{"update_keys":{"operation":"create-update-key","key":{"id":"k","name":"k","algorithm":"hmac-sha256","zones":["home.example","2.0.192.in-addr.arpa"],"sealed_secret":"s"}}}`,
		`{"writer":{"kind":"update-key","name":"k"},"zones":{"operation":"create-record-set","record_set":{"id":"www","zone_id":"home","name":"www.home.example","type":"A","ttl":60,"values":["192.0.2.1"],"reverse_records":true}}}`,
	} {
		applyText(t, state, entry)
	}
	for i, test := range []struct {
		zone, step string
		code       wire.Code
	}{
		{"home.example", `{"action":"add-value","name":"www.home.example","type":"A","ttl":60,"value":"192.0.2.2","id":"new"}`, wire.Success},
		{"2.0.192.in-addr.arpa", `{"action":"delete-name","name":"2.2.0.192.in-addr.arpa"}`, wire.Refused},
	} {
		entry := fmt.Sprintf(`{"time":"2027-01-01T00:00:00Z","route":"dns-update","update":{"key_id":"k","secret_version":1,"signature":"a%d","received":1,"valid_until":301,"zone":%q,"steps":[%s]}}`, i, test.zone, test.step)
		if got := applyText(t, state, entry).(zones.Outcome); got.Code != test.code {
			t.Errorf("%s gave %+v", test.step, got)
		}
	}
	if sets, err := state.zones.RecordSets("net"); err != nil || len(sets) != 2 || !sets[1].Generated {
		t.Errorf("the reverse zone has %+v, %v, want two generated record sets", sets, err)
	}
	entries := state.audit.Snapshot().Entries
	if len(entries) != 1 || entries[0].Object.ID != "www" || entries[0].Writer.Name != "k" || entries[0].Before == nil || entries[0].After == nil {
		t.Errorf("the history has %+v, want only the change of the address record set", entries)
	}
}

// Two copies of a message can both pass WasUsed before either is applied.
func TestSecondCopyOfAnUpdateInTheLogChangesNothing(t *testing.T) {
	t.Parallel()
	state := newState()
	apply := func(entry string) any { t.Helper(); return applyText(t, state, entry) }
	update := func(signature, step string) string {
		return `{"update":{"key_id":"k","secret_version":1,"signature":"` + signature + `","received":1,"valid_until":301,"zone":"home.example","steps":[` + step + `]}}`
	}
	apply(`{"zones":{"operation":"create-zone","zone":{"id":"z","name":"home.example","soa":{"primary_server":"home.example","mailbox":"nobody.invalid"}}}}`)
	apply(`{"update_keys":{"operation":"create-update-key","key":{"id":"k","name":"k","algorithm":"hmac-sha256","zones":["home.example"],"sealed_secret":"s"}}}`)
	add := update("aa", `{"action":"add-value","name":"a.home.example","type":"A","ttl":60,"value":"192.0.2.1","id":"r"}`)
	for _, entry := range []string{add, update("bb", `{"action":"delete-name","name":"a.home.example"}`)} {
		if got := apply(entry).(zones.Outcome); got.Code != wire.Success {
			t.Fatalf("%s gave %+v", entry, got)
		}
	}
	before := state.zones.Snapshot()
	if got := apply(add).(zones.Outcome); got.Code != wire.BadTime {
		t.Errorf("the second copy gave %+v", got)
	}
	if after := state.zones.Snapshot(); !reflect.DeepEqual(after, before) {
		t.Errorf("the second copy left %+v, want %+v", after, before)
	}
}
