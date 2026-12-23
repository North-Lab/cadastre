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
		"not JSON":                `{`,
		"unknown kind":            `{"leases":{}}`,
		"unknown operation":       `{"zones":{"operation":"rename-zone","zone":{"id":"z"}}}`,
		"missing object":          `{"zones":{"operation":"create-zone"}}`,
		"unknown type":            `{"zones":{"operation":"create-record-set","record_set":{"id":"r","zone_id":"z","name":"a.home.example","type":"FUTURE","ttl":60,"values":["x"]}}}`,
		"unknown value":           `{"zones":{"operation":"create-record-set","record_set":{"id":"r","zone_id":"z","name":"a.home.example","type":"A","ttl":60,"values":["x"]}}}`,
		"unknown setting":         `{"settings":{"operation":"set-colour"}}`,
		"missing upstream":        `{"settings":{"operation":"create-upstream"}}`,
		"unknown upstream name":   `{"settings":{"operation":"create-upstream","upstream":{"id":"u","name":"a b","address":"192.0.2.1"}}}`,
		"unknown address":         `{"settings":{"operation":"replace-upstream","upstream":{"id":"u","name":"u","address":"https://dns.example/"}}}`,
		"unknown range":           `{"settings":{"operation":"create-client-access","client_access":{"allowed_ranges":["home"]}}}`,
		"no ranges":               `{"settings":{"operation":"replace-client-access","client_access":{"allowed_ranges":[]}}}`,
		"unknown token operation": `{"api_tokens":{"operation":"rename-token","token":{"id":"t"}}}`,
		"missing token":           `{"api_tokens":{"operation":"delete-token"}}`,
		"unknown role":            `{"api_tokens":{"operation":"create-token","token":{"id":"t","name":"t","role":"auditor","expires_at":"2027-01-31T00:00:00Z","hash":"h"}}}`,
		"unknown expiry":          `{"api_tokens":{"operation":"replace-token","token":{"id":"t","name":"t","role":"admin","expires_at":"never"}}}`,
		"token without a hash":    `{"api_tokens":{"operation":"create-token","token":{"id":"t","name":"t","role":"admin","expires_at":"2027-01-31T00:00:00Z"}}}`,

		"not only JSON":                   zone + `{}`,
		"unknown field beside a kind":     `{"future":true,` + zone[1:],
		"unknown field in a zone change":  `{"zones":{"future":true,"operation":"create-zone","zone":{"id":"f","name":"f.example","soa":{"primary_server":"f.example","mailbox":"nobody.invalid"}}}}`,
		"unknown field in a zone":         `{"zones":{"operation":"create-zone","zone":{"future":true,"id":"f","name":"f.example","soa":{"primary_server":"f.example","mailbox":"nobody.invalid"}}}}`,
		"unknown field in an SOA":         `{"zones":{"operation":"create-zone","zone":{"id":"f","name":"f.example","soa":{"future":true,"primary_server":"f.example","mailbox":"nobody.invalid"}}}}`,
		"unknown field in a record set":   `{"zones":{"operation":"create-record-set","record_set":{"future":true,"id":"r","zone_id":"z","name":"a.home.example","type":"A","ttl":60,"values":["192.0.2.1"]}}}`,
		"unknown field in a setting":      `{"settings":{"future":true,"operation":"reset-client-access"}}`,
		"unknown field in an upstream":    `{"settings":{"operation":"create-upstream","upstream":{"future":true,"id":"u","name":"u","address":"192.0.2.1"}}}`,
		"unknown field in client access":  `{"settings":{"operation":"replace-client-access","client_access":{"future":true,"allowed_ranges":["192.0.2.0/24"]}}}`,
		"unknown field in a token change": `{"api_tokens":{"future":true,"operation":"create-token","token":{"id":"t","name":"t","role":"admin","expires_at":"2027-01-31T00:00:00Z","hash":"1"}}}`,
		"unknown field in a token":        `{"api_tokens":{"operation":"create-token","token":{"future":true,"id":"t","name":"t","role":"admin","expires_at":"2027-01-31T00:00:00Z","hash":"1"}}}`,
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

func TestSnapshotWithAnUnknownFieldIsRefused(t *testing.T) {
	t.Parallel()
	const known = `{"zones":[{"zone":{"id":"z","name":"home.example","soa":{"primary_server":"home.example","mailbox":"nobody.invalid"}},` +
		`"record_sets":[{"id":"r","zone_id":"z","name":"a.home.example","type":"A","ttl":60,"values":["192.0.2.1"]}]}],` +
		`"settings":{"upstreams":[{"id":"u","name":"u","address":"192.0.2.1"}],"client_access":{"allowed_ranges":["192.0.2.0/24"]}},` +
		`"api_tokens":[{"id":"t","name":"t","role":"admin","expires_at":"2027-01-31T00:00:00Z","hash":"1"}]}`
	if err := newState().Restore(io.NopCloser(strings.NewReader(known))); err != nil {
		t.Fatal(err)
	}
	for what, object := range map[string]string{
		"the snapshot":  `{"zones":`,
		"a held zone":   `{"zone":`,
		"a zone":        `{"id":"z"`,
		"an SOA":        `{"primary_server":`,
		"a record set":  `{"id":"r"`,
		"the settings":  `{"upstreams":`,
		"an upstream":   `{"id":"u"`,
		"client access": `{"allowed_ranges":`,
		"an API token":  `{"id":"t"`,
	} {
		if strings.Count(known, object) != 1 {
			t.Fatalf("%s is not in the snapshot once", what)
		}
		state := newState()
		unknown := strings.Replace(known, object, `{"future":true,`+object[1:], 1)
		if err := state.Restore(io.NopCloser(strings.NewReader(unknown))); err == nil || !strings.Contains(err.Error(), "future") {
			t.Errorf("an unknown field in %s gave %v", what, err)
		}
		if got := state.zones.Zones(); len(got) != 0 {
			t.Errorf("with an unknown field in %s, the zones were replaced: %+v", what, got)
		}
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

	node, err := Open(dataDir, "node-1", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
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
