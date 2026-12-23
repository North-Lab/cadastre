package test

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func scrape(t *testing.T, node *harness.Node) string {
	t.Helper()
	response, err := http.Get("http://" + node.MetricsAddresses[0] + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("the metrics answered %s: %v, %s", response.Status, err, body)
	}
	return string(body)
}

// metric returns the value of a series, which is written as the endpoint does.
func metric(t *testing.T, scraped, series string) (value float64, found bool) {
	t.Helper()
	for line := range strings.Lines(scraped) {
		if text, ok := strings.CutPrefix(line, series+" "); ok {
			value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
			if err != nil {
				t.Fatal(err)
			}
			return value, true
		}
	}
	return 0, false
}

// requireMetrics waits for the values, because events are counted after the answer is sent.
func requireMetrics(t *testing.T, node *harness.Node, want map[string]float64) {
	t.Helper()
	waitForMetrics(t, node, func(scraped string) (missing string) {
		for series, value := range want {
			if got, found := metric(t, scraped, series); !found || got != value {
				missing += "\n" + series + " is " + strconv.FormatFloat(got, 'g', -1, 64) + ", want " + strconv.FormatFloat(value, 'g', -1, 64)
			}
		}
		return missing
	})
}

// requireCounted waits until a series is above zero.
func requireCounted(t *testing.T, node *harness.Node, series string) {
	t.Helper()
	waitForMetrics(t, node, func(scraped string) string {
		if got, _ := metric(t, scraped, series); got > 0 {
			return ""
		}
		return "\n" + series + " is not above zero"
	})
}

// waitForMetrics scrapes until nothing is missing.
func waitForMetrics(t *testing.T, node *harness.Node, missingIn func(scraped string) string) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		scraped := scrape(t, node)
		missing := missingIn(scraped)
		if missing == "" {
			return
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("%s\nin\n%s", missing, scraped)
		}
	}
}

func queries(result, reason string) string {
	return `cadastre_queries_total{reason="` + reason + `",result="` + result + `"}`
}

func TestMetricsCountQueriesByResultAndReason(t *testing.T) {
	t.Parallel()
	node, _ := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if strings.HasPrefix(q.Name(), "broken") {
			return q.Negative(dnsmessage.RCodeServerFailure)
		}
		return q.Reply(addressRecord(q.Name(), 60, 1))
	})
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	createRecordSet(t, node, zone, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	setDefaultPolicy(t, node, createPolicy(t, node, client.FilteringPolicySettings{Name: "family", Block: &[]string{"ads.example"}}).Id)

	for _, name := range []string{"www.home.example.", "absent.home.example.", "secret-name.example.", "secret-name.example.", "ads.example.", "broken.example.", "broken.example."} {
		askNode(t, node, clientQuery{name: name})
	}
	askNode(t, node, clientQuery{name: "uncached.example.", noRD: true})
	const mailb = 253
	askNode(t, node, clientQuery{name: "home.example.", recordType: mailb})
	// A request for a zone transfer is no query, so it is not in the counts below.
	askNode(t, node, clientQuery{name: "home.example.", recordType: dnsmessage.TypeAXFR})
	requireMetrics(t, node, map[string]float64{
		queries("NOERROR", "local"):    1,
		queries("NXDOMAIN", "local"):   1,
		queries("NOERROR", "upstream"): 1,
		queries("NOERROR", "cache"):    1,
		queries("NOERROR", "blocked"):  1,
		// The second one is answered from the cache, but is no less a failure.
		queries("SERVFAIL", "upstreams-failed"):                                 2,
		queries("REFUSED", "recursion-not-requested"):                           1,
		queries("REFUSED", "unsupported"):                                       1,
		`cadastre_query_duration_seconds_count{reason="cache"}`:                 1,
		`cadastre_query_duration_seconds_count{reason="local"}`:                 2,
		`cadastre_upstream_queries_total{outcome="answered",upstream="fake"}`:   1,
		`cadastre_upstream_queries_total{outcome="error-code",upstream="fake"}`: 1,
		`cadastre_upstream_query_duration_seconds_count{upstream="fake"}`:       2,
		`cadastre_upstream_in_use{upstream="fake"}`:                             1,
		// The name that nobody could look up is remembered too.
		`cadastre_cache_entries`:                         2,
		`cadastre_node_ready`:                            1,
		`cadastre_raft_state{state="leader"}`:            1,
		`cadastre_raft_state{state="follower"}`:          0,
		`cadastre_raft_has_leader`:                       1,
		`cadastre_cluster_nodes`:                         1,
		`cadastre_replicated_state_stopped`:              0,
		`cadastre_events_lost_total{consumer="metrics"}`: 0,
		`cadastre_log_lines_lost_total`:                  0,
	})
	scraped := scrape(t, node)
	for _, private := range []string{"secret-name", "home.example", "127.0.0.1\"", "ads.example"} {
		if strings.Contains(scraped, private) {
			t.Errorf("the metrics have %q:\n%s", private, scraped)
		}
	}
}

func changes(object, route, result string) string {
	return `cadastre_changes_total{object="` + object + `",result="` + result + `",route="` + route + `"}`
}

func TestReplicatedChangesAreEventsOncePerNode(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	createRecordSet(t, node, zone.Id, recordSet("www."+zone.Name, "A", 60, "192.0.2.1"))
	key.update(t, node, "adding a name", updateOf("home.example.", addA("laptop.home.example.", 9)), 0)
	requireStatus(t, "changing another's record set", http.StatusConflict, "")(writer(t, node, "other").DeleteZoneWithResponse(t.Context(), zone.Id, nil))
	requireMetrics(t, node, map[string]float64{
		changes("zone", "api", "applied"):              1,
		changes("record-set", "api", "applied"):        1,
		changes("record-set", "dns-update", "applied"): 1,
		changes("zone", "api", "refused"):              1,
	})
	if scraped := scrape(t, node); strings.Contains(scraped, "cadastre_queries_total{") {
		t.Errorf("a DNS update counts as a query:\n%s", scraped)
	}

	node.Restart()
	createRecordSet(t, node, zone.Id, recordSet("new."+zone.Name, "A", 60, "192.0.2.1"))
	requireMetrics(t, node, map[string]float64{changes("record-set", "api", "applied"): 1})
	if scraped := scrape(t, node); strings.Contains(scraped, `cadastre_changes_total{object="zone"`) || strings.Contains(scraped, "dns-update") {
		t.Errorf("changes from before the restart are counted again:\n%s", scraped)
	}
}

func TestEachNodeOfAClusterCountsAReplicatedChangeOnce(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 2)
	createZone(t, nodes[0], client.ZoneSettings{Name: "home.example"})
	for _, node := range nodes {
		requireMetrics(t, node, map[string]float64{changes("zone", "api", "applied"): 1})
	}

	nodes[1].Restart()
	createNetwork(t, nodes[0], "lan", "192.0.2.0/24")
	requireMetrics(t, nodes[1], map[string]float64{changes("network", "api", "applied"): 1})
	if scraped := scrape(t, nodes[1]); strings.Contains(scraped, `cadastre_changes_total{object="zone"`) {
		t.Errorf("a change from before the restart is counted again:\n%s", scraped)
	}
}

func TestMetricsShowBlocklistVersionsAndUpstreamsOutOfUse(t *testing.T) {
	t.Parallel()
	const file = "ads.example\ntracker.example\n"
	host := startListHost(t, map[string]string{"/ads": file})
	node, _ := startForwarding(t, answerForLists)
	list := createBlocklist(t, node, "ads", host.url("/ads"))
	broken := createBlocklist(t, node, "broken", host.url("/absent"))
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(file)))
	download(t, node, list.Id)
	download(t, node, broken.Id)
	silent := startUpstream(t, func(harness.UpstreamQuery) *dnsmessage.Message { return nil })
	silentUpstream := createUpstreamForRules(t, node, "silent", silent)
	createRule(t, node, "ts.net", silentUpstream)
	askNode(t, node, clientQuery{name: "nas.ts.net."})
	requireMetrics(t, node, map[string]float64{
		`cadastre_blocklist_info{blocklist="ads",sha256="` + version + `"}`: 1,
		`cadastre_blocklist_domains{blocklist="ads"}`:                       2,
		`cadastre_blocklist_check_failed{blocklist="ads"}`:                  0,
		`cadastre_blocklist_domains{blocklist="broken"}`:                    0,
		`cadastre_blocklist_check_failed{blocklist="broken"}`:               1,
		`cadastre_upstream_in_use{upstream="fake"}`:                         1,
		`cadastre_upstream_in_use{upstream="silent"}`:                       0,
		queries("SERVFAIL", "upstreams-failed"):                             1,
	})

	requireStatus(t, "deleting a blocklist", http.StatusNoContent, "")(node.AdminClient().DeleteBlocklistWithResponse(t.Context(), list.Id))
	if scraped := scrape(t, node); strings.Contains(scraped, `blocklist="ads"`) {
		t.Errorf("a deleted blocklist is still there:\n%s", scraped)
	}
}

func TestMetricsHaveTheirOwnAddressesOrNone(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	config.Set("metrics.listen", []string{"127.0.0.1:0", "127.0.0.2:0"})
	node := harness.Start(t, config)
	if len(node.MetricsAddresses) != 2 {
		t.Fatalf("the metrics listen on %q", node.MetricsAddresses)
	}
	for _, address := range node.MetricsAddresses {
		for path, want := range map[string]int{"/metrics": http.StatusOK, "/v1/health": http.StatusNotFound} {
			response, err := http.Get("http://" + address + path)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != want {
				t.Errorf("%s%s answered %s", address, path, response.Status)
			}
		}
	}
	response, err := node.HTTPClient().Get(node.URL() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Errorf("the API answered %s for the metrics", response.Status)
	}

	config.Unset("metrics.listen")
	config.Unset("metrics")
	node.Restart()
	if len(node.MetricsAddresses) != 0 {
		t.Errorf("without a setting, the metrics listen on %q", node.MetricsAddresses)
	}
}

func TestMetricsTellWhyANodeGivesNoAnswer(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	askFrom(t, node, "", "udp", clientQuery{name: "www.example."})
	ask(t, node, "udp", question{name: "www.example.", recordType: dnsmessage.TypeA, class: dnsmessage.ClassCHAOS})
	malformed := clientQuery{name: "www.example."}.pack(t)
	malformed[11] = 1 // An additional record that is not there.
	exchange(t, "udp", node.DNSAddresses[0], malformed)
	// An A record of the root with two bytes in place of an address.
	exchange(t, "udp", node.DNSAddresses[0], append(malformed, 0, 0, 1, 0, 1, 0, 0, 0, 0, 0, 2, 192, 0))
	requireStatus(t, "setting client access", http.StatusCreated, "")(node.AdminClient().CreateClientAccessWithResponse(t.Context(), client.ClientAccessSettings{AllowedRanges: []string{"192.0.2.0/24"}}))
	askFrom(t, node, "", "udp", clientQuery{name: "www.example."})
	requireMetrics(t, node, map[string]float64{
		queries("REFUSED", "no-upstream"):    1,
		queries("REFUSED", "unsupported"):    1,
		queries("FORMERR", "malformed"):      2,
		queries("REFUSED", "client-refused"): 1,
	})
}
