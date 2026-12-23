package cluster

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func TestStateStopsAtAChangeItCannotRead(t *testing.T) {
	t.Parallel()
	const zone = `{"zones":{"operation":"create-zone","zone":{"id":"z","name":"home.example","soa":{"primary_server":"home.example","mailbox":"nobody.invalid"}}}}`
	for name, unreadable := range map[string]string{
		"not JSON":                      `{`,
		"unknown kind":                  `{"leases":{}}`,
		"unknown operation":             `{"zones":{"operation":"rename-zone","zone":{"id":"z"}}}`,
		"missing object":                `{"zones":{"operation":"create-zone"}}`,
		"unknown type":                  `{"zones":{"operation":"create-record-set","record_set":{"id":"r","zone_id":"z","name":"a.home.example","type":"FUTURE","ttl":60,"values":["x"]}}}`,
		"unknown value":                 `{"zones":{"operation":"create-record-set","record_set":{"id":"r","zone_id":"z","name":"a.home.example","type":"A","ttl":60,"values":["x"]}}}`,
		"unknown setting":               `{"settings":{"operation":"set-colour"}}`,
		"missing upstream":              `{"settings":{"operation":"create-upstream"}}`,
		"unknown upstream name":         `{"settings":{"operation":"create-upstream","upstream":{"id":"u","name":"a b","address":"192.0.2.1"}}}`,
		"unknown address":               `{"settings":{"operation":"replace-upstream","upstream":{"id":"u","name":"u","address":"https://dns.example/"}}}`,
		"unknown range":                 `{"settings":{"operation":"create-client-access","client_access":{"allowed_ranges":["home"]}}}`,
		"no ranges":                     `{"settings":{"operation":"replace-client-access","client_access":{"allowed_ranges":[]}}}`,
		"missing rule":                  `{"settings":{"operation":"delete-forwarding-rule"}}`,
		"unknown domain":                `{"settings":{"operation":"create-forwarding-rule","forwarding_rule":{"id":"r","domain":"*.example","upstream_ids":["u"]}}}`,
		"missing stale answers":         `{"settings":{"operation":"replace-stale-answers"}}`,
		"unknown maximum age":           `{"settings":{"operation":"create-stale-answers","stale_answers":{"max_age":1000000}}}`,
		"missing retention":             `{"settings":{"operation":"create-audit-retention"}}`,
		"unknown retention":             `{"settings":{"operation":"replace-audit-retention","audit_retention":{"max_age_days":0,"max_size_mib":1}}}`,
		"unknown token operation":       `{"api_tokens":{"operation":"rename-token","token":{"id":"t"}}}`,
		"missing token":                 `{"api_tokens":{"operation":"delete-token"}}`,
		"unknown role":                  `{"api_tokens":{"operation":"create-token","token":{"id":"t","name":"t","role":"auditor","expires_at":"2027-01-31T00:00:00Z","hash":"h"}}}`,
		"unknown expiry":                `{"api_tokens":{"operation":"replace-token","token":{"id":"t","name":"t","role":"admin","expires_at":"never"}}}`,
		"token without a hash":          `{"api_tokens":{"operation":"create-token","token":{"id":"t","name":"t","role":"admin","expires_at":"2027-01-31T00:00:00Z"}}}`,
		"unknown key operation":         `{"update_keys":{"operation":"rename-update-key","key":{"id":"k"}}}`,
		"missing key":                   `{"update_keys":{"operation":"delete-update-key"}}`,
		"unknown algorithm":             `{"update_keys":{"operation":"create-update-key","key":{"id":"k","name":"k","algorithm":"hmac-future","zones":["home.example"],"sealed_secret":"s"}}}`,
		"key without a secret":          `{"update_keys":{"operation":"create-update-key","key":{"id":"k","name":"k","algorithm":"hmac-sha256","zones":["home.example"]}}}`,
		"update without a key":          `{"update":{"signature":"s","zone":"home.example"}}`,
		"unknown condition":             `{"update":{"key_id":"k","signature":"s","zone":"home.example","prerequisites":[{"condition":"is-blue","name":"home.example"}]}}`,
		"unknown action":                `{"update":{"key_id":"k","signature":"s","zone":"home.example","steps":[{"action":"rename","name":"home.example"}]}}`,
		"unknown type in an update":     `{"update":{"key_id":"k","signature":"s","zone":"home.example","steps":[{"action":"add-value","name":"home.example","type":"FUTURE","value":"x","id":"r"}]}}`,
		"unknown login operation":       `{"identity":{"operation":"suspend-provider"}}`,
		"missing provider":              `{"identity":{"operation":"create-provider"}}`,
		"unknown issuer":                `{"identity":{"operation":"create-provider","provider":{"issuer":"did:web:id.example.com","client_id":"c","admin_groups":["a"]}}}`,
		"unknown address of a list":     `{"filtering":{"operation":"create-blocklist","blocklist":{"id":"l","name":"l","url":"ftp://lists.example/ads"}}}`,
		"no groups":                     `{"identity":{"operation":"replace-provider","provider":{"issuer":"https://id.example.com","client_id":"c"}}}`,
		"session without a hash":        `{"identity":{"operation":"create-session","session":{"id":"s"}}}`,
		"unknown node operation":        `{"nodes":{"operation":"rename-node","node":{"id":"n"}}}`,
		"missing node":                  `{"nodes":{"operation":"remove-node"}}`,
		"unknown node ID":               `{"nodes":{"operation":"join-node","node":{"id":"a b"},"join_token":{"hash":"1"}}}`,
		"unknown virtual IP operation":  `{"virtual_ips":{"operation":"rename-virtual-ip","virtual_ip":{"id":"v"}}}`,
		"missing virtual IP":            `{"virtual_ips":{"operation":"delete-virtual-ip"}}`,
		"virtual IP without an address": `{"virtual_ips":{"operation":"create-virtual-ip","virtual_ip":{"id":"v","name":"v","virtual_router_id":1,"take_back_after":1}}}`,
		"unknown authority":             `{"nodes":{"operation":"create-cluster-ca","node":{"id":"n"},"authority":{"certificate":"AAAA","sealed_key":"s"}}}`,
		"join token without a hash":     `{"nodes":{"operation":"create-join-token","join_token":{"id":"t","expires_at":"2027-01-31T00:00:00Z"}}}`,
		"missing query log":             `{"settings":{"operation":"replace-query-log"}}`,
		"missing schedule":              `{"settings":{"operation":"create-snapshot-schedule"}}`,
		"unknown schedule":              `{"settings":{"operation":"replace-snapshot-schedule","snapshot_schedule":{"interval_hours":1,"keep":0}}}`,

		"not only JSON":                   zone + `{}`,
		"unknown field beside a kind":     `{"future":true,` + zone[1:],
		"unknown field in a zone change":  `{"zones":{"future":true,"operation":"create-zone","zone":{"id":"f","name":"f.example","soa":{"primary_server":"f.example","mailbox":"nobody.invalid"}}}}`,
		"unknown field in a zone":         `{"zones":{"operation":"create-zone","zone":{"future":true,"id":"f","name":"f.example","soa":{"primary_server":"f.example","mailbox":"nobody.invalid"}}}}`,
		"unknown field in an SOA":         `{"zones":{"operation":"create-zone","zone":{"id":"f","name":"f.example","soa":{"future":true,"primary_server":"f.example","mailbox":"nobody.invalid"}}}}`,
		"unknown field in a record set":   `{"zones":{"operation":"create-record-set","record_set":{"future":true,"id":"r","zone_id":"z","name":"a.home.example","type":"A","ttl":60,"values":["192.0.2.1"]}}}`,
		"unknown field in a setting":      `{"settings":{"future":true,"operation":"reset-client-access"}}`,
		"unknown field in an upstream":    `{"settings":{"operation":"create-upstream","upstream":{"future":true,"id":"u","name":"u","address":"192.0.2.1"}}}`,
		"unknown field in client access":  `{"settings":{"operation":"replace-client-access","client_access":{"future":true,"allowed_ranges":["192.0.2.0/24"]}}}`,
		"unknown field in retention":      `{"settings":{"operation":"replace-audit-retention","audit_retention":{"future":true,"max_age_days":1,"max_size_mib":1}}}`,
		"unknown field in a schedule":     `{"settings":{"operation":"replace-snapshot-schedule","snapshot_schedule":{"future":true,"interval_hours":1,"keep":1}}}`,
		"unknown field in a login":        `{"login":{"future":true}}`,
		"unknown field in a token change": `{"api_tokens":{"future":true,"operation":"create-token","token":{"id":"t","name":"t","role":"admin","expires_at":"2027-01-31T00:00:00Z","hash":"1"}}}`,
		"unknown field in a token":        `{"api_tokens":{"operation":"create-token","token":{"future":true,"id":"t","name":"t","role":"admin","expires_at":"2027-01-31T00:00:00Z","hash":"1"}}}`,
		"unknown field in a key change":   `{"update_keys":{"future":true,"operation":"create-update-key","key":{"id":"k","name":"k","algorithm":"hmac-sha256","zones":["home.example"],"sealed_secret":"s"}}}`,
		"unknown field in a key":          `{"update_keys":{"operation":"create-update-key","key":{"future":true,"id":"k","name":"k","algorithm":"hmac-sha256","zones":["home.example"],"sealed_secret":"s"}}}`,
		"unknown field in an update":      `{"update":{"future":true,"key_id":"k","signature":"s","zone":"home.example"}}`,
		"unknown field in a prerequisite": `{"update":{"key_id":"k","signature":"s","zone":"home.example","prerequisites":[{"future":true,"condition":"name-exists","name":"home.example"}]}}`,
		"unknown field in a step":         `{"update":{"key_id":"k","signature":"s","zone":"home.example","steps":[{"future":true,"action":"delete-name","name":"home.example"}]}}`,
		"unknown field in a login change": `{"identity":{"future":true,"operation":"delete-provider"}}`,
		"unknown field in a provider":     `{"identity":{"operation":"create-provider","provider":{"future":true,"issuer":"https://id.example.com","client_id":"c","admin_groups":["a"]}}}`,
		"unknown field in a session":      `{"identity":{"operation":"create-session","session":{"future":true,"id":"s","hash":"1"}}}`,
		"unknown field in a node change":  `{"nodes":{"future":true,"operation":"remove-node","node":{"id":"n"}}}`,
		"unknown field in a node":         `{"nodes":{"operation":"remove-node","node":{"future":true,"id":"n"}}}`,
		"unknown field in a join token":   `{"nodes":{"operation":"delete-join-token","join_token":{"future":true,"id":"t"}}}`,
		"unknown field in a writer":       `{"writer":{"future":true,"kind":"api-token","name":"t"},` + zone[1:],
		"unknown field in an owner":       `{"zones":{"operation":"create-zone","zone":{"id":"f","name":"f.example","soa":{"primary_server":"f.example","mailbox":"nobody.invalid"},"owner":{"future":true,"kind":"api-token","name":"t"}}}}`,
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
	certificate, _, err := link.NewAuthority()
	if err != nil {
		t.Fatal(err)
	}
	known := `{"zones":[{"zone":{"id":"z","name":"home.example","soa":{"primary_server":"home.example","mailbox":"nobody.invalid"},"owner":{"name":"of-zone","kind":"api-token"}},` +
		`"record_sets":[{"id":"r","zone_id":"z","name":"a.home.example","type":"A","ttl":60,"values":["192.0.2.1"],"owner":{"name":"of-set","kind":"api-token"}}]}],` +
		`"settings":{"upstreams":[{"id":"u","name":"u","address":"192.0.2.1","owner":{"name":"of-upstream","kind":"api-token"}}],` +
		`"forwarding_rules":[{"id":"r1","domain":"ts.net","upstream_ids":["u"],"owner":{"name":"of-rule","kind":"api-token"}}],` +
		`"stale_answers":{"max_age":60,"owner":{"name":"of-stale","kind":"api-token"}},` +
		`"query_log":{"enabled":true,"owner":{"name":"of-query-log","kind":"api-token"}},` +
		`"client_access":{"allowed_ranges":["192.0.2.0/24"],"owner":{"name":"of-access","kind":"api-token"}},` +
		`"audit_retention":{"max_age_days":1,"max_size_mib":1,"owner":{"name":"of-retention","kind":"api-token"}},` +
		`"snapshot_schedule":{"interval_hours":1,"keep":1,"owner":{"name":"of-schedule","kind":"api-token"}}},` +
		`"audit_history":{"last_id":1,"entries":[{"id":1,"time":"2027-01-01T00:00:00Z","writer":{"name":"of-entry","kind":"api-token"},"action":"a","object":{"kind":"zone"}}]},` +
		`"api_tokens":[{"id":"t","name":"t","role":"admin","expires_at":"2027-01-31T00:00:00Z","hash":"1","owner":{"name":"of-token","kind":"api-token"}}],` +
		`"update_keys":{"keys":[{"id":"k","name":"k","algorithm":"hmac-sha256","zones":["home.example"],"sealed_secret":"s","secret_version":1,"owner":{"name":"of-key","kind":"api-token"}}],` +
		`"used_signatures":[{"signature":"aa","until":1}]},` +
		`"identity":{"provider":{"issuer":"https://id.example.com","client_id":"c","admin_groups":["a"],"owner":{"name":"of-provider","kind":"api-token"}},` +
		`"sessions":[{"id":"s","issuer":"https://id.example.com","subject":"u","client_id":"c","groups":["a"],"expires_at":"2027-01-31T00:00:00Z","hash":"1"}]},` +
		`"nodes":{"roster":{"authority":{"certificate":"` + base64.StdEncoding.EncodeToString(certificate) + `","sealed_key":"s"},` +
		`"nodes":[{"id":"n","number":1,"joined_at":"2027-01-01T00:00:00Z"}],"revision":1},` +
		`"join_tokens":[{"id":"j","hash":"1","expires_at":"2027-01-31T00:00:00Z"}]}}`
	if err := newState().Restore(io.NopCloser(strings.NewReader(known))); err != nil {
		t.Fatal(err)
	}
	for what, object := range map[string]string{
		"the snapshot":               `{"zones":`,
		"a held zone":                `{"zone":`,
		"a zone":                     `{"id":"z"`,
		"an SOA":                     `{"primary_server":`,
		"a record set":               `{"id":"r"`,
		"the settings":               `{"upstreams":`,
		"an upstream":                `{"id":"u"`,
		"client access":              `{"allowed_ranges":`,
		"a forwarding rule":          `{"id":"r1"`,
		"a forwarding rule's owner":  `{"name":"of-rule"`,
		"stale answers":              `{"max_age":`,
		"the owner of stale answers": `{"name":"of-stale"`,
		"an API token":               `{"id":"t"`,
		"the update keys":            `{"keys":`,
		"an update key":              `{"id":"k"`,
		"a key's owner":              `{"name":"of-key"`,
		"a used signature":           `{"signature":`,
		"the query log":              `{"enabled":`,
		"the owner of the query log": `{"name":"of-query-log"`,
		"audit retention":            `{"max_age_days":`,
		"the owner of retention":     `{"name":"of-retention"`,
		"the snapshot schedule":      `{"interval_hours":`,
		"the owner of the schedule":  `{"name":"of-schedule"`,
		"the audit history":          `{"last_id":`,
		"an audit entry":             `{"id":1`,
		"an audit entry's writer":    `{"name":"of-entry"`,
		"an audit entry's object":    `{"kind":"zone"`,
		"a zone's owner":             `{"name":"of-zone"`,
		"a record set's owner":       `{"name":"of-set"`,
		"an upstream's owner":        `{"name":"of-upstream"`,
		"the owner of client access": `{"name":"of-access"`,
		"a token's owner":            `{"name":"of-token"`,
		"the identity part":          `{"provider":`,
		"a provider":                 `{"issuer":`,
		"a session":                  `{"id":"s"`,
		"a provider's owner":         `{"name":"of-provider"`,
		"the nodes":                  `{"roster":`,
		"the roster":                 `{"authority":`,
		"the certificate authority":  `{"certificate":`,
		"a node":                     `{"id":"n"`,
		"a join token":               `{"id":"j"`,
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

// An older version refuses a field that it does not know, so one is written only
// when it says something that such a version does not assume (ADR 0002).
func TestLaterFieldsAreNotWrittenWithoutNeed(t *testing.T) {
	t.Parallel()
	zone := zones.Zone{ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"}}
	set := zones.RecordSet{ID: "r", ZoneID: "z", Name: "a.home.example", Type: "A", TTL: 60, Values: []string{"192.0.2.1"}}
	state := newState()
	var written bytes.Buffer
	for _, entry := range []logEntry{
		{Zones: &zones.Change{Operation: zones.CreateZone, Zone: &zone}},
		{Zones: &zones.Change{Operation: zones.CreateRecordSet, RecordSet: &set}},
		{Settings: &settings.Change{Operation: settings.CreateUpstream, Upstream: &settings.Upstream{ID: "u", Name: "u", Address: "192.0.2.1"}}},
		{Settings: &settings.Change{Operation: settings.CreateUpstream, Upstream: &settings.Upstream{ID: "v", Name: "v", Address: "192.0.2.1", Protocol: wire.Plain}}},
		{Settings: &settings.Change{Operation: settings.CreateClientAccess, ClientAccess: &settings.ClientAccess{AllowedRanges: []string{"192.0.2.0/24"}}}},
		{Tokens: &tokens.Change{Operation: tokens.CreateToken, Token: &tokens.Token{ID: "t", Name: "t", Role: access.Admin, ExpiresAt: "2027-01-31T00:00:00Z", Hash: "1"}}},
		{Networks: &networks.Change{Operation: networks.CreateNetwork, Network: &networks.Network{ID: "n", Name: "n", AddressRange: "192.0.2.0/24"}}},
		{Networks: &networks.Change{Operation: networks.DeleteNetwork, Network: &networks.Network{ID: "n"}}},
	} {
		if err := applyEntry(t, state, entry); err != nil {
			t.Fatal(err)
		}
		if entry.Networks != nil {
			continue
		}
		if err := json.NewEncoder(&written).Encode(entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := json.NewEncoder(&written).Encode(state.current()); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"overlay", "writer", "owner", "force", "protocol", "tls_name", "path", "mix_with_encrypted", "only_for_rules", "forwarding_rules", "stale_answers", "query_log", "update_keys", "identity", "networks", "filtering", "nodes", "virtual_ips", "time", "route", "client", "login", "audit_retention", "snapshot_schedule", "audit_history"} {
		for line := range strings.Lines(written.String()) {
			if strings.Contains(line, `"`+field+`":`) {
				t.Errorf("%q is written: %s", field, line)
			}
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

	node = open(t, dataDir, 1)
	defer node.Close()
	if err := node.WaitUntilReady(t.Context()); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Errorf("waiting gave %v, want the unreadable change", err)
	}
	if got := node.Health(); !got.Stopped || got.Ready {
		t.Errorf("health %+v, want a stopped state that is not ready", got)
	}
	if _, err := node.Zones(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("reading the zones gave %v", err)
	}
	before := node.raft.LastIndex()
	if _, err := node.ChangeZones(origin, address("1", "a.home.example", "192.0.2.1")); !errors.Is(err, ErrUnavailable) {
		t.Errorf("changing the zones gave %v", err)
	}
	if after := node.raft.LastIndex(); after != before {
		t.Error("a change was logged that this node cannot apply")
	}
}
