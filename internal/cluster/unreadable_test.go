package cluster

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/hashicorp/raft"
)

func TestStateStopsAtAChangeItCannotRead(t *testing.T) {
	t.Parallel()
	const zone = `{"zones":{"operation":"create-zone","zone":{"id":"z","name":"home.example","soa":{"primary_server":"home.example","mailbox":"nobody.invalid"}}}}`
	for name, unreadable := range map[string]string{
		"not JSON":                  `{`,
		"unknown kind":              `{"leases":{}}`,
		"unknown operation":         `{"zones":{"operation":"rename-zone","zone":{"id":"z"}}}`,
		"missing object":            `{"zones":{"operation":"create-zone"}}`,
		"unknown type":              `{"zones":{"operation":"create-record-set","record_set":{"id":"r","zone_id":"z","name":"a.home.example","type":"FUTURE","ttl":60,"values":["x"]}}}`,
		"unknown value":             `{"zones":{"operation":"create-record-set","record_set":{"id":"r","zone_id":"z","name":"a.home.example","type":"A","ttl":60,"values":["x"]}}}`,
		"unknown setting":           `{"settings":{"operation":"set-colour"}}`,
		"missing upstream":          `{"settings":{"operation":"create-upstream"}}`,
		"unknown upstream name":     `{"settings":{"operation":"create-upstream","upstream":{"id":"u","name":"a b","address":"192.0.2.1"}}}`,
		"unknown address":           `{"settings":{"operation":"replace-upstream","upstream":{"id":"u","name":"u","address":"https://dns.example/"}}}`,
		"unknown range":             `{"settings":{"operation":"create-client-access","client_access":{"allowed_ranges":["home"]}}}`,
		"no ranges":                 `{"settings":{"operation":"replace-client-access","client_access":{"allowed_ranges":[]}}}`,
		"unknown token operation":   `{"api_tokens":{"operation":"rename-token","token":{"id":"t"}}}`,
		"missing token":             `{"api_tokens":{"operation":"delete-token"}}`,
		"unknown role":              `{"api_tokens":{"operation":"create-token","token":{"id":"t","name":"t","role":"auditor","expires_at":"2027-01-31T00:00:00Z","hash":"h"}}}`,
		"unknown expiry":            `{"api_tokens":{"operation":"replace-token","token":{"id":"t","name":"t","role":"admin","expires_at":"never"}}}`,
		"token without a hash":      `{"api_tokens":{"operation":"create-token","token":{"id":"t","name":"t","role":"admin","expires_at":"2027-01-31T00:00:00Z"}}}`,
		"unknown key operation":     `{"update_keys":{"operation":"rename-update-key","key":{"id":"k"}}}`,
		"missing key":               `{"update_keys":{"operation":"delete-update-key"}}`,
		"unknown algorithm":         `{"update_keys":{"operation":"create-update-key","key":{"id":"k","name":"k","algorithm":"hmac-future","zones":["home.example"],"sealed_secret":"s"}}}`,
		"key without a secret":      `{"update_keys":{"operation":"create-update-key","key":{"id":"k","name":"k","algorithm":"hmac-sha256","zones":["home.example"]}}}`,
		"update without a key":      `{"update":{"signature":"s","zone":"home.example"}}`,
		"unknown condition":         `{"update":{"key_id":"k","signature":"s","zone":"home.example","prerequisites":[{"condition":"is-blue","name":"home.example"}]}}`,
		"unknown action":            `{"update":{"key_id":"k","signature":"s","zone":"home.example","steps":[{"action":"rename","name":"home.example"}]}}`,
		"unknown type in an update": `{"update":{"key_id":"k","signature":"s","zone":"home.example","steps":[{"action":"add-value","name":"home.example","type":"FUTURE","value":"x","id":"r"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var logged bytes.Buffer
			state := newState()
			state.log = slog.New(slog.NewTextHandler(&logged, nil))
			state.Apply(&raft.Log{Index: 1, Data: []byte(unreadable)})
			if err := state.unreadable(); err == nil || !strings.Contains(err.Error(), "change 1") {
				t.Errorf("got %v, want an error that names the change", err)
			}
			if !strings.Contains(logged.String(), "level=ERROR") {
				t.Errorf("the log has no error: %q", logged.String())
			}
			if applied := state.Apply(&raft.Log{Index: 2, Data: []byte(zone)}).(result); !errors.Is(applied.err, ErrUnavailable) {
				t.Errorf("a later change gave %v", applied.err)
			}
			if got := state.zones.Zones(); len(got) != 0 {
				t.Errorf("a later change was applied: %+v", got)
			}
			if _, err := state.Snapshot(); err == nil {
				t.Error("the state gave a snapshot without the change")
			}
			if err := state.Restore(io.NopCloser(strings.NewReader(`{"zones":[]}`))); err != nil {
				t.Fatal(err)
			}
			if applied := state.Apply(&raft.Log{Index: 3, Data: []byte(zone)}).(result); applied.err != nil {
				t.Errorf("after a complete snapshot, a change gave %v", applied.err)
			}
		})
	}
}

func TestRefusedChangeDoesNotStopTheState(t *testing.T) {
	t.Parallel()
	state := newState()
	applied := state.Apply(&raft.Log{Index: 1, Data: []byte(`{"zones":{"operation":"delete-zone","zone":{"id":"absent"}}}`)}).(result)
	if applied.err == nil {
		t.Error("deleting an absent zone was accepted")
	}
	if err := state.unreadable(); err != nil {
		t.Error(err)
	}
}

func TestNodeWithAnUnreadableChangeOnDiskIsNeverReady(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	node := openReady(t, dataDir)
	if err := node.raft.Apply([]byte(`{"leases":{}}`), applyTimeout).Error(); err != nil {
		t.Fatal(err)
	}
	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	node = open(t, dataDir, 1)
	defer node.Close()
	if err := node.WaitUntilReady(t.Context()); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Errorf("waiting gave %v, want the unreadable change", err)
	}
	if _, err := node.Zones(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("reading the zones gave %v", err)
	}
	before := node.raft.LastIndex()
	if _, err := node.ChangeZones(writer, address("1", "a.home.example", "192.0.2.1")); !errors.Is(err, ErrUnavailable) {
		t.Errorf("changing the zones gave %v", err)
	}
	if after := node.raft.LastIndex(); after != before {
		t.Error("a change was logged that this node cannot apply")
	}
}
