package test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func takeSnapshot(t *testing.T, node *harness.Node) (file string) {
	t.Helper()
	response, err := node.AdminClient().TakeSnapshotWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON201 == nil {
		t.Fatalf("taking a snapshot answered %s: %s", response.Status(), response.Body)
	}
	return filepath.Join(node.Config.Path("snapshots"), response.JSON201.Name)
}

func listSnapshots(t *testing.T, node *harness.Node) client.SnapshotList {
	t.Helper()
	response, err := node.AdminClient().ListSnapshotsWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("listing snapshots answered %s: %s", response.Status(), response.Body)
	}
	return *response.JSON200
}

func snapshotSchedule(t *testing.T, node *harness.Node) client.SnapshotSchedule {
	t.Helper()
	response, err := node.AdminClient().GetSnapshotScheduleWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("reading the snapshot schedule answered %s: %s", response.Status(), response.Body)
	}
	return *response.JSON200
}

func withSnapshots(config *harness.Config) *harness.Config {
	config.Set("snapshots.directory", config.Path("snapshots"))
	return config
}

func restoreSnapshot(t *testing.T, config *harness.Config, file string) harness.Result {
	t.Helper()
	return harness.Run(t, "", "restore", "-bootstrap", config.Write(t), file)
}

func mustRestore(t *testing.T, config *harness.Config, file string) {
	t.Helper()
	if result := restoreSnapshot(t, config, file); result.Code != 0 {
		t.Fatalf("restoring exited with %d: %s", result.Code, result.Stderr)
	}
}

var serialNumber = regexp.MustCompile(`"serial":\d+,?`)

func serialOf(t *testing.T, node *harness.Node, zoneID string) int64 {
	t.Helper()
	response, err := node.AdminClient().GetZoneWithResponse(t.Context(), zoneID)
	if err != nil || response.JSON200 == nil {
		t.Fatalf("reading a zone: %v, %s", err, response.Body)
	}
	return int64(response.JSON200.Serial)
}

// everything is what the API shows of the replicated state, except the nodes and the
// serial numbers, which a restored cluster raises. It needs a
// token, because a login of the emergency admin after a start has an audit entry.
func everything(t *testing.T, node *harness.Node, token, zoneID string) map[string]string {
	t.Helper()
	shown := map[string]string{}
	for _, path := range []string{
		"zones", "zones/" + zoneID + "/record-sets", "upstreams", "forwarding-rules", "stale-answers", "client-access", "audit-retention", "query-log",
		"snapshot-schedule", "networks", "client-groups", "filtering-policies", "default-filtering-policy", "blocklists", "api-tokens", "update-keys", "identity-provider",
		"virtual-ips", "audit-history?limit=1000",
	} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, node.URL()+"/v1/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := node.HTTPClient().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		var content bytes.Buffer
		content.ReadFrom(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("reading %s answered %s: %s", path, response.Status, content.String())
		}
		shown[path] = serialNumber.ReplaceAllString(content.String(), "")
	}
	return shown
}

// setEverythingElse gives each other object and setting that a snapshot must hold a value
// that a new node does not have.
func setEverythingElse(t *testing.T, node *harness.Node, provider *harness.IdentityProvider) {
	t.Helper()
	ctx, admin := t.Context(), node.AdminClient()
	createRule(t, node, "corp.example", createUpstream(t, node, "lab", "192.0.2.53"))
	list := createBlocklist(t, node, "ads", "https://lists.invalid/ads")
	policy := createPolicy(t, node, client.FilteringPolicySettings{Name: "strict", Block: &[]string{"ads.example"}, BlocklistIds: &[]string{list.Id}})
	createGroup(t, node, client.ClientGroupSettings{Name: "tv", AddressRanges: &[]string{"192.0.2.7/32"}, FilteringPolicyId: &policy.Id})
	setDefaultPolicy(t, node, policy.Id)
	requireStatus(t, "setting stale answers", http.StatusCreated, "")(admin.CreateStaleAnswersWithResponse(ctx, client.StaleAnswersSettings{MaxAge: 60}))
	requireStatus(t, "setting client access", http.StatusCreated, "")(admin.CreateClientAccessWithResponse(ctx, client.ClientAccessSettings{AllowedRanges: []string{"127.0.0.0/8", "192.0.2.0/24"}}))
	requireStatus(t, "setting the query log", http.StatusCreated, "")(admin.CreateQueryLogWithResponse(ctx, client.QueryLogSettings{Enabled: true}))
	requireStatus(t, "setting the identity provider", http.StatusCreated, "")(admin.CreateIdentityProviderWithResponse(ctx, mapping(provider)))
	requireStatus(t, "creating a virtual IP", http.StatusCreated, "")(admin.CreateVirtualIpWithResponse(ctx, client.VirtualIPSettings{Name: "lan", Address: "192.0.2.54", VirtualRouterId: 53}))
}

func TestRestoredClusterHasEverythingAndKeepsTheOldNodesOut(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	provider := harness.NewIdentityProvider(t)
	oldConfig := withSnapshots(harness.NewClusterConfig(t, "node-1"))
	oldConfig.Env = provider.Trust()
	old := []*harness.Node{harness.Start(t, oldConfig)}
	old = append(old, harness.StartJoined(t, harness.NewClusterConfig(t, "node-2"), old[0]))
	token := createToken(t, old[0], "opentofu", "admin", inAnHour())
	tofu := old[0].Client(harness.WithToken(token.Value))
	created, err := tofu.CreateZoneWithResponse(ctx, client.ZoneSettings{Name: "home.example"})
	if err != nil || created.JSON201 == nil {
		t.Fatalf("creating a zone: %v", err)
	}
	zone := created.JSON201.Id
	createRecordSet(t, old[0], zone, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	_, external := createUpdateKey(t, old[0], client.NewUpdateKey{Name: "external-dns", Zones: []string{"home.example"}})
	external.update(t, old[0], "an update", updateOf("home.example.", addA("app.home.example.", 9)), codeSuccess)
	requireStatus(t, "creating a network", http.StatusCreated, "")(tofu.CreateNetworkWithResponse(ctx, client.NetworkSettings{Name: "lan", AddressRange: "192.0.2.0/24"}))
	requireStatus(t, "setting the schedule", http.StatusCreated, "")(tofu.CreateSnapshotScheduleWithResponse(ctx, client.SnapshotScheduleSettings{IntervalHours: 0, Keep: 3}))
	requireStatus(t, "setting audit retention", http.StatusCreated, "")(tofu.CreateAuditRetentionWithResponse(ctx, client.AuditRetentionSettings{MaxAgeDays: 30, MaxSizeMib: 8}))
	setEverythingElse(t, old[0], provider)
	leftover := old[0].NewJoinToken().Value

	file := takeSnapshot(t, old[0])
	want := everything(t, old[0], token.Value, zone)
	createRecordSet(t, old[0], zone, recordSet("later.home.example", "A", 60, "192.0.2.2"))
	discarded := serialOf(t, old[0], zone)
	old[0].Stop()
	old[1].Kill()

	// It takes the place of the old node, at the same address.
	config := harness.NewClusterConfig(t, "node-1")
	config.Set("cluster.address", old[0].ClusterAddress)
	config.Env = provider.Trust()
	mustRestore(t, config, file)
	restored := harness.Start(t, config)
	if got := everything(t, restored, token.Value, zone); !reflect.DeepEqual(got, want) {
		for path := range want {
			if got[path] != want[path] {
				t.Errorf("%s is\n%s\nwant\n%s", path, got[path], want[path])
			}
		}
	}
	if got := serialOf(t, restored, zone); got <= discarded {
		t.Errorf("the zone has the serial number %d, which servers with a copy of the discarded one, %d, take for older", got, discarded)
	}
	for name, count := range map[string]int{"www.home.example.": 1, "app.home.example.": 1, "later.home.example.": 0} {
		if got := askNode(t, restored, clientQuery{name: name}).Answers; len(got) != count {
			t.Errorf("the restored node answers %q for %s", show(got), name)
		}
	}
	external.update(t, restored, "an update with the old key", updateOf("home.example.", addA("new.home.example.", 10)), codeSuccess)
	if code := statusCodeWith(t, restored, token.Value); code != http.StatusOK {
		t.Errorf("the old API token got %d", code)
	}
	if got := listNodes(t, restored); len(got) != 1 || got[0].Id != "node-1" {
		t.Errorf("the nodes are %s", describe(got))
	}

	if result := harness.RunJoin(t, harness.NewClusterConfig(t, "node-3"), restored, leftover); result.Code == 0 {
		t.Error("a node joined with a token of the old cluster")
	}
	second := harness.StartJoined(t, harness.NewClusterConfig(t, "node-2"), restored)
	createRecordSet(t, second, zone, recordSet("joined.home.example", "A", 60, "192.0.2.3"))
	if result := harness.RunJoin(t, harness.NewClusterConfig(t, "node-3"), restored, leftover); result.Code == 0 || !strings.Contains(result.Stderr, "not of the cluster") {
		t.Errorf("joining with a token of the old cluster exited with %d: %s", result.Code, result.Stderr)
	}

	old[1].StartUnready()
	// It finds the restored node at the address of its old leader.
	old[1].RequireLogged("unknown authority")
	if got := listNodes(t, restored); len(got) != 2 {
		t.Errorf("with a node of the old cluster running, the nodes are %s", describe(got))
	}
	createRecordSet(t, restored, zone, recordSet("undisturbed.home.example", "A", 60, "192.0.2.4"))
	restored.Restart()
	if got := askNode(t, restored, clientQuery{name: "undisturbed.home.example."}).Answers; len(got) != 1 {
		t.Errorf("after a restart the restored node answers %q", show(got))
	}
}

// resealed changes a snapshot and gives it the checksum that fits, as a node would that
// writes such snapshots.
func resealed(t *testing.T, content []byte, old, new string) []byte {
	t.Helper()
	summed := content[:bytes.LastIndex(content, []byte("sha256:"))]
	if !bytes.Contains(summed, []byte(old)) {
		t.Fatalf("the snapshot has no %q", old)
	}
	summed = bytes.Replace(summed, []byte(old), []byte(new), 1)
	return fmt.Appendf(nil, "%ssha256:%x\n", summed, sha256.Sum256(summed))
}

func TestSnapshotFromANewerVersionInAKnownFormIsRestored(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, withSnapshots(harness.NewConfig(t)))
	createZone(t, node, client.ZoneSettings{Name: "home.example"})
	content, err := os.ReadFile(takeSnapshot(t, node))
	if err != nil {
		t.Fatal(err)
	}
	config := harness.NewConfig(t)
	config.WriteFile(t, "a.snapshot", string(resealed(t, content, `"version":"`, `"version":"v999.0.0 `)))
	mustRestore(t, config, config.Path("a.snapshot"))
}

// useOtherKey gives the node an encryption key that is not the one of a new config.
func useOtherKey(t *testing.T, config *harness.Config) {
	t.Helper()
	config.WriteFile(t, "encryption.key", "CAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAg=\n")
}

func TestSnapshotThatCannotBeRestoredChangesNothing(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, withSnapshots(harness.NewConfig(t)))
	createUpdateKey(t, node, client.NewUpdateKey{Name: "external-dns", Zones: []string{"home.example"}, Secret: testSecret(3)})
	file := takeSnapshot(t, node)
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	requireNowhere(t, node.Config.Path("snapshots"), bytes.Repeat([]byte{3}, 32), []byte(testSecret(3)))

	replace := func(old, new string) []byte {
		if !bytes.Contains(good, []byte(old)) {
			t.Fatalf("the snapshot has no %q", old)
		}
		return bytes.Replace(good, []byte(old), []byte(new), 1)
	}
	for name, test := range map[string]struct {
		content []byte
		change  func(*testing.T, *harness.Config)
		reason  string
		hint    string
	}{
		"changed":           {content: replace("external-dns", "external-dnt"), reason: "damaged"},
		"cut short":         {content: good[:len(good)/2], reason: "damaged"},
		"without its end":   {content: good[:len(good)-1], reason: "damaged"},
		"with more":         {content: append(slices.Clone(good), '\n'), reason: "damaged"},
		"empty":             {content: []byte{}, reason: "not a snapshot"},
		"another file":      {content: []byte("[node]\nid = 1\n"), reason: "not a snapshot"},
		"of a newer format": {content: replace(`{"cadastre_snapshot":1,"version":"`, `{"cadastre_snapshot":2,"colour":"red","version":"v9 `), reason: "from a newer version of Cadastre, v9 "},
		"with a field of a newer version": {
			content: resealed(t, resealed(t, good, `"version":"`, `"version":"v9 `), "\n{", "\n"+`{"future":true,`),
			reason:  "this version of Cadastre cannot read it", hint: "Cadastre v9 ",
		},
		"with another key": {content: good, change: useOtherKey, reason: "needs the encryption key of the cluster that it is from"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			config := harness.NewConfig(t)
			if test.change != nil {
				test.change(t, config)
			}
			config.WriteFile(t, "a.snapshot", string(test.content))
			result := restoreSnapshot(t, config, config.Path("a.snapshot"))
			if result.Code != 1 || !strings.Contains(result.Stderr, test.reason) || !strings.Contains(result.Stderr, test.hint) {
				t.Errorf("exit code %d, want 1, %q and %q: %s", result.Code, test.reason, test.hint, result.Stderr)
			}
			if _, err := os.Stat(config.Path("data")); !os.IsNotExist(err) {
				t.Errorf("there is a data directory: %v", err)
			}
		})
	}

	node.Stop()
	if result := restoreSnapshot(t, node.Config, file); result.Code != 1 || !strings.Contains(result.Stderr, "data_dir") || !strings.Contains(result.Stderr, "already holds a node") {
		t.Errorf("restoring over a node exited with %d: %s", result.Code, result.Stderr)
	}
	harness.Start(t, node.Config)
}

func TestSnapshotWithoutSecretsTakesAnyEncryptionKey(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, withSnapshots(harness.NewClusterConfig(t, "node-1")))
	// It makes a certificate authority, whose key is a secret that stays behind.
	node.NewJoinToken()
	config := harness.NewClusterConfig(t, "node-1")
	useOtherKey(t, config)
	mustRestore(t, config, takeSnapshot(t, node))
	second := harness.NewClusterConfig(t, "node-2")
	useOtherKey(t, second)
	harness.StartJoined(t, second, harness.Start(t, config))
}

func kinds(list client.SnapshotList) (found []string) {
	for _, s := range list.Snapshots {
		found = append(found, s.Kind)
	}
	return found
}

func TestScheduledSnapshotsReplaceTheOldestOnes(t *testing.T) {
	t.Parallel()
	config := withSnapshots(harness.NewConfig(t))
	if err := os.Mkdir(config.Path("snapshots"), 0o700); err != nil {
		t.Fatal(err)
	}
	for day := range 9 {
		config.WriteFile(t, fmt.Sprintf("snapshots/cadastre-node-1-2020010%dT000000.000Z-scheduled.snapshot", day+1), "old")
	}
	others := []string{
		"snapshots/cadastre-node-1-20190101T000000.000Z-requested.snapshot",
		"snapshots/cadastre-node-1-1-20190101T000000.000Z-scheduled.snapshot",
		"snapshots/mine.snapshot",
	}
	for _, name := range others {
		config.WriteFile(t, name, "keep")
	}
	node := harness.Start(t, config)
	harness.Eventually(t, func() error {
		if got := kinds(listSnapshots(t, node)); len(got) != 8 {
			return fmt.Errorf("the node has the snapshots %q, want 7 scheduled and 1 requested", got)
		}
		return nil
	})
	list := listSnapshots(t, node)
	if list.Snapshots[0].TakenAt.Year() < 2026 || !strings.Contains(list.Snapshots[6].Name, "20200104") || list.LastError != nil {
		t.Errorf("the snapshots are %s", describe(list))
	}
	scheduled := list.Snapshots[0].TakenAt.Unix()
	requireMetrics(t, node, map[string]float64{"cadastre_snapshot_failed": 0, "cadastre_snapshot_scheduled_timestamp_seconds": float64(scheduled)})
	for _, name := range others {
		if _, err := os.Stat(config.Path(name)); err != nil {
			t.Error(err)
		}
	}
	takeSnapshot(t, node)
	if got := kinds(listSnapshots(t, node)); len(got) != 9 || got[0] != "requested" {
		t.Errorf("after a request the snapshots are %q", got)
	}
	mustRestore(t, harness.NewConfig(t), filepath.Join(config.Path("snapshots"), list.Snapshots[0].Name))
}

func TestFailedSnapshotIsReported(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	config.WriteFile(t, "file", "")
	config.Set("snapshots.directory", config.Path("file/snapshots"))
	node := harness.Start(t, config)
	node.RequireLogged("a scheduled snapshot failed")
	requireMetrics(t, node, map[string]float64{"cadastre_snapshot_failed": 1})
	if _, found := metric(t, scrape(t, node), "cadastre_snapshot_scheduled_timestamp_seconds"); found {
		t.Error("the metrics show a scheduled snapshot, but there is none")
	}
	if got, err := node.AdminClient().ListSnapshotsWithResponse(t.Context()); err != nil || got.StatusCode() != http.StatusInternalServerError {
		t.Errorf("listing them answered %s, %v", got.Status(), err)
	}
	response, err := node.AdminClient().TakeSnapshotWithResponse(t.Context())
	requireStatus(t, "taking a snapshot", http.StatusInternalServerError, "not a directory")(response, err)

	// The next start tries again.
	config.Set("snapshots.directory", config.Path("snapshots"))
	node.Restart()
	node.RequireLogged("a snapshot was taken")
	requireMetrics(t, node, map[string]float64{"cadastre_snapshot_failed": 0})
}

func TestReasonOfAFailedSnapshotIsInTheList(t *testing.T) {
	t.Parallel()
	config := withSnapshots(harness.NewConfig(t))
	// The directory can be read, but the file that a snapshot is written to cannot be made.
	if err := os.MkdirAll(config.Path("snapshots/.cadastre-node-1-unfinished"), 0o700); err != nil {
		t.Fatal(err)
	}
	node := harness.Start(t, config)
	node.RequireLogged("a scheduled snapshot failed")
	if list := listSnapshots(t, node); list.LastError == nil || !strings.Contains(*list.LastError, "is a directory") || len(list.Snapshots) != 0 {
		t.Errorf("the snapshots are %s, want none and the reason", describe(list))
	}
}

func TestNodeStopsWhileItsSnapshotDirectoryHangs(t *testing.T) {
	t.Parallel()
	config := withSnapshots(harness.NewConfig(t))
	if err := os.Mkdir(config.Path("snapshots"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Opening a pipe that nobody reads waits forever, like a file on a lost server.
	if err := syscall.Mkfifo(config.Path("snapshots/.cadastre-node-1-unfinished"), 0o600); err != nil {
		t.Fatal(err)
	}
	node := harness.Start(t, config)
	node.RequireLogged("following the snapshot schedule")
	if log := node.StopAndReadLog(); !strings.Contains(log, "a snapshot was abandoned") {
		t.Errorf("the log has nothing about the snapshot: %s", log)
	}
}

func TestNodeWithoutADirectoryTakesNoSnapshots(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	node.RequireLogged("takes no snapshots")
	if _, found := metric(t, scrape(t, node), "cadastre_snapshot_failed"); found {
		t.Error("the metrics tell of snapshots")
	}
	response, err := node.AdminClient().TakeSnapshotWithResponse(t.Context())
	requireStatus(t, "taking a snapshot", http.StatusConflict, "snapshots.directory")(response, err)
	if got := listSnapshots(t, node); len(got.Snapshots) != 0 || got.NodeId != "node-1" {
		t.Errorf("the snapshots are %s", describe(got))
	}
}

func TestSomeoneTakesASnapshotFromTheCommandLine(t *testing.T) {
	t.Parallel()
	provider := harness.NewIdentityProvider(t)
	config := withSnapshots(harness.NewConfig(t))
	config.Env = provider.Trust()
	node := harness.Start(t, config)
	requireStatus(t, "setting the identity provider", http.StatusCreated, "")(node.AdminClient().CreateIdentityProviderWithResponse(t.Context(), mapping(provider)))
	joe := newCommandLine(t, node, provider)
	if result := joe.run("snapshot"); result.Code != 1 || !strings.Contains(result.Stderr, "not logged in") {
		t.Errorf("without a login: %+v", result)
	}
	if result := joe.login(joe.approveAs(claims{"sub": "joe", "groups": []string{"dns_admins"}})); result.Code != 0 {
		t.Fatalf("logging in: %+v", result)
	}
	result := joe.run("snapshot")
	name := result.Stdout[strings.LastIndex(strings.TrimSpace(result.Stdout), " ")+1:]
	if _, err := os.Stat(filepath.Join(config.Path("snapshots"), strings.TrimSpace(name))); result.Code != 0 || err != nil {
		t.Errorf("taking a snapshot: %+v, %v", result, err)
	}
}

func TestSnapshotScheduleIsCheckedAndHasAnOwner(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, admin := t.Context(), node.AdminClient()
	if got := snapshotSchedule(t, node); got.IntervalHours != 24 || got.Keep != 7 || got.Owner != nil {
		t.Errorf("the default is %s", describe(got))
	}
	for _, wrong := range []client.SnapshotScheduleSettings{{IntervalHours: -1, Keep: 1}, {IntervalHours: 1}, {IntervalHours: 9000, Keep: 1}} {
		requireStatus(t, describe(wrong), http.StatusUnprocessableEntity, "")(admin.CreateSnapshotScheduleWithResponse(ctx, wrong))
	}
	owned := createToken(t, node, "opentofu", "admin", inAnHour())
	tofu := node.Client(harness.WithToken(owned.Value))
	wanted := client.SnapshotScheduleSettings{IntervalHours: 12, Keep: 14}
	requireStatus(t, "taking the default over", http.StatusNotFound, "defaults")(tofu.TakeOverSnapshotScheduleWithResponse(ctx))
	requireStatus(t, "replacing the default", http.StatusOK, "")(tofu.ReplaceSnapshotScheduleWithResponse(ctx, wanted))
	refused := func(what string) func(answer, error) {
		return requireStatus(t, what, http.StatusConflict, `the API token "opentofu"`)
	}
	refused("creating it")(admin.CreateSnapshotScheduleWithResponse(ctx, wanted))
	refused("replacing it")(admin.ReplaceSnapshotScheduleWithResponse(ctx, wanted))
	refused("resetting it")(admin.ResetSnapshotScheduleWithResponse(ctx))
	requireStatus(t, "renaming the token", http.StatusOK, "")(admin.ReplaceApiTokenWithResponse(ctx, owned.Id, client.APITokenSettings{Name: "tofu", Role: "admin", ExpiresAt: inAnHour()}))
	requireOwner(t, "the schedule after a rename", snapshotSchedule(t, node).Owner, tokenOwner("tofu"))

	entries := entriesOf(t, node, "snapshot-schedule")
	var shown map[string]any
	encoded, _ := json.Marshal(snapshotSchedule(t, node))
	json.Unmarshal(encoded, &shown)
	last := entries[len(entries)-1]
	if last.Action != "replace-token" || last.After == nil || !reflect.DeepEqual(map[string]any(*last.After), shown) {
		t.Errorf("the last entry is %s, want one with %s", describe(last), describe(shown))
	}

	node.Restart()
	admin = node.AdminClient()
	requireStatus(t, "taking it over", http.StatusOK, `"admin"`)(admin.TakeOverSnapshotScheduleWithResponse(ctx))
	if got := snapshotSchedule(t, node); got.IntervalHours != 12 || got.Keep != 14 {
		t.Errorf("after a restart the schedule is %s", describe(got))
	}
	requireStatus(t, "resetting it", http.StatusNoContent, "")(admin.ResetSnapshotScheduleWithResponse(ctx))
	if got := snapshotSchedule(t, node); got.IntervalHours != 24 || got.Owner != nil {
		t.Errorf("after a reset the schedule is %s", describe(got))
	}
}
