package cluster

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/filtering"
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
	token := tokens.Token{ID: "t", Name: "dashboard", Role: access.Admin, ExpiresAt: "2999-01-01T00:00:00Z", Hash: hash}
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, change := range []tokens.Change{
		{Operation: tokens.CreateToken, Token: &token},
		{Operation: tokens.ReplaceToken, Token: &tokens.Token{ID: "t", Name: "renamed", Role: access.Admin, ExpiresAt: token.ExpiresAt}},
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

func TestEntriesWithAWrongTimeDoNotKeepOthersFromBeingRemoved(t *testing.T) {
	t.Parallel()
	state := newState()
	const day = 24 * time.Hour
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	createUpstreamAt(t, state, "ahead", start.Add(365*day))
	createUpstreamAt(t, state, "first", start)
	createUpstreamAt(t, state, "behind", start.Add(-365*day))
	createUpstreamAt(t, state, "second", start.Add(day))
	latest, _ := state.audit.Find(audit.Query{Limit: 2})
	if len(latest) != 2 || latest[0].Object.Name != "second" || latest[1].Object.Name != "first" {
		t.Errorf("the latest two entries are %+v, want those of the last changes that are not too old", latest)
	}
	older, more := state.audit.Find(audit.Query{Before: latest[1].ID})
	if len(older) != 1 || older[0].Object.Name != "ahead" || more {
		t.Errorf("the entries before them are %+v", older)
	}
	createUpstreamAt(t, state, "third", start.Add(91*day))
	if got, want := objectNames(state), []string{"ahead", "second", "third"}; !reflect.DeepEqual(got, want) {
		t.Errorf("after 91 days the entries are of %q, want %q", got, want)
	}
}

func TestRepeatedRefusalHasOneEntryAnHour(t *testing.T) {
	t.Parallel()
	state := newState()
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	createUpstreamAt(t, state, "a", start)
	createUpstreamAt(t, state, "b", start)
	client := "192.0.2.10"
	refuse := func(name, by string, operation settings.Operation, after time.Duration) {
		t.Helper()
		other := audit.Origin{Writer: writer, Route: audit.API, Client: client}
		other.Writer.Name = by
		err := applyEntry(t, state, logEntry{Origin: other, Time: start.Add(after), Settings: &settings.Change{
			Operation: operation, Upstream: &settings.Upstream{ID: name, Name: name, Address: "192.0.2.2"},
		}})
		if err == nil {
			t.Fatal("the change was accepted")
		}
	}
	require := func(when string, want int) {
		t.Helper()
		if got := len(state.audit.Snapshot().Entries) - 2; got != want {
			t.Errorf("%s there are %d refusals, want %d", when, got, want)
		}
	}
	for minute := range 60 {
		refuse("a", "other", settings.ReplaceUpstream, time.Duration(minute)*time.Minute)
	}
	require("within an hour", 1)
	refuse("a", "other", settings.DeleteUpstream, 59*time.Minute)
	refuse("b", "other", settings.ReplaceUpstream, 59*time.Minute)
	refuse("a", "another", settings.ReplaceUpstream, 59*time.Minute)
	require("after other refusals", 4)
	client = "203.0.113.5"
	refuse("a", "other", settings.ReplaceUpstream, 59*time.Minute)
	require("after one from another address", 5)
	client = "192.0.2.10"
	refuse("a", "other", settings.ReplaceUpstream, time.Hour)
	require("after an hour", 6)
}

func TestNewEntryStaysWhenAFullHistoryIsFromAClockThatWasAhead(t *testing.T) {
	t.Parallel()
	state := newState()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	limits := settings.Change{Operation: settings.CreateAuditRetention, AuditRetention: &settings.AuditRetention{MaxAgeDays: 90, MaxSizeMiB: 1}}
	if err := applyEntry(t, state, logEntry{Origin: origin, Time: now, Settings: &limits}); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		state.audit.Record(audit.Entry{Time: now.AddDate(0, 1, i), After: []byte(`"` + strings.Repeat("a", 100_000) + `"`)})
	}
	createUpstreamAt(t, state, "new", now)
	names := objectNames(state)
	if len(names) < 5 || len(names) > 12 || names[len(names)-1] != "new" {
		t.Errorf("the entries are of %q, want the new one last after some of the others", names)
	}
}

func TestHugeValueDoesNotPushOutTheHistory(t *testing.T) {
	t.Parallel()
	state := newState()
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	apply := func(entry logEntry) {
		t.Helper()
		entry.Origin, entry.Time = origin, at
		if err := applyEntry(t, state, entry); err != nil {
			t.Fatal(err)
		}
	}
	apply(logEntry{Settings: &settings.Change{Operation: settings.CreateAuditRetention, AuditRetention: &settings.AuditRetention{MaxAgeDays: 90, MaxSizeMiB: 1}}})
	apply(logEntry{Zones: &zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"}}}})
	padded := func(operation zones.Operation, issuer string) logEntry {
		return logEntry{Zones: &zones.Change{Operation: operation, RecordSet: &zones.RecordSet{
			ID: "r", ZoneID: "z", Name: "home.example", Type: "CAA", TTL: 60, Values: []string{"0 issue" + strings.Repeat(" ", 600_000) + issuer},
		}}}
	}
	apply(padded(zones.CreateRecordSet, `"a"`))
	apply(padded(zones.ReplaceRecordSet, `"b"`))
	entries := state.audit.Snapshot().Entries
	if len(entries) != 4 {
		t.Fatalf("there are %d entries, want 4", len(entries))
	}
	if last := entries[3]; !last.Omitted || last.Before != nil || last.After != nil || last.Action != "replace-record-set" {
		t.Errorf("the last entry is %+v, want one that says that its values are omitted", last)
	}
	if entries[1].Omitted {
		t.Error("a small entry says that its values are omitted")
	}
}

func TestPolicyWithoutBlocklistsHasNoneInItsEntry(t *testing.T) {
	t.Parallel()
	for _, none := range [][]string{nil, {}} {
		state := newState()
		change := filtering.Change{Operation: filtering.CreatePolicy, Policy: &filtering.Policy{ID: "p", Name: "p", BlockedAnswer: filtering.NXDOMAIN, BlocklistIDs: none}}
		if err := applyEntry(t, state, logEntry{Origin: origin, Time: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), Filtering: &change}); err != nil {
			t.Fatal(err)
		}
		entries := state.audit.Snapshot().Entries
		if len(entries) != 1 || !strings.Contains(string(entries[0].After), `"block":[]`) || strings.Contains(string(entries[0].After), "blocklist_ids") {
			t.Errorf("a policy with the blocklists %#v has the entries %+v, want one without blocklist_ids", none, entries)
		}
	}
}

func TestGeneratedRecordSetsHaveNoEntries(t *testing.T) {
	t.Parallel()
	state := newState()
	apply := func(c zones.Change) []audit.Entry {
		t.Helper()
		before := state.audit.Snapshot().LastID
		if err := applyEntry(t, state, logEntry{Origin: origin, Time: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), Zones: &c}); err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(state.audit.Snapshot().Entries, func(e audit.Entry) bool { return e.ID <= before })
	}
	zone := func(operation zones.Operation, id, name string) zones.Change {
		return zones.Change{Operation: operation, Zone: &zones.Zone{ID: id, Name: name, SOA: zones.SOA{PrimaryServer: name, Mailbox: "nobody.invalid"}}}
	}
	apply(zone(zones.CreateZone, "z", "home.example"))
	apply(zone(zones.CreateZone, "r", "2.0.192.in-addr.arpa"))
	withReverse := address("a", "www.home.example", "192.0.2.1")
	for _, wanted := range []bool{false, true} {
		withReverse.RecordSet.ReverseRecords = wanted
		entries := apply(withReverse)
		withReverse.Operation = zones.ReplaceRecordSet
		if want := fmt.Sprintf(`"reverse_records":%v`, wanted); len(entries) != 1 || entries[0].Object.ID != "a" || !strings.Contains(string(entries[0].After), want) {
			t.Errorf("an address record set has the entries %+v, want one with %s", entries, want)
		}
	}
	if sets, err := state.zones.RecordSets("r"); err != nil || len(sets) != 1 || !sets[0].Generated {
		t.Fatalf("the reverse zone has %+v, %v", sets, err)
	}
	if entries := apply(zone(zones.DeleteZone, "r", "2.0.192.in-addr.arpa")); len(entries) != 1 || entries[0].Object.Kind != audit.Zone {
		t.Errorf("deleting the reverse zone made the entries %+v, want only one for the zone", entries)
	}
}
