package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/virtualips"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

// operationsIn reads the operations from a package's source, so that a new one
// cannot be left out of the tests.
func operationsIn(t *testing.T, dir string) (operations []string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(source, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if kind, ok := spec.Type.(*ast.Ident); !ok || kind.Name != "Operation" {
				return true
			}
			for _, value := range spec.Values {
				operation, err := strconv.Unquote(value.(*ast.BasicLit).Value)
				if err != nil {
					t.Fatal(err)
				}
				operations = append(operations, operation)
			}
			return true
		})
	}
	if len(operations) == 0 {
		t.Fatalf("%s has no operations", dir)
	}
	return operations
}

func TestEveryOperationHasAnEntry(t *testing.T) {
	t.Parallel()
	state := newState()
	state.newest = 2
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	other := origin
	other.Writer.Name = "other"
	soa := zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"}
	zone := func(operation zones.Operation, refresh uint32) logEntry {
		soa.Refresh = refresh
		return logEntry{Zones: &zones.Change{Operation: operation, Zone: &zones.Zone{ID: "z", Name: "home.example", SOA: soa}}}
	}
	set := func(operation zones.Operation, ttl uint32) logEntry {
		return logEntry{Zones: &zones.Change{Operation: operation, RecordSet: &zones.RecordSet{
			ID: "r", ZoneID: "z", Name: "www.home.example", Type: "A", TTL: ttl, Values: []string{"192.0.2.1"},
		}}}
	}
	upstream := func(operation settings.Operation, address string) logEntry {
		return logEntry{Settings: &settings.Change{Operation: operation, Upstream: &settings.Upstream{ID: "u", Name: "u", Address: address}}}
	}
	rule := func(operation settings.Operation, domain string) logEntry {
		return logEntry{Settings: &settings.Change{Operation: operation, ForwardingRule: &settings.ForwardingRule{ID: "f", Domain: domain, UpstreamIDs: []string{"u"}}}}
	}
	stale := func(operation settings.Operation, maxAge uint32) logEntry {
		return logEntry{Settings: &settings.Change{Operation: operation, StaleAnswers: &settings.StaleAnswers{MaxAge: maxAge}}}
	}
	queryLog := func(operation settings.Operation, enabled bool) logEntry {
		return logEntry{Settings: &settings.Change{Operation: operation, QueryLog: &settings.QueryLog{Enabled: enabled}}}
	}
	clientAccess := func(operation settings.Operation, ranges string) logEntry {
		return logEntry{Settings: &settings.Change{Operation: operation, ClientAccess: &settings.ClientAccess{AllowedRanges: []string{ranges}}}}
	}
	retention := func(operation settings.Operation, days int) logEntry {
		return logEntry{Settings: &settings.Change{Operation: operation, AuditRetention: &settings.AuditRetention{MaxAgeDays: days, MaxSizeMiB: 1}}}
	}
	schedule := func(operation settings.Operation, hours int) logEntry {
		return logEntry{Settings: &settings.Change{Operation: operation, SnapshotSchedule: &settings.SnapshotSchedule{IntervalHours: hours, Keep: 1}}}
	}
	network := func(operation networks.Operation, addressRange string) logEntry {
		return logEntry{Networks: &networks.Change{Operation: operation, Network: &networks.Network{ID: "n", Name: "n", AddressRange: addressRange}}}
	}
	group := func(operation networks.Operation, ranges string) logEntry {
		return logEntry{Networks: &networks.Change{Operation: operation, ClientGroup: &networks.ClientGroup{ID: "g", Name: "g", AddressRanges: []string{ranges}}}}
	}
	virtualIP := func(operation virtualips.Operation, address string) logEntry {
		return logEntry{VirtualIPs: &virtualips.Change{Operation: operation, VirtualIP: &virtualips.VirtualIP{ID: "v", Name: "v", Address: address, RouterID: 1, TakeBackAfter: 1}}}
	}
	policy := func(operation filtering.Operation, id, block string) logEntry {
		return logEntry{Filtering: &filtering.Change{Operation: operation, Policy: &filtering.Policy{
			ID: id, Name: id, Block: []string{block}, BlockedAnswer: filtering.NXDOMAIN,
		}}}
	}
	defaultPolicy := func(operation filtering.Operation, id string) logEntry {
		return logEntry{Filtering: &filtering.Change{Operation: operation, DefaultPolicy: &filtering.DefaultPolicy{PolicyID: id}}}
	}
	list := func(operation filtering.Operation, url string) logEntry {
		return logEntry{Filtering: &filtering.Change{Operation: operation, Blocklist: &filtering.Blocklist{ID: "l", Name: "l", URL: url}}}
	}
	apiToken := func(operation tokens.Operation, role access.Role) logEntry {
		return logEntry{Tokens: &tokens.Change{Operation: operation, Token: &tokens.Token{
			ID: "t", Name: "t", Role: role, ExpiresAt: "2999-01-01T00:00:00Z", Hash: "1",
		}}}
	}
	updateKey := func(operation updatekeys.Operation, zone string) logEntry {
		return logEntry{UpdateKeys: &updatekeys.Change{Operation: operation, Key: &updatekeys.Key{
			ID: "k", Name: "k", Algorithm: wire.HMACSHA256, Zones: []string{zone}, SealedSecret: "sealed",
		}}}
	}
	provider := func(operation identity.Operation, group string) logEntry {
		return logEntry{Identity: &identity.Change{Operation: operation, Provider: &identity.Provider{
			Issuer: "https://id.example.com", ClientID: "cadastre", AdminGroups: []string{group},
		}}}
	}
	session := func(operation identity.Operation) logEntry {
		change := newSession("s", "u", at.Add(time.Hour))
		change.Operation = operation
		return logEntry{Identity: &change}
	}
	certificate, _, err := link.NewAuthority()
	if err != nil {
		t.Fatal(err)
	}
	nodeChange := func(operation nodes.Operation, id, token string) logEntry {
		return logEntry{Nodes: &nodes.Change{
			Operation: operation, Authority: &nodes.Authority{Certificate: certificate, SealedKey: "sealed"},
			Node: &nodes.Node{ID: id}, Token: &nodes.JoinToken{ID: token, Hash: "hash-of-" + token, ExpiresAt: at.Add(time.Hour)},
		}}
	}
	covered := map[string]bool{}
	for _, step := range []struct {
		from  audit.Origin
		entry logEntry
		kind  audit.Kind
	}{
		{origin, zone(zones.CreateZone, 1), audit.Zone},
		{origin, zone(zones.ReplaceZone, 2), audit.Zone},
		{origin, set(zones.CreateRecordSet, 1), audit.RecordSet},
		{origin, set(zones.ReplaceRecordSet, 2), audit.RecordSet},
		{other, set(zones.TakeOverRecordSet, 2), audit.RecordSet},
		{other, set(zones.DeleteRecordSet, 2), audit.RecordSet},
		{other, zone(zones.TakeOverZone, 2), audit.Zone},
		{other, zone(zones.DeleteZone, 2), audit.Zone},
		{origin, upstream(settings.CreateUpstream, "192.0.2.1"), audit.Upstream},
		{origin, upstream(settings.ReplaceUpstream, "192.0.2.2"), audit.Upstream},
		{origin, rule(settings.CreateForwardingRule, "ts.net"), audit.ForwardingRule},
		{origin, rule(settings.ReplaceForwardingRule, "lab.example"), audit.ForwardingRule},
		{other, rule(settings.TakeOverForwardingRule, "lab.example"), audit.ForwardingRule},
		{other, rule(settings.DeleteForwardingRule, "lab.example"), audit.ForwardingRule},
		{origin, stale(settings.CreateStaleAnswers, 1), audit.StaleAnswers},
		{origin, stale(settings.ReplaceStaleAnswers, 2), audit.StaleAnswers},
		{other, stale(settings.TakeOverStaleAnswers, 2), audit.StaleAnswers},
		{other, stale(settings.ResetStaleAnswers, 2), audit.StaleAnswers},
		{origin, queryLog(settings.CreateQueryLog, true), audit.QueryLog},
		{origin, queryLog(settings.ReplaceQueryLog, false), audit.QueryLog},
		{other, queryLog(settings.TakeOverQueryLog, false), audit.QueryLog},
		{other, queryLog(settings.ResetQueryLog, false), audit.QueryLog},
		{other, upstream(settings.TakeOverUpstream, "192.0.2.2"), audit.Upstream},
		{other, upstream(settings.DeleteUpstream, "192.0.2.2"), audit.Upstream},
		{origin, clientAccess(settings.CreateClientAccess, "192.0.2.0/24"), audit.ClientAccess},
		{origin, clientAccess(settings.ReplaceClientAccess, "198.51.100.0/24"), audit.ClientAccess},
		{other, clientAccess(settings.TakeOverClientAccess, "198.51.100.0/24"), audit.ClientAccess},
		{other, clientAccess(settings.ResetClientAccess, "198.51.100.0/24"), audit.ClientAccess},
		{origin, retention(settings.CreateAuditRetention, 1), audit.AuditRetention},
		{origin, retention(settings.ReplaceAuditRetention, 2), audit.AuditRetention},
		{other, retention(settings.TakeOverAuditRetention, 2), audit.AuditRetention},
		{other, retention(settings.ResetAuditRetention, 2), audit.AuditRetention},
		{origin, schedule(settings.CreateSnapshotSchedule, 1), audit.SnapshotSchedule},
		{origin, schedule(settings.ReplaceSnapshotSchedule, 2), audit.SnapshotSchedule},
		{other, schedule(settings.TakeOverSnapshotSchedule, 2), audit.SnapshotSchedule},
		{other, schedule(settings.ResetSnapshotSchedule, 2), audit.SnapshotSchedule},
		{origin, network(networks.CreateNetwork, "192.0.2.0/24"), audit.Network},
		{origin, network(networks.ReplaceNetwork, "198.51.100.0/24"), audit.Network},
		{other, network(networks.TakeOverNetwork, "198.51.100.0/24"), audit.Network},
		{other, network(networks.DeleteNetwork, "198.51.100.0/24"), audit.Network},
		{origin, group(networks.CreateClientGroup, "192.0.2.0/24"), audit.ClientGroup},
		{origin, group(networks.ReplaceClientGroup, "198.51.100.0/24"), audit.ClientGroup},
		{other, group(networks.TakeOverClientGroup, "198.51.100.0/24"), audit.ClientGroup},
		{other, group(networks.DeleteClientGroup, "198.51.100.0/24"), audit.ClientGroup},
		{origin, virtualIP(virtualips.Create, "192.0.2.53"), audit.VirtualIP},
		{origin, virtualIP(virtualips.Replace, "192.0.2.54"), audit.VirtualIP},
		{other, virtualIP(virtualips.TakeOver, ""), audit.VirtualIP},
		{other, virtualIP(virtualips.Delete, ""), audit.VirtualIP},
		{origin, policy(filtering.CreatePolicy, "p", "a.example"), audit.FilteringPolicy},
		{origin, policy(filtering.ReplacePolicy, "p", "b.example"), audit.FilteringPolicy},
		{origin, policy(filtering.CreatePolicy, "q", "a.example"), audit.FilteringPolicy},
		{origin, defaultPolicy(filtering.CreateDefaultPolicy, "p"), audit.DefaultFilteringPolicy},
		{origin, defaultPolicy(filtering.ReplaceDefaultPolicy, "q"), audit.DefaultFilteringPolicy},
		{other, defaultPolicy(filtering.TakeOverDefaultPolicy, "q"), audit.DefaultFilteringPolicy},
		{other, defaultPolicy(filtering.ResetDefaultPolicy, "q"), audit.DefaultFilteringPolicy},
		{other, policy(filtering.TakeOverPolicy, "p", "b.example"), audit.FilteringPolicy},
		{other, policy(filtering.DeletePolicy, "p", "b.example"), audit.FilteringPolicy},
		{origin, list(filtering.CreateBlocklist, "https://lists.example/a"), audit.Blocklist},
		{origin, list(filtering.ReplaceBlocklist, "https://lists.example/b"), audit.Blocklist},
		{other, list(filtering.TakeOverBlocklist, ""), audit.Blocklist},
		{other, list(filtering.DeleteBlocklist, ""), audit.Blocklist},
		{origin, apiToken(tokens.CreateToken, access.Admin), audit.APIToken},
		{origin, apiToken(tokens.ReplaceToken, access.ReadOnly), audit.APIToken},
		{other, apiToken(tokens.TakeOverToken, access.ReadOnly), audit.APIToken},
		{other, apiToken(tokens.DeleteToken, access.ReadOnly), audit.APIToken},
		{origin, updateKey(updatekeys.CreateKey, "a.example"), audit.UpdateKey},
		{origin, updateKey(updatekeys.ReplaceKey, "b.example"), audit.UpdateKey},
		{other, updateKey(updatekeys.TakeOverKey, "b.example"), audit.UpdateKey},
		{other, updateKey(updatekeys.DeleteKey, "b.example"), audit.UpdateKey},
		{origin, provider(identity.CreateProvider, "a"), audit.IdentityProvider},
		{origin, provider(identity.ReplaceProvider, "b"), audit.IdentityProvider},
		{origin, session(identity.CreateSession), audit.Session},
		{origin, session(identity.DeleteSession), audit.Session},
		{other, provider(identity.TakeOverProvider, "b"), audit.IdentityProvider},
		{other, provider(identity.DeleteProvider, "b"), audit.IdentityProvider},
		{origin, nodeChange(nodes.CreateAuthority, "node-1", ""), audit.Node},
		{origin, nodeChange(nodes.CreateJoinToken, "", "a"), audit.JoinToken},
		{origin, nodeChange(nodes.DeleteJoinToken, "", "a"), audit.JoinToken},
		{origin, nodeChange(nodes.CreateJoinToken, "", "b"), audit.JoinToken},
		{origin, nodeChange(nodes.JoinNode, "node-2", "b"), audit.JoinToken},
		{origin, logEntry{Nodes: &nodes.Change{Operation: nodes.SayVersion, Node: &nodes.Node{ID: "node-1", Number: 1, Reads: nodes.Reads{Format: 2, Version: "v2", Count: 1}}}}, audit.Node},
		{origin, nodeChange(nodes.RemoveNode, "node-2", ""), audit.Node},
		{origin, logEntry{Nodes: &nodes.Change{Operation: nodes.StartFormat, Format: &nodes.Format{Number: 2, Snapshot: "s", NodeID: "node-1"}}}, audit.Format},
	} {
		_, change, err := step.entry.change()
		if err != nil {
			t.Fatal(err)
		}
		action := change.Action()
		if err := change.Check(); err != nil {
			t.Errorf("a leader would refuse %s from another node: %v", action, err)
		}
		covered[action] = true
		step.entry.Origin, step.entry.Time = step.from, at
		before := state.audit.Snapshot().LastID
		wanted := uint64(1)
		if action == string(nodes.CreateAuthority) || action == string(nodes.JoinNode) {
			wanted = 2
		}
		if err := applyEntry(t, state, step.entry); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		entries := state.audit.Snapshot().Entries
		if len(entries) == 0 || entries[len(entries)-1].ID != before+wanted {
			t.Fatalf("%s did not make %d entries", action, wanted)
		}
		if last := entries[len(entries)-1]; last.Action != action || last.Object.Kind != step.kind || last.Refused != nil || last.Before == nil && last.After == nil {
			t.Errorf("%s made the entry %+v", action, last)
		}
	}
	for _, operation := range slices.Concat(operationsIn(t, "../zones"), operationsIn(t, "../settings"), operationsIn(t, "../networks"), operationsIn(t, "../filtering"), operationsIn(t, "../tokens"), operationsIn(t, "../updatekeys"), operationsIn(t, "../identity"), operationsIn(t, "../nodes"), operationsIn(t, "../virtualips")) {
		if !covered[operation] {
			t.Errorf("this test does not run %s", operation)
		}
	}
}

func TestEveryKindOfChangeIsKnown(t *testing.T) {
	t.Parallel()
	state := newState()
	kinds, stores := 0, 0
	for i := range reflect.TypeFor[logEntry]().NumField() {
		field := reflect.TypeFor[logEntry]().Field(i)
		if field.Type.Kind() != reflect.Pointer {
			continue
		}
		kinds++
		var entry logEntry
		reflect.ValueOf(&entry).Elem().Field(i).Set(reflect.New(field.Type.Elem()))
		store, _, err := entry.change()
		if err != nil {
			t.Errorf("change does not know %s: %v", field.Name, err)
		}
		if entry.Update != nil || entry.Login != nil {
			continue
		}
		stores++
		if _, err := state.store(store); err != nil {
			t.Errorf("the store of %s: %v", field.Name, err)
		}
	}
	if kinds == 0 {
		t.Error("an entry has no kinds of change")
	}
	if stores != len(state.stores) {
		t.Errorf("an entry can have a change for %d stores, and there are %d", stores, len(state.stores))
	}
}

func TestEveryKindOfObjectIsInOneStore(t *testing.T) {
	t.Parallel()
	in := map[audit.Kind]string{}
	for _, store := range newState().stores {
		for _, kind := range store.kinds {
			if other, taken := in[kind]; taken {
				t.Errorf("the stores %s and %s both have the kind %s", other, store.name, kind)
			}
			in[kind] = store.name
		}
	}
}

func newSession(id, subject string, expiresAt time.Time) identity.Change {
	return identity.Change{Operation: identity.CreateSession, Session: &identity.Session{
		ID: id, Issuer: "https://id.example.com", Subject: subject, ClientID: "cadastre", Groups: []string{"a"}, ExpiresAt: expiresAt, Hash: "hash-of-" + id,
	}}
}

func TestSessionThatAnotherChangeEndsHasAnEntry(t *testing.T) {
	t.Parallel()
	state := newState()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	apply := func(change identity.Change) (ended []string) {
		t.Helper()
		before := state.audit.Snapshot().LastID
		if change.Operation == identity.CreateSession {
			change.At = now
		}
		if err := applyEntry(t, state, logEntry{Origin: origin, Time: now, Identity: &change}); err != nil {
			t.Fatal(err)
		}
		for _, entry := range state.audit.Snapshot().Entries {
			if entry.ID > before && entry.Object.Kind == audit.Session && entry.After == nil {
				ended = append(ended, entry.Object.ID)
			}
		}
		return ended
	}
	require := func(what string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s ended the sessions %q, want %q", what, got, want)
		}
	}
	provider := func(operation identity.Operation, client, group string) identity.Change {
		return identity.Change{Operation: operation, Provider: &identity.Provider{Issuer: "https://id.example.com", ClientID: client, AdminGroups: []string{group}}}
	}
	require("a new provider", apply(provider(identity.CreateProvider, "cadastre", "a")))
	require("someone's login", apply(newSession("other", "other", now.Add(24*time.Hour))))
	require("a login", apply(newSession("brief", "u", now.Add(time.Minute))))
	for i := range 9 {
		require("a login", apply(newSession("s"+strconv.Itoa(i), "u", now.Add(time.Hour+time.Duration(i)*time.Minute))))
	}
	now = now.Add(2 * time.Minute)
	require("a login after one has expired", apply(newSession("s9", "u", now.Add(2*time.Hour))))
	require("a login after 10 others", apply(newSession("t", "u", now.Add(3*time.Hour))), "s0")
	require("another group", apply(provider(identity.ReplaceProvider, "cadastre", "b")))
	now = now.Add(4 * time.Hour)
	require("another client", apply(provider(identity.ReplaceProvider, "other", "b")), "other")

	encoded, err := json.Marshal(state.audit.Snapshot())
	if err != nil || strings.Contains(string(encoded), "hash-of-") {
		t.Errorf("the history has the hash of a session: %s, %v", encoded, err)
	}
}

func TestChangeThatTheHistoryCannotShowStopsTheState(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]string{
		"zone operation":             `"zones":{"operation":"rename-zone","zone":{"id":"z"}}`,
		"setting operation":          `"settings":{"operation":"set-colour"}`,
		"operation on a token":       `"api_tokens":{"operation":"rename-token","token":{"id":"t"}}`,
		"operation on an update key": `"update_keys":{"operation":"rename-update-key","key":{"id":"k"}}`,
		"update key":                 `"update_keys":{"operation":"delete-update-key"}`,
		"action of an update":        `"update":{"key_id":"k","signature":"s","zone":"home.example","steps":[{"action":"rename","name":"home.example"}]}`,
		"operation on a session":     `"identity":{"operation":"rename-session","session":{"id":"s","hash":"1"}}`,
		"session":                    `"identity":{"operation":"create-session"}`,
		"operation on a network":     `"networks":{"operation":"rename-network","network":{"id":"n"}}`,
		"operation on a policy":      `"filtering":{"operation":"rename-policy","filtering_policy":{"id":"p"}}`,
		"operation on a virtual IP":  `"virtual_ips":{"operation":"rename-virtual-ip","virtual_ip":{"id":"v"}}`,
		"virtual IP":                 `"virtual_ips":{"operation":"delete-virtual-ip"}`,
		"network":                    `"networks":{"operation":"delete-network"}`,
		"client group":               `"networks":{"operation":"create-client-group"}`,
		"filtering policy":           `"filtering":{"operation":"delete-filtering-policy"}`,
		"blocklist":                  `"filtering":{"operation":"delete-blocklist"}`,
		"kind of change":             `"route":"api"`,
		"zone":                       `"zones":{"operation":"create-zone"}`,
		"record set":                 `"zones":{"operation":"create-record-set"}`,
		"upstream":                   `"settings":{"operation":"delete-upstream"}`,
		"forwarding rule":            `"settings":{"operation":"delete-forwarding-rule"}`,
		"operation on a node":        `"nodes":{"operation":"rename-node","node":{"id":"n"}}`,
		"node":                       `"nodes":{"operation":"remove-node"}`,
		"token":                      `"api_tokens":{"operation":"delete-token"}`,
	} {
		state := newState()
		data := []byte(`{"time":"2027-01-01T00:00:00Z",` + change + `}`)
		var entry logEntry
		if err := json.Unmarshal(data, &entry); err != nil {
			t.Fatal(err)
		}
		if store, change, err := entry.change(); err == nil && store != "" {
			known, err := state.store(store)
			if err != nil {
				t.Fatal(err)
			}
			if touched, err := known.Touches(change, entry.Time); err == nil {
				t.Errorf("without a known %s, the change touches %+v and gives no error", name, touched)
			}
		}
		state.Apply(&raft.Log{Index: 1, Data: data})
		if state.unreadable() == nil {
			t.Errorf("without a known %s, the state goes on", name)
		}
		if got := state.audit.Snapshot(); got.LastID != 0 {
			t.Errorf("without a known %s, the history is %+v", name, got)
		}
	}
	if _, err := newState().held(audit.Object{Kind: "lease", ID: "l"}); err == nil {
		t.Error("an unknown kind of object has a value")
	}
}

func TestOnlyAMissingObjectCountsAsNone(t *testing.T) {
	t.Parallel()
	if err := unlessNotFound(problem.New(problem.NotFound, "", "there is none")); err != nil {
		t.Errorf("a missing object gives %v", err)
	}
	for _, failed := range []error{errors.New("broken"), problem.New(problem.Conflict, "", "broken")} {
		if err := unlessNotFound(failed); err == nil || errors.As(err, new(*problem.Problem)) {
			t.Errorf("the failed lookup %#v gives %#v, want an error that is no refusal", failed, err)
		}
	}
}

func TestNodeWarnsWhenItsClockIsBehindTheHistory(t *testing.T) {
	t.Parallel()
	const warning = "the clock of this node is behind, or that of the node that made an earlier change was ahead"
	for _, test := range []struct {
		ahead time.Duration
		warns bool
	}{{30 * time.Second, false}, {2 * time.Minute, true}} {
		node := openReady(t, t.TempDir())
		defer node.Close()
		var logged bytes.Buffer
		node.log = slog.New(slog.NewTextHandler(&logged, nil))
		node.state.audit.Record(audit.Entry{Time: time.Now().Add(test.ahead)})
		if _, err := node.ChangeSettings(origin, settings.Change{Operation: settings.CreateUpstream, Upstream: &settings.Upstream{
			ID: "u", Name: "u", Address: "192.0.2.1",
		}}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(logged.String(), "level=WARN") && strings.Contains(logged.String(), warning); got != test.warns {
			t.Errorf("with an entry %s ahead, the log is %q; want a warning: %v", test.ahead, logged.String(), test.warns)
		}
	}
}
