package cluster

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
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
	access := func(operation settings.Operation, ranges string) logEntry {
		return logEntry{Settings: &settings.Change{Operation: operation, ClientAccess: &settings.ClientAccess{AllowedRanges: []string{ranges}}}}
	}
	retention := func(operation settings.Operation, days int) logEntry {
		return logEntry{Settings: &settings.Change{Operation: operation, AuditRetention: &settings.AuditRetention{MaxAgeDays: days, MaxSizeMiB: 1}}}
	}
	apiToken := func(operation tokens.Operation, role tokens.Role) logEntry {
		return logEntry{Tokens: &tokens.Change{Operation: operation, Token: &tokens.Token{
			ID: "t", Name: "t", Role: role, ExpiresAt: "2999-01-01T00:00:00Z", Hash: "1",
		}}}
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
		{other, upstream(settings.TakeOverUpstream, "192.0.2.2"), audit.Upstream},
		{other, upstream(settings.DeleteUpstream, "192.0.2.2"), audit.Upstream},
		{origin, access(settings.CreateClientAccess, "192.0.2.0/24"), audit.ClientAccess},
		{origin, access(settings.ReplaceClientAccess, "198.51.100.0/24"), audit.ClientAccess},
		{other, access(settings.TakeOverClientAccess, "198.51.100.0/24"), audit.ClientAccess},
		{other, access(settings.ResetClientAccess, "198.51.100.0/24"), audit.ClientAccess},
		{origin, retention(settings.CreateAuditRetention, 1), audit.AuditRetention},
		{origin, retention(settings.ReplaceAuditRetention, 2), audit.AuditRetention},
		{other, retention(settings.TakeOverAuditRetention, 2), audit.AuditRetention},
		{other, retention(settings.ResetAuditRetention, 2), audit.AuditRetention},
		{origin, apiToken(tokens.CreateToken, tokens.Admin), audit.APIToken},
		{origin, apiToken(tokens.ReplaceToken, tokens.ReadOnly), audit.APIToken},
		{other, apiToken(tokens.TakeOverToken, tokens.ReadOnly), audit.APIToken},
		{other, apiToken(tokens.DeleteToken, tokens.ReadOnly), audit.APIToken},
	} {
		action := step.entry.action()
		covered[action] = true
		step.entry.Origin, step.entry.Time = step.from, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		before := state.audit.Snapshot().LastID
		if err := applyEntry(t, state, step.entry); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		entries := state.audit.Snapshot().Entries
		if len(entries) == 0 || entries[len(entries)-1].ID != before+1 {
			t.Fatalf("%s made no entry", action)
		}
		if last := entries[len(entries)-1]; last.Action != action || last.Object.Kind != step.kind || last.Refused != "" || last.Before == nil && last.After == nil {
			t.Errorf("%s made the entry %+v", action, last)
		}
	}
	for _, operation := range slices.Concat(operationsIn(t, "../zones"), operationsIn(t, "../settings"), operationsIn(t, "../tokens")) {
		if !covered[operation] {
			t.Errorf("this test does not run %s", operation)
		}
	}
}

func TestChangeThatTheHistoryCannotShowStopsTheState(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]string{
		"zone operation":       `"zones":{"operation":"rename-zone","zone":{"id":"z"}}`,
		"setting operation":    `"settings":{"operation":"set-colour"}`,
		"operation on a token": `"api_tokens":{"operation":"rename-token","token":{"id":"t"}}`,
		"kind of change":       `"route":"api"`,
		"zone":                 `"zones":{"operation":"create-zone"}`,
		"record set":           `"zones":{"operation":"create-record-set"}`,
		"upstream":             `"settings":{"operation":"delete-upstream"}`,
		"token":                `"api_tokens":{"operation":"delete-token"}`,
	} {
		state := newState()
		state.Apply(&raft.Log{Index: 1, Data: []byte(`{"time":"2027-01-01T00:00:00Z",` + change + `}`)})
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
