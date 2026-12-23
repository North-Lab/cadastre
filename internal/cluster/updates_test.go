package cluster

import (
	"bytes"
	"encoding/base64"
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
	if _, err := node.ChangeZones(writer, zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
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
	if _, err := node.ChangeUpdateKeys(writer, updatekeys.Change{Operation: operation, Key: &updatekeys.Key{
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

// Two copies of a message can both pass WasUsed before either is applied.
func TestSecondCopyOfAnUpdateInTheLogChangesNothing(t *testing.T) {
	t.Parallel()
	state := newState()
	apply := func(entry string) any {
		t.Helper()
		applied := state.Apply(&raft.Log{Index: 1, Data: []byte(entry)}).(result)
		if applied.err != nil {
			t.Fatal(applied.err)
		}
		return applied.change
	}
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
