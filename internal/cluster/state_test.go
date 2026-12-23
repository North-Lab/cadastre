package cluster

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

func newState() *replicatedState {
	return &replicatedState{zones: zones.NewStore(), tokens: tokens.NewStore(), identity: identity.NewStore(), log: slog.New(slog.DiscardHandler)}
}

func openReady(t *testing.T, dataDir string) *Node {
	t.Helper()
	node, err := Open(dataDir, "node-1", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	return node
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
		if _, err := node.ChangeZones(c); err != nil {
			t.Fatal(err)
		}
	}
	change(zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
		ID: "z", Name: "home.example", SOA: zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"},
	}})
	change(address("1", "before.home.example", "192.0.2.1"))
	if _, err := node.ChangeTokens(tokens.Change{Operation: tokens.CreateToken, Token: &tokens.Token{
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

// The files in testdata are in the format of the first version. A node must always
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

	replayed := newState()
	for i, line := range bytes.Split(bytes.TrimSpace(log), []byte("\n")) {
		if applied := replayed.Apply(&raft.Log{Index: uint64(i + 1), Data: line}).(result); applied.err != nil {
			t.Errorf("log entry %d: %v", i+1, applied.err)
		}
	}
	restored := newState()
	if err := restored.Restore(io.NopCloser(bytes.NewReader(stored))); err != nil {
		t.Fatal(err)
	}
	for from, state := range map[string]*replicatedState{"log": replayed, "snapshot": restored} {
		if got := state.zones.Snapshot(); !reflect.DeepEqual(got, want.Zones) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Zones)
		}
		checkStoredAnswers(t, from, state.zones)
		if got := state.tokens.Snapshot(); !reflect.DeepEqual(got, want.Tokens) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Tokens)
		}
		checkStoredToken(t, from, state.tokens)
		if got := state.identity.Snapshot(); !reflect.DeepEqual(got, want.Identity) {
			t.Errorf("from the %s: %+v, want %+v", from, got, want.Identity)
		}
		checkStoredSession(t, from, state.identity)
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

// A snapshot from before there were tokens has none.
func TestSnapshotWithoutTokensLoads(t *testing.T) {
	t.Parallel()
	state := newState()
	if err := state.Restore(io.NopCloser(strings.NewReader(`{"zones":[]}`))); err != nil {
		t.Fatal(err)
	}
	if got := state.tokens.Tokens(); len(got) != 0 {
		t.Errorf("there are tokens: %+v", got)
	}
}

func TestSnapshotWithAFaultChangesNothing(t *testing.T) {
	t.Parallel()
	state := newState()
	const zone = `{"zone":{"id":"z","name":"home.example","soa":{"primary_server":"home.example","mailbox":"nobody.invalid"},"serial":1},"record_sets":[]}`
	const token = `{"id":"t","name":"tool","role":"admin","expires_at":"2027-01-31T00:00:00Z","hash":"01"}`
	for fault, rest := range map[string]string{
		"token":             `"api_tokens":[{"id":"t"}]`,
		"identity provider": `"api_tokens":[` + token + `],"identity":{"provider":{"issuer":""}}`,
	} {
		if err := state.Restore(io.NopCloser(strings.NewReader(`{"zones":[` + zone + `],` + rest + `}`))); err == nil {
			t.Errorf("a snapshot with an invalid %s was restored", fault)
		}
		if got := len(state.zones.Zones()) + len(state.tokens.Tokens()); got != 0 {
			t.Errorf("after an invalid %s there are %d zones and tokens", fault, got)
		}
	}
}

func TestOnlyTheOldestSessionMakesRoomForAnother(t *testing.T) {
	t.Parallel()
	store := newState().identity
	provider := identity.Provider{Issuer: "https://id.example.com", ClientID: "cadastre", AdminGroups: []string{"a"}}
	if _, err := store.Apply(identity.Change{Operation: identity.CreateProvider, Provider: &provider}); err != nil {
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
		if _, err := store.Apply(identity.Change{Operation: identity.CreateSession, At: now, Session: &identity.Session{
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
