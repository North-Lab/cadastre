package test

import (
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/formats"
	"github.com/North-Lab/cadastre/internal/harness"
)

// asking asks nodes for one name all the time, and keeps every answer that is not the
// right one.
type asking struct {
	stop    chan struct{}
	stopped sync.WaitGroup
	answers atomic.Int64

	mu     sync.Mutex
	failed []string
}

func startAsking(t *testing.T, name, address string, nodes ...*harness.Node) *asking {
	t.Helper()
	a := &asking{stop: make(chan struct{})}
	packet := question{name: name, recordType: dnsmessage.TypeA}.pack(t)
	for _, node := range nodes {
		server := node.DNSAddresses[0]
		a.stopped.Go(func() {
			for {
				select {
				case <-a.stop:
					return
				case <-time.After(2 * time.Millisecond):
				}
				if err := askOnce(server, packet, address); err != nil {
					a.mu.Lock()
					a.failed = append(a.failed, fmt.Sprintf("%s: %v", server, err))
					a.mu.Unlock()
				}
				a.answers.Add(1)
			}
		})
	}
	t.Cleanup(a.end)
	return a
}

func (a *asking) end() {
	select {
	case <-a.stop:
	default:
		close(a.stop)
	}
	a.stopped.Wait()
}

func (a *asking) requireNoFailure(t *testing.T, when string) {
	t.Helper()
	a.end()
	if len(a.failed) > 0 || a.answers.Load() == 0 {
		t.Errorf("%s, %d of %d answers failed: %q", when, len(a.failed), a.answers.Load(), a.failed[:min(3, len(a.failed))])
	}
}

func askOnce(server string, packet []byte, address string) error {
	connection, err := net.Dial("udp", server)
	if err != nil {
		return err
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := connection.Write(packet); err != nil {
		return err
	}
	response := make([]byte, 1500)
	size, err := connection.Read(response)
	if err != nil {
		return err
	}
	var m dnsmessage.Message
	if err := m.Unpack(response[:size]); err != nil {
		return err
	}
	if len(m.Answers) != 1 || !strings.Contains(show(m.Answers)[0], address) {
		return fmt.Errorf("the answer is %+v", m)
	}
	return nil
}

func without(nodes []*harness.Node, node *harness.Node) []*harness.Node {
	return slices.DeleteFunc(slices.Clone(nodes), func(n *harness.Node) bool { return n == node })
}

func waitForFormat(t *testing.T, format int, nodes ...*harness.Node) {
	t.Helper()
	harness.Eventually(t, func() error {
		for _, node := range nodes {
			if s := status(t, node); int(s.Format.InUse) != format {
				return fmt.Errorf("%s has the format %+v, want %d", s.NodeId, s.Format, format)
			}
		}
		return nil
	})
}

func startWithSnapshots(t *testing.T, size int) []*harness.Node {
	t.Helper()
	var configs []*harness.Config
	for i := range size {
		configs = append(configs, withSnapshots(harness.NewClusterConfig(t, fmt.Sprintf("node-%d", i+1))))
	}
	return harness.StartClusterOf(t, configs...)
}

func TestNodesAreUpgradedOneAtATime(t *testing.T) {
	t.Parallel()
	const next = formats.Newest + 1
	nodes := startWithSnapshots(t, 3)
	zone, token := createEverywhere(t, nodes)
	waitForSame(t, nodes, func(n *harness.Node) any { return listRecordSets(t, n, zone.Id) })
	var acknowledged []string
	for i, node := range nodes {
		rest := without(nodes, node)
		answers := startAsking(t, "www.home.example.", "192.0.2.1", rest...)
		changes := startTraffic(t, zone.Id, token.Value, fmt.Sprintf("upgrade-%d", i), rest...)
		changes.waitForMore(t, 10)
		node.Stop()
		changes.waitForMore(t, 10)
		node.Config.UseNextVersion(t)
		node.StartAgain()
		changes.waitForMore(t, 10)
		if i < len(nodes)-1 {
			if got := status(t, node).Format; got.InUse != formats.Newest || got.Waits == nil || !strings.Contains(*got.Waits, "node-3") {
				t.Errorf("after %d upgrades, the format is %+v", i+1, got)
			}
			for j, listed := range listNodes(t, rest[0]) {
				isNext, wantFormat := false, formats.Newest
				if j <= i {
					isNext, wantFormat = true, next
				}
				if (deref(listed.Version) == "v-next") != isNext || int(deref(listed.ReadsFormat)) != wantFormat {
					t.Errorf("after %d upgrades, %s has the version %q and reads format %d", i+1, listed.Id, deref(listed.Version), deref(listed.ReadsFormat))
				}
			}
			createRecordSet(t, node, zone.Id, recordSet(fmt.Sprintf("newer-%d.home.example", i), "A", 60, "192.0.2.3"))
		} else {
			waitForFormat(t, next, nodes...)
			changes.waitForMore(t, 10)
		}
		answers.requireNoFailure(t, "during the upgrade of "+status(t, node).NodeId)
		acknowledged = append(acknowledged, changes.end()...)
		// A change that is on its way to a leader when that stops may have been made or not, and
		// its node says so. Each node makes one at a time here, and the leader changes once,
		// or twice on a busy machine. All others wait for the next leader.
		if most := 2 * len(rest); len(changes.refused) > most {
			t.Errorf("during upgrade %d, %d changes failed, want %d at most: %q", i+1, len(changes.refused), most, changes.refused)
		}
	}
	requireSameState(t, nodes, zone.Id)
	for _, node := range nodes {
		requireHeld(t, node, zone.Id, acknowledged)
		if s := status(t, node); s.Format.Waits != nil {
			t.Errorf("after the start, the format still waits: %s", *s.Format.Waits)
		}
		harness.Eventually(t, func() error {
			if len(listSnapshots(t, node).Snapshots) < 2 {
				return fmt.Errorf("the node has only the snapshots %+v", listSnapshots(t, node).Snapshots)
			}
			return nil
		})
	}
	for _, node := range nodes {
		node.Restart()
		requireAddress(t, "after a restart", node, "www.home.example", "192.0.2.1")
	}
}

// wrongVersion is the exit code that keeps a service manager from starting the node again.
const wrongVersion = 5

func TestGoingBackWorksUntilTheFormatStarts(t *testing.T) {
	t.Parallel()
	nodes := startWithSnapshots(t, 2)
	zone, _ := createEverywhere(t, nodes)
	first, second := nodes[0], nodes[1]
	first.Stop()
	first.Config.UseNextVersion(t)
	first.StartAgain()
	createRecordSet(t, first, zone.Id, recordSet("newer.home.example", "A", 60, "192.0.2.2"))
	first.Stop()
	first.Config.UseThisVersion()
	first.StartAgain()
	requireAddress(t, "after going back", first, "newer.home.example", "192.0.2.2")
	createRecordSet(t, first, zone.Id, recordSet("older.home.example", "A", 60, "192.0.2.3"))

	for _, node := range nodes {
		node.Stop()
		node.Config.UseNextVersion(t)
		node.StartAgain()
	}
	waitForFormat(t, formats.Newest+1, nodes...)
	createRecordSet(t, first, zone.Id, recordSet("after.home.example", "A", 60, "192.0.2.4"))

	tooOld := harness.NewClusterConfig(t, "node-3")
	if result := harness.RunJoin(t, tooOld, second, second.NewJoinToken().Value); result.Code != 1 || !strings.Contains(result.Stderr, "install a newer version") {
		t.Errorf("joining with the version before exited with %d: %s", result.Code, result.Stderr)
	}

	first.Stop()
	first.Config.UseThisVersion()
	result := harness.RunServe(t, first.Config)
	var file string
	for _, node := range nodes {
		found, err := filepath.Glob(node.Config.Path("snapshots/*-requested.snapshot"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range found {
			if strings.Contains(result.Stderr, filepath.Base(path)) {
				file = path
			}
		}
	}
	if result.Code != wrongVersion || file == "" || !strings.Contains(result.Stderr, "too old") {
		t.Fatalf("after the start, the version before exited with %d and names no snapshot that exists: %s", result.Code, result.Stderr)
	}
	config := harness.NewConfig(t)
	mustRestore(t, config, file)
	restored := harness.Start(t, config)
	requireAddress(t, "restored with the version before", restored, "older.home.example", "192.0.2.3")
	if got := resolve(t, restored, "after.home.example."); len(got) != 0 {
		t.Errorf("the snapshot has a change from after the start: %q", got)
	}
}

func TestVersionThatStartsWithoutTheOthersStopsOnceTheyRefuseIt(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 2)
	createEverywhere(t, nodes)
	nodes[0].Stop()
	nodes[1].Stop()
	nodes[1].Config.UseVersionAfterNext(t)
	nodes[1].StartAgain()
	requireAddress(t, "without the others", nodes[1], "www.home.example", "192.0.2.1")
	nodes[0].StartAgain()
	if code := nodes[1].RequireExit(); code != wrongVersion {
		t.Errorf("the node exited with %d", code)
	}
}

func TestVersionThatIsTooNewIsRefused(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewClusterConfig(t, "node-1"))
	config := harness.NewClusterConfig(t, "node-2")
	config.UseVersionAfterNext(t)
	if result := harness.RunJoin(t, config, node, node.NewJoinToken().Value); result.Code != 1 || !strings.Contains(result.Stderr, "takes part only in one that uses") {
		t.Errorf("joining exited with %d: %s", result.Code, result.Stderr)
	}
	node.Stop()
	node.Config.UseVersionAfterNext(t)
	if result := harness.RunServe(t, node.Config); result.Code != wrongVersion || !strings.Contains(result.Stderr, "too new") || !strings.Contains(result.Stderr, "takes part only in one that uses") {
		t.Errorf("starting exited with %d: %s", result.Code, result.Stderr)
	}
}

// keepFormatData makes the test below write what it needs for the newest format, if that is
// missing. What a released version wrote is never written again.
const keepFormatData = "CADASTRE_KEEP_FORMAT_DATA"

// Each directory has the data_dir of a node, the same after Raft has compacted its log, and
// a snapshot, as the first version with that format wrote them. The encryption key is that of the tests.
func TestDataInEveryFormatLoads(t *testing.T) {
	t.Parallel()
	for format := 1; format <= formats.Newest; format++ {
		t.Run(fmt.Sprint(format), func(t *testing.T) {
			t.Parallel()
			kept := filepath.Join("testdata", fmt.Sprintf("format-%d", format))
			if _, err := os.Stat(kept); err != nil {
				if format != formats.Newest || os.Getenv(keepFormatData) == "" {
					t.Fatalf("no data is kept in format %d; run this test with %s=1 to write it: %v", format, keepFormatData, err)
				}
				writeFormatData(t, kept)
			}
			// A version starts only on a data_dir in its newest format or the one before.
			if format >= formats.Newest-1 {
				for _, dir := range []string{"data", "compacted"} {
					config := harness.NewClusterConfig(t, "node-1")
					if err := os.CopyFS(config.Path("data"), os.DirFS(filepath.Join(kept, dir))); err != nil {
						t.Fatal(err)
					}
					makeWritable(t, config.Path("data"))
					node := harness.Start(t, config)
					requireFormatData(t, node)
					// This needs the cluster CA.
					harness.StartJoined(t, harness.NewClusterConfig(t, "node-2"), node)
				}
			}
			config := harness.NewClusterConfig(t, "restored")
			mustRestore(t, config, filepath.Join(kept, "state.snapshot"))
			requireFormatData(t, harness.Start(t, config))
		})
	}
}

func makeWritable(t *testing.T, dir string) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		return os.Chmod(path, 0o600)
	}); err != nil {
		t.Fatal(err)
	}
}

func writeFormatData(t *testing.T, to string) {
	t.Helper()
	provider := harness.NewIdentityProvider(t)
	config := withSnapshots(harness.NewClusterConfig(t, "node-1"))
	config.Env = provider.Trust()
	node := harness.Start(t, config)
	// The history has to be there for as long as this data is.
	if response, err := node.AdminClient().CreateAuditRetentionWithResponse(t.Context(), client.AuditRetentionSettings{MaxAgeDays: 3650, MaxSizeMib: 32}); err != nil || response.StatusCode() != http.StatusCreated {
		t.Fatalf("setting the audit retention: %v, %s", err, response.Body)
	}
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	createZone(t, node, client.ZoneSettings{Name: "2.0.192.in-addr.arpa"})
	set := recordSet("www.home.example", "A", 60, "192.0.2.1")
	set.ReverseRecords = new(true)
	createRecordSet(t, node, zone.Id, set)
	createRecordSet(t, node, zone.Id, recordSet("home.example", "MX", 60, "10 mail.home.example."))
	_, key := createUpdateKey(t, node, client.NewUpdateKey{Name: "tool", Zones: []string{"home.example"}, Secret: testSecret(3)})
	key.update(t, node, "an update", updateOf("home.example.", addA("updated.home.example.", 7)), codeSuccess)
	createToken(t, node, "reader", "read-only", inAnHour())
	other := harness.StartJoined(t, harness.NewClusterConfig(t, "node-2"), node)
	requireStatus(t, "removing a node", http.StatusNoContent, "")(node.AdminClient().RemoveNodeWithResponse(t.Context(), "node-2"))
	other.RequireExit()
	setEverythingElse(t, node, provider)
	ctx, admin := t.Context(), node.AdminClient()
	requireStatus(t, "creating a network", http.StatusCreated, "")(admin.CreateNetworkWithResponse(ctx, client.NetworkSettings{Name: "lan", AddressRange: "192.0.2.0/24"}))
	requireStatus(t, "setting the schedule", http.StatusCreated, "")(admin.CreateSnapshotScheduleWithResponse(ctx, client.SnapshotScheduleSettings{IntervalHours: 0, Keep: 3}))
	mustStartSession(t, node, provider.Token(claims{"sub": "joe", "groups": []string{"dns_admins"}}))
	node.NewJoinToken()
	file := takeSnapshot(t, node)
	node.Stop()
	if err := os.CopyFS(filepath.Join(to, "data"), os.DirFS(node.Config.Path("data"))); err != nil {
		t.Fatal(err)
	}
	node.Config.UseVersionThatCompacts(t)
	node.StartAgain()
	harness.Eventually(t, func() error {
		if taken, err := filepath.Glob(node.Config.Path("data/snapshots/*/state.bin")); err != nil || len(taken) == 0 || strings.Contains(taken[0], ".tmp") {
			return fmt.Errorf("Raft has the snapshots %q, %v", taken, err)
		}
		return nil
	})
	node.Stop()
	if err := os.CopyFS(filepath.Join(to, "compacted"), os.DirFS(node.Config.Path("data"))); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(to, "state.snapshot"), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireFormatData(t *testing.T, node *harness.Node) {
	t.Helper()
	for _, test := range []struct {
		name       string
		recordType dnsmessage.Type
		want       string
	}{
		{"www.home.example.", dnsmessage.TypeA, "192.0.2.1"},
		{"updated.home.example.", dnsmessage.TypeA, "192.0.2.7"},
		{"1.2.0.192.in-addr.arpa.", dnsmessage.TypePTR, "www.home.example."},
	} {
		if got := show(askNode(t, node, clientQuery{name: test.name, recordType: test.recordType}).Answers); len(got) != 1 || !strings.Contains(got[0], test.want) {
			t.Errorf("%s has the answer %q, want %s", test.name, got, test.want)
		}
	}
	zones := listZones(t, node)
	home := slices.IndexFunc(zones, func(z client.Zone) bool { return z.Name == "home.example" })
	if home < 0 {
		t.Fatalf("the zones are %+v", zones)
	}
	shown := everything(t, node, createToken(t, node, "checker", "read-only", inAnHour()).Value, zones[home].Id)
	for path, want := range map[string]string{
		"zones/" + zones[home].Id + "/record-sets": "10 mail.home.example.",
		"upstreams":                "192.0.2.53",
		"forwarding-rules":         "corp.example",
		"stale-answers":            `"max_age":60`,
		"client-access":            "192.0.2.0/24",
		"audit-retention":          `"max_age_days":3650`,
		"query-log":                `"enabled":true`,
		"snapshot-schedule":        `"keep":3`,
		"networks":                 "192.0.2.0/24",
		"client-groups":            "192.0.2.7/32",
		"filtering-policies":       "ads.example",
		"default-filtering-policy": `"filtering_policy_id":"`,
		"blocklists":               "https://lists.invalid/ads",
		"api-tokens":               `"reader"`,
		"update-keys":              `"tool"`,
		"identity-provider":        "dns_admins",
		"virtual-ips":              "192.0.2.54",
	} {
		if !strings.Contains(shown[path], want) {
			t.Errorf("%s has no %s: %s", path, want, shown[path])
		}
	}
	if history := auditHistory(t, node, client.ListAuditHistoryParams{}); len(history.Entries) < 10 {
		t.Errorf("the audit history has %d entries", len(history.Entries))
	}
	createZone(t, node, client.ZoneSettings{Name: "new.example"})
}
