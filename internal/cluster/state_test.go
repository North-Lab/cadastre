package cluster

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

var (
	writer = owners.Owner{Kind: owners.APIToken, Name: "tool"}
	origin = audit.Origin{Writer: writer, Route: audit.API}
)

func newState() *replicatedState {
	return newReplicatedState(events.NewStream(), slog.New(slog.DiscardHandler))
}

func newSecrets(t *testing.T, key byte) *sealed.Box {
	t.Helper()
	secrets, err := sealed.NewBox(bytes.Repeat([]byte{key}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return secrets
}

func open(t *testing.T, dataDir string, encryptionKey byte) *Node {
	t.Helper()
	node, err := Open(Options{DataDir: dataDir, ID: "node-1", Secrets: newSecrets(t, encryptionKey), Events: events.NewStream(), Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	return node
}

func openReady(t *testing.T, dataDir string) *Node {
	t.Helper()
	node := open(t, dataDir, 1)
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	return node
}

func loginEntry(index, term uint64, writer string) *raft.Log {
	return &raft.Log{Index: index, Term: term, Type: raft.LogCommand, Data: fmt.Appendf(nil, `{"login":{},"writer":{"kind":"api-token","name":%q},"route":"api","time":"2027-01-01T00:00:00Z"}`, writer)}
}

// openLogged opens a node with a version that reads formats up to the newest one, and also
// returns what it logs.
func openLogged(t *testing.T, dataDir string, newest int) (*Node, *safeBuffer) {
	t.Helper()
	logged := &safeBuffer{}
	node, err := Open(Options{DataDir: dataDir, ID: "node-1", Secrets: newSecrets(t, 1), Events: events.NewStream(), Log: slog.New(slog.NewTextHandler(logged, nil)), newest: newest})
	if err != nil {
		t.Fatal(err)
	}
	return node, logged
}

type safeBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// homeZone creates the zone that address adds to.
func homeZone() zones.Change {
	return zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}}
}

func address(id, name, value string) zones.Change {
	return zones.Change{Operation: zones.CreateRecordSet, RecordSet: &zones.RecordSet{
		ID: id, ZoneID: "z", Name: name, Type: "A", TTL: 60, Values: []string{value},
	}}
}

func TestZonesSurviveARaftSnapshotAndTheLogAfterIt(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	node := openReady(t, dataDir)
	change := func(c zones.Change) {
		t.Helper()
		if _, err := node.ChangeZones(origin, c); err != nil {
			t.Fatal(err)
		}
	}
	change(homeZone())
	change(address("1", "before.home.example", "192.0.2.1"))
	if _, err := node.ChangeTokens(origin, tokens.Change{Operation: tokens.CreateToken, Token: &tokens.Token{
		ID: "t", Name: "tool", Role: access.Admin, ExpiresAt: "2999-01-01T00:00:00Z", Hash: access.Hash("value"),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := node.raft.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	// Without the log that the snapshot covers, only the snapshot can bring it back.
	first, err := node.store.FirstIndex()
	if err != nil {
		t.Fatal(err)
	}
	covered := node.raft.AppliedIndex()
	change(address("2", "after.home.example", "192.0.2.2"))
	want := node.state.zones.Snapshot()
	if err := node.raft.Shutdown().Error(); err != nil {
		t.Fatal(err)
	}
	if err := node.store.DeleteRange(first, covered); err != nil {
		t.Fatal(err)
	}
	if err := node.store.Close(); err != nil {
		t.Fatal(err)
	}

	node = openReady(t, dataDir)
	defer node.Close()
	store, err := node.Zones()
	if err != nil {
		t.Fatal(err)
	}
	if got := node.state.zones.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Errorf("zones %+v, want %+v", got, want)
	}
	if _, ok := node.state.tokens.Authenticate("value", time.Now()); !ok {
		t.Error("the token is gone")
	}
	for _, name := range []wire.Name{"before.home.example.", "after.home.example."} {
		if got, _ := store.Lookup(wire.Query{Name: name, Type: wire.TypeA}); len(got.Answer) != 1 {
			t.Errorf("%s answers %+v", name, got)
		}
	}
}

func TestSnapshotWithAFaultReplacesNothing(t *testing.T) {
	t.Parallel()
	const (
		goodZones     = `[{"zone":{"id":"new","name":"new.example","soa":{"primary_server":"new.example","mailbox":"nobody.invalid"}}}]`
		badZones      = `[{"zone":{"id":"new","name":""}}]`
		goodSettings  = `{"upstreams":[{"id":"new","name":"new","address":"192.0.2.2"}]}`
		badSettings   = `{"upstreams":[{"id":"new","name":"new","address":"nowhere"}]}`
		goodTokens    = `[{"id":"new","name":"new","role":"admin","expires_at":"2027-01-31T00:00:00Z","hash":"2"}]`
		badTokens     = `[{"id":"new"}]`
		goodIdentity  = `{"provider":{"issuer":"https://new.example","client_id":"new","admin_groups":["a"]},"sessions":[{"id":"new","issuer":"https://new.example","subject":"u","client_id":"new","groups":["a"],"expires_at":"2027-01-31T00:00:00Z","hash":"2"}]}`
		badIdentity   = `{"provider":{"issuer":""}}`
		goodNetworks  = `{"networks":[{"id":"new","name":"new","address_range":"10.0.0.0/8"}],"client_groups":[{"id":"new","name":"new","filtering_policy_id":"new"}]}`
		badNetworks   = `{"client_groups":[{"id":"new","name":"new","network_ids":["none"]}]}`
		goodFiltering = `{"filtering_policies":[{"id":"new","name":"new","blocked_answer":"nxdomain"}]}`
		badFiltering  = `{"filtering_policies":[{"id":"new","name":"new"}]}`
		noPolicies    = `{}`
		goodKeys      = `{"keys":[{"id":"new","name":"new","algorithm":"hmac-sha256","zones":["new.example"],"sealed_secret":"2"}]}`
		goodVirtual   = `[{"id":"new","name":"new","address":"192.0.2.53","virtual_router_id":1,"take_back_after":1}]`
		badVirtual    = `[{"id":"new","name":"new"}]`
		badKeys       = `{"keys":[{"id":"new","name":"new","algorithm":"hmac-md5","zones":["new.example"],"sealed_secret":"2"}]}`
	)
	state := newState()
	for i, change := range []string{
		`{"zones":{"operation":"create-zone","zone":{"id":"old","name":"old.example","soa":{"primary_server":"old.example","mailbox":"nobody.invalid"}}}}`,
		`{"settings":{"operation":"create-upstream","upstream":{"id":"old","name":"old","address":"192.0.2.1"}}}`,
		`{"networks":{"operation":"create-network","network":{"id":"old","name":"old","address_range":"10.0.0.0/8"}}}`,
		`{"api_tokens":{"operation":"create-token","token":{"id":"old","name":"old","role":"admin","expires_at":"2027-01-31T00:00:00Z","hash":"1"}}}`,
		`{"update_keys":{"operation":"create-update-key","key":{"id":"old","name":"old","algorithm":"hmac-sha256","zones":["old.example"],"sealed_secret":"1"}}}`,
		`{"virtual_ips":{"operation":"create-virtual-ip","virtual_ip":{"id":"old","name":"old","address":"192.0.2.54","virtual_router_id":1,"take_back_after":1}}}`,
		`{"identity":{"operation":"create-provider","provider":{"issuer":"https://old.example","client_id":"old","admin_groups":["a"]}}}`,
	} {
		if applied := state.Apply(&raft.Log{Index: uint64(i + 1), Data: []byte(change)}).(result); applied.err != nil {
			t.Fatal(applied.err)
		}
	}
	restore := func(zones, settings, networks, filtering, tokens, updateKeys, identity, virtualIPs string) error {
		return state.Restore(io.NopCloser(strings.NewReader(`{"zones":` + zones + `,"settings":` + settings + `,"networks":` + networks + `,"filtering":` + filtering + `,"api_tokens":` + tokens + `,"update_keys":` + updateKeys + `,"identity":` + identity + `,"virtual_ips":` + virtualIPs + `}`)))
	}
	before := state.current()
	for name, err := range map[string]error{
		"settings":      restore(goodZones, badSettings, goodNetworks, goodFiltering, goodTokens, goodKeys, goodIdentity, goodVirtual),
		"zones":         restore(badZones, goodSettings, goodNetworks, goodFiltering, goodTokens, goodKeys, goodIdentity, goodVirtual),
		"tokens":        restore(goodZones, goodSettings, goodNetworks, goodFiltering, badTokens, goodKeys, goodIdentity, goodVirtual),
		"identity":      restore(goodZones, goodSettings, goodNetworks, goodFiltering, goodTokens, goodKeys, badIdentity, goodVirtual),
		"filtering":     restore(goodZones, goodSettings, goodNetworks, badFiltering, goodTokens, goodKeys, goodIdentity, goodVirtual),
		"networks":      restore(goodZones, goodSettings, badNetworks, goodFiltering, goodTokens, goodKeys, goodIdentity, goodVirtual),
		"client groups": restore(goodZones, goodSettings, goodNetworks, noPolicies, goodTokens, goodKeys, goodIdentity, goodVirtual),
		"virtual IPs":   restore(goodZones, goodSettings, goodNetworks, goodFiltering, goodTokens, goodKeys, goodIdentity, badVirtual),
		"update keys":   restore(goodZones, goodSettings, goodNetworks, goodFiltering, goodTokens, badKeys, goodIdentity, goodVirtual),
	} {
		if err == nil {
			t.Errorf("a snapshot with a fault in its %s was restored", name)
		}
	}
	if after := state.current(); !reflect.DeepEqual(after, before) {
		t.Errorf("the state is %+v, want %+v", after, before)
	}
	if err := restore(goodZones, goodSettings, goodNetworks, goodFiltering, goodTokens, goodKeys, goodIdentity, goodVirtual); err != nil {
		t.Fatal(err)
	}
	after := state.current()
	if len(after.Zones) != 1 || after.Zones[0].Zone.ID != "new" ||
		len(after.Settings.Upstreams) != 1 || after.Settings.Upstreams[0].ID != "new" ||
		len(after.Networks.Networks) != 1 || after.Networks.Networks[0].ID != "new" ||
		len(after.Filtering.Policies) != 1 || after.Filtering.Policies[0].ID != "new" ||
		len(after.VirtualIPs) != 1 || after.VirtualIPs[0].ID != "new" ||
		len(after.Tokens) != 1 || after.Tokens[0].ID != "new" ||
		len(after.UpdateKeys.Keys) != 1 || after.UpdateKeys.Keys[0].ID != "new" ||
		after.Identity.Provider == nil || after.Identity.Provider.ClientID != "new" || len(after.Identity.Sessions) != 1 {
		t.Errorf("a good snapshot left %+v", after)
	}
}

func TestSnapshotKeepsBlocklistsThatNoPolicyHas(t *testing.T) {
	t.Parallel()
	state, restored := newState(), newState()
	change := `{"filtering":{"operation":"create-blocklist","blocklist":{"id":"l","name":"ads","url":"https://lists.example/ads"}}}`
	if applied := state.Apply(&raft.Log{Index: 1, Data: []byte(change)}).(result); applied.err != nil {
		t.Fatal(applied.err)
	}
	written, err := json.Marshal(state.current())
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Restore(io.NopCloser(bytes.NewReader(written))); err != nil {
		t.Fatal(err)
	}
	if got := restored.filtering.Blocklists(); len(got) != 1 || got[0].URL != "https://lists.example/ads" {
		t.Errorf("%s restores the blocklists %+v", written, got)
	}
}

// The files in testdata are in the formats that nodes have written. A node must always
// be able to load what it accepted before, whatever an upgrade of the DNS
// library changes, so add to them and never regenerate them.
func TestStoredLogAndSnapshotStillLoad(t *testing.T) {
	t.Parallel()
	log, err := os.ReadFile("testdata/log.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile("testdata/snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	var want snapshot
	if err := json.Unmarshal(stored, &want); err != nil {
		t.Fatal(err)
	}

	for i, u := range want.Settings.Upstreams {
		// Versions that knew only plain DNS wrote no protocol.
		want.Settings.Upstreams[i].Protocol = cmp.Or(u.Protocol, wire.Plain)
	}

	replayed := replay(t, log)
	restored := newState()
	if err := restored.Restore(io.NopCloser(bytes.NewReader(stored))); err != nil {
		t.Fatal(err)
	}
	for from, state := range map[string]*replicatedState{"log": replayed, "snapshot": restored} {
		if got := state.zones.Snapshot(); !reflect.DeepEqual(got, want.Zones) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Zones)
		}
		if got := state.settings.Snapshot(); !reflect.DeepEqual(got, want.Settings) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Settings)
		}
		if got := state.networks.Snapshot(); !reflect.DeepEqual(got, want.Networks) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Networks)
		}
		if got := state.filtering.Snapshot(); !reflect.DeepEqual(got, want.Filtering) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Filtering)
		}
		checkStoredRules(t, from, state.filtering)
		checkStoredAnswers(t, from, state.zones, slices.Concat(firstAnswers, laterAnswers))
		if got := state.tokens.Snapshot(); !reflect.DeepEqual(got, want.Tokens) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Tokens)
		}
		checkStoredToken(t, from, state.tokens)
		if got := state.updateKeys.Snapshot(); !reflect.DeepEqual(got, want.UpdateKeys) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.UpdateKeys)
		}
		if got := state.identity.Snapshot(); !reflect.DeepEqual(got, want.Identity) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Identity)
		}
		checkStoredSession(t, from, state.identity)
		if got := state.audit.Snapshot(); len(got.Entries) == 0 || !reflect.DeepEqual(got, want.Audit) {
			encoded, _ := json.Marshal(got)
			t.Errorf("from the %s: %s, want %+v", from, encoded, want.Audit)
		}
	}
}

// replay applies a log with one entry on each line. An owner can have refused some.
func replay(t *testing.T, log []byte) *replicatedState {
	t.Helper()
	state := newState()
	for i, line := range bytes.Split(bytes.TrimSpace(log), []byte("\n")) {
		if applied := state.Apply(&raft.Log{Index: uint64(i + 1), Data: line}).(result); applied.err != nil && !errors.As(applied.err, new(*owners.RefusedError)) {
			t.Errorf("log entry %d: %v", i+1, applied.err)
		}
	}
	return state
}

// storedLists stands for what a node downloaded.
type storedLists struct{}

func (storedLists) Domains(id string) filtering.Domains {
	return map[string]filtering.Domains{"l1": {"other.": true}}[id]
}

func checkStoredRules(t *testing.T, from string, store filtering.Reader) {
	t.Helper()
	for client, want := range map[string][3]filtering.Verdict{
		"2001:db8::1":  {filtering.Blocked, filtering.Allowed, filtering.Blocked},
		"192.0.2.9":    {filtering.Blocked, filtering.Allowed, filtering.Blocked},
		"198.51.100.1": {filtering.Unlisted, filtering.Unlisted, filtering.Unlisted},
		"10.0.0.1":     {filtering.Blocked, filtering.Blocked, filtering.Blocked},
	} {
		rules := store.RulesFor(netip.MustParseAddr(client))
		if got := [3]filtering.Verdict{rules.Judge("x.ads.example.", storedLists{}), rules.Judge("good.ads.example.", storedLists{}), rules.Judge("other.", storedLists{})}; got != want {
			t.Errorf("from the %s, %s gets %v, want %v", from, client, got, want)
		}
	}
}

func checkStoredToken(t *testing.T, from string, store tokens.Reader) {
	t.Helper()
	const value = "cadastre_STOREDTOKENSTOREDTOKENST"
	expiry := time.Date(2027, 1, 30, 23, 0, 0, 500_000_000, time.UTC)
	if got, ok := store.Authenticate(value, expiry.Add(-time.Nanosecond)); !ok || got.Role != access.ReadOnly {
		t.Errorf("from the %s, the token gives %+v, %v", from, got, ok)
	}
	if _, ok := store.Authenticate(value, expiry); ok {
		t.Errorf("from the %s, the token works after its expiry", from)
	}
}

func applyEntry(t *testing.T, state *replicatedState, entry logEntry) error {
	t.Helper()
	encoded, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	return state.Apply(&raft.Log{Index: 1, Data: encoded}).(result).err
}

func TestObjectFromBeforeThereWereOwnersNeedsATakeover(t *testing.T) {
	t.Parallel()
	state := newState()
	apply := func(c zones.Change, from owners.Owner) error {
		t.Helper()
		return applyEntry(t, state, logEntry{Origin: audit.Origin{Writer: from}, Zones: &c})
	}
	old := owners.Owner{}
	if err := apply(homeZone(), old); err != nil {
		t.Fatal(err)
	}
	deletion := zones.Change{Operation: zones.DeleteZone, Zone: &zones.Zone{ID: "z"}}
	if err := apply(deletion, writer); err == nil || !strings.Contains(err.Error(), "belongs to nobody yet") {
		t.Errorf("deleting it without a takeover gave %v", err)
	}
	if err := apply(zones.Change{Operation: zones.TakeOverZone, Zone: &zones.Zone{ID: "z"}}, writer); err != nil {
		t.Fatal(err)
	}
	if err := apply(deletion, writer); err != nil {
		t.Errorf("after a takeover, deleting it gave %v", err)
	}
}

// The defaults have no owner either, but anyone may replace those.
func TestClientAccessFromBeforeThereWereOwnersNeedsATakeover(t *testing.T) {
	t.Parallel()
	set := func(operation settings.Operation, ranges string) settings.Change {
		return settings.Change{Operation: operation, ClientAccess: &settings.ClientAccess{AllowedRanges: []string{ranges}}}
	}
	for name, change := range map[string]settings.Change{
		"replacement": set(settings.ReplaceClientAccess, "198.51.100.0/24"),
		"reset":       {Operation: settings.ResetClientAccess},
	} {
		state := newState()
		apply := func(c settings.Change, from owners.Owner) error {
			t.Helper()
			return applyEntry(t, state, logEntry{Origin: audit.Origin{Writer: from}, Settings: &c})
		}
		if err := apply(set(settings.CreateClientAccess, "192.0.2.0/24"), owners.Owner{}); err != nil {
			t.Fatal(err)
		}
		before := state.settings.Snapshot()
		if err := apply(change, writer); err == nil || !strings.Contains(err.Error(), "belongs to nobody yet") {
			t.Errorf("a %s without a takeover gave %v", name, err)
		}
		if after := state.settings.Snapshot(); !reflect.DeepEqual(after, before) {
			t.Errorf("a refused %s left %+v, want %+v", name, after, before)
		}
		if err := apply(settings.Change{Operation: settings.TakeOverClientAccess}, writer); err != nil {
			t.Fatal(err)
		}
		if err := apply(change, writer); err != nil {
			t.Errorf("after a takeover, a %s gave %v", name, err)
		}
	}
}

// Nodes wrote these before there were settings, and one before there were tokens.
func TestSnapshotsOfOlderVersionsLoad(t *testing.T) {
	t.Parallel()
	for file, wantTokens := range map[string]int{"snapshot-zones.json": 0, "snapshot-zones-tokens.json": 1} {
		stored, err := os.ReadFile("testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		var want snapshot
		if err := json.Unmarshal(stored, &want); err != nil {
			t.Fatal(err)
		}
		state := newState()
		if err := state.Restore(io.NopCloser(bytes.NewReader(stored))); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if got := state.zones.Snapshot(); len(got) == 0 || !reflect.DeepEqual(got, want.Zones) {
			t.Errorf("%s: %+v, want %+v", file, got, want.Zones)
		}
		checkStoredAnswers(t, file, state.zones, firstAnswers)
		if got := state.settings.Upstreams(); len(got) != 0 {
			t.Errorf("%s: there are upstreams: %+v", file, got)
		}
		if got, defaults := state.settings.ClientAccess(), settings.NewStore().ClientAccess(); !reflect.DeepEqual(got, defaults) {
			t.Errorf("%s: client access is %+v, want the defaults", file, got)
		}
		if got := state.tokens.Tokens(); len(got) != wantTokens {
			t.Errorf("%s: %d tokens, want %d: %+v", file, len(got), wantTokens, got)
		}
		if got := state.identity.Snapshot(); got.Provider != nil || len(got.Sessions) != 0 {
			t.Errorf("%s: there is an identity provider or a session: %+v", file, got)
		}
	}
}

func TestOnlyTheOldestSessionMakesRoomForAnother(t *testing.T) {
	t.Parallel()
	store := newState().identity
	provider := identity.Provider{Issuer: "https://id.example.com", ClientID: "cadastre", AdminGroups: []string{"a"}}
	if _, err := store.Apply(replicated.By(writer), identity.Change{Operation: identity.CreateProvider, Provider: &provider}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	const oldest = 4
	for i := range 11 {
		hours := i + 2
		if i == oldest {
			hours = 1
		}
		value := fmt.Sprint(i)
		if _, err := store.Apply(replicated.By(writer), identity.Change{Operation: identity.CreateSession, At: now, Session: &identity.Session{
			ID: value, Issuer: provider.Issuer, ClientID: provider.ClientID, Subject: "u1", Groups: []string{"a"},
			ExpiresAt: now.Add(time.Duration(hours) * time.Hour), Hash: access.Hash(value),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 11 {
		if _, _, ok := store.Authenticate(fmt.Sprint(i), now); ok != (i != oldest) {
			t.Errorf("session %d works: %v", i, ok)
		}
	}
}

func checkStoredSession(t *testing.T, from string, store identity.Reader) {
	t.Helper()
	const value = "cadastre_session_STOREDSESSIONSTOREDSESSI"
	expiry := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	if got, role, ok := store.Authenticate(value, expiry.Add(-time.Nanosecond)); !ok || role != access.ReadOnly || got.Subject != "u1" {
		t.Errorf("from the %s, the session gives %+v, %s, %v", from, got, role, ok)
	}
	if _, _, ok := store.Authenticate(value, expiry); ok {
		t.Errorf("from the %s, the session works after its expiry", from)
	}
}

// A leader that lost its place in between knows nothing of what another one did. Entries
// from before there was a term in them always count.
func TestRemovalCountsOnlyInTheTermOfItsChecks(t *testing.T) {
	t.Parallel()
	authority, _, err := link.NewAuthority()
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		field string
		left  int
	}{"without a term": {``, 1}, "in its term": {`,"term":7`, 1}, "in a later term": {`,"term":6`, 2}} {
		state := newState()
		write := func(index uint64, change string) error {
			data := `{"writer":{"kind":"api-token","name":"tool"},"route":"api","time":"2027-01-01T00:00:00Z","nodes":` + change + `}`
			return state.Apply(&raft.Log{Index: index, Term: 7, Data: []byte(data)}).(result).err
		}
		certificate, _ := json.Marshal(authority)
		if err := errors.Join(
			write(1, `{"operation":"create-cluster-ca","node":{"id":"node-1"},"authority":{"certificate":`+string(certificate)+`,"sealed_key":"k"}}`),
			write(2, `{"operation":"create-join-token","join_token":{"id":"t","hash":"h","expires_at":"2027-01-02T00:00:00Z"}}`),
			write(3, `{"operation":"join-node","node":{"id":"node-2"},"join_token":{"hash":"h"}}`),
		); err != nil {
			t.Fatal(err)
		}
		recorded := len(state.current().Audit.Entries)
		err := write(4, `{"operation":"remove-node","node":{"id":"node-2"}`+test.field+`}`)
		if refused := errors.Is(err, nodes.ErrOtherTerm); refused != (test.left == 2) || !refused && err != nil {
			t.Errorf("%s: the removal gives %v", name, err)
		}
		if got := len(state.nodes.Roster().Nodes); got != test.left {
			t.Errorf("%s: %d nodes are left, want %d", name, got, test.left)
		}
		if got := len(state.current().Audit.Entries) - recorded; got != 2-test.left {
			t.Errorf("%s: the audit history has %d entries more", name, got)
		}
		if err := state.unreadable(); err != nil {
			t.Errorf("%s: the state stops with %v", name, err)
		}
	}
}
