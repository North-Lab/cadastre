package cluster

import (
	"encoding/json"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/zones"
)

func createUpstreamAt(t *testing.T, state *replicatedState, name string, at time.Time) {
	t.Helper()
	if err := applyEntry(t, state, logEntry{Origin: origin, Time: at, Settings: &settings.Change{
		Operation: settings.CreateUpstream, Upstream: &settings.Upstream{ID: name, Name: name, Address: "192.0.2.1"},
	}}); err != nil {
		t.Fatal(err)
	}
}

func objectNames(state *replicatedState) (names []string) {
	for _, entry := range state.audit.Snapshot().Entries {
		names = append(names, entry.Object.Name)
	}
	return names
}

func TestEntriesAreRemovedAfterTheirAge(t *testing.T) {
	t.Parallel()
	state := newState()
	const day = 24 * time.Hour
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	createUpstreamAt(t, state, "first", start)
	createUpstreamAt(t, state, "second", start.Add(day))
	createUpstreamAt(t, state, "third", start.Add(90*day))
	if got, want := objectNames(state), []string{"first", "second", "third"}; !reflect.DeepEqual(got, want) {
		t.Errorf("after 90 days the entries are of %q, want %q", got, want)
	}
	createUpstreamAt(t, state, "fourth", start.Add(90*day+time.Second))
	if got, want := objectNames(state), []string{"second", "third", "fourth"}; !reflect.DeepEqual(got, want) {
		t.Errorf("after more than 90 days the entries are of %q, want %q", got, want)
	}

	if err := applyEntry(t, state, logEntry{Origin: origin, Time: start.Add(91*day + time.Second), Settings: &settings.Change{
		Operation: settings.ReplaceAuditRetention, AuditRetention: &settings.AuditRetention{MaxAgeDays: 1, MaxSizeMiB: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	entries := state.audit.Snapshot().Entries
	if len(entries) != 2 || entries[0].Object.Name != "fourth" || entries[1].Object.Kind != audit.AuditRetention || entries[1].ID != 5 {
		t.Errorf("after a lower limit the entries are %+v", entries)
	}
}

// Nothing removes an entry while nothing changes, so a read must hide it.
func TestEntryThatIsTooOldIsNotRead(t *testing.T) {
	t.Parallel()
	node := openReady(t, t.TempDir())
	defer node.Close()
	const day = 24 * time.Hour
	for name, age := range map[string]time.Duration{"old": 91 * day, "recent": 89 * day} {
		node.state.audit.Record(audit.Entry{Time: time.Now().Add(-age), Object: audit.Object{Name: name}})
	}
	entries, more, err := node.AuditHistory(audit.Query{})
	if err != nil || more || len(entries) != 1 || entries[0].Object.Name != "recent" {
		t.Errorf("got %+v, %v, %v, want only the recent entry", entries, more, err)
	}
}

func TestChangeFromBeforeThereWasAnAuditHistoryHasNoEntry(t *testing.T) {
	t.Parallel()
	state := newState()
	createUpstreamAt(t, state, "old", time.Time{})
	if got := state.audit.Snapshot().Entries; len(got) != 0 {
		t.Errorf("the entries are %+v", got)
	}
}

func TestHistoryNeverHoldsTheHashOfAToken(t *testing.T) {
	t.Parallel()
	state := newState()
	const hash = "0123456789abcdef"
	token := tokens.Token{ID: "t", Name: "dashboard", Role: tokens.Admin, ExpiresAt: "2999-01-01T00:00:00Z", Hash: hash}
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, change := range []tokens.Change{
		{Operation: tokens.CreateToken, Token: &token},
		{Operation: tokens.ReplaceToken, Token: &tokens.Token{ID: "t", Name: "renamed", Role: tokens.Admin, ExpiresAt: token.ExpiresAt}},
		{Operation: tokens.DeleteToken, Token: &tokens.Token{ID: "t"}},
	} {
		if err := applyEntry(t, state, logEntry{Origin: origin, Time: at, Tokens: &change}); err != nil {
			t.Fatal(err)
		}
	}
	encoded, err := json.Marshal(state.audit.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if got := state.audit.Snapshot().Entries; len(got) != 3 || strings.Contains(string(encoded), hash) {
		t.Errorf("the history is %s, want three entries without the hash", encoded)
	}
}

// A node that loads a snapshot must go on exactly like one that applied the log.
func TestHistoryGoesOnTheSameAfterASnapshot(t *testing.T) {
	t.Parallel()
	applied, restored := newState(), newState()
	at := time.Date(2027, 1, 1, 0, 0, 0, 123, time.UTC)
	limits := settings.Change{Operation: settings.CreateAuditRetention, AuditRetention: &settings.AuditRetention{MaxAgeDays: 1, MaxSizeMiB: 1}}
	if err := applyEntry(t, applied, logEntry{Origin: origin, Time: at, Settings: &limits}); err != nil {
		t.Fatal(err)
	}
	zone := zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"}}}
	if err := applyEntry(t, applied, logEntry{Origin: origin, Time: at, Zones: &zone}); err != nil {
		t.Fatal(err)
	}
	add := func(state *replicatedState, number int) {
		t.Helper()
		id := strings.Repeat("a", number+1)
		change := zones.Change{Operation: zones.CreateRecordSet, RecordSet: &zones.RecordSet{
			ID: id, ZoneID: "z", Name: id + ".home.example", Type: "TXT", TTL: 60, Values: []string{`"` + strings.Repeat("<&\\\"", 12_000) + `"`},
		}}
		if err := applyEntry(t, state, logEntry{Origin: origin, Time: at, Zones: &change}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 10 {
		add(applied, i)
	}
	saved, err := applied.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Restore(io.NopCloser(strings.NewReader(string(encoded)))); err != nil {
		t.Fatal(err)
	}
	for i := 10; i < 25; i++ {
		add(applied, i)
		add(restored, i)
		if got, want := restored.audit.Snapshot(), applied.audit.Snapshot(); !reflect.DeepEqual(got, want) {
			t.Fatalf("after change %d the histories have %d and %d entries", i, len(got.Entries), len(want.Entries))
		}
	}
	if first := applied.audit.Snapshot().Entries[0].ID; first == 1 {
		t.Error("no entry was removed")
	}
}

func TestSnapshotFromBeforeThereWasAnAuditHistoryLoads(t *testing.T) {
	t.Parallel()
	stored, err := os.ReadFile("testdata/snapshot-owners.json")
	if err != nil {
		t.Fatal(err)
	}
	state := newState()
	if err := state.Restore(io.NopCloser(strings.NewReader(string(stored)))); err != nil {
		t.Fatal(err)
	}
	if got := state.audit.Snapshot(); got.LastID != 0 || len(got.Entries) != 0 {
		t.Errorf("the history is %+v", got)
	}
	if got, want := state.settings.AuditRetention(), settings.NewStore().AuditRetention(); got != want {
		t.Errorf("audit retention is %+v, want the defaults %+v", got, want)
	}
	if got := state.settings.Upstreams(); len(got) != 2 {
		t.Errorf("the upstreams are %+v", got)
	}
}
