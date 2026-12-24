package test

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

type loggedQuery struct {
	Time       time.Time
	Level, Msg string
	Client     string
	Name, Type string
	Result     string
	Reason     string
	DurationMS *float64 `json:"duration_ms"`
}

func loggedQueries(t *testing.T, log string) (logged []loggedQuery) {
	t.Helper()
	for line := range strings.Lines(log) {
		var q loggedQuery
		if err := json.Unmarshal([]byte(line), &q); err != nil {
			t.Fatalf("the log has a line that is not JSON: %s", line)
		}
		if q.Msg == "query" {
			logged = append(logged, q)
		}
	}
	return logged
}

func setQueryLog(t *testing.T, node *harness.Node, enabled bool) {
	t.Helper()
	requireStatus(t, "setting the query log", http.StatusOK, "query-log")(node.AdminClient().ReplaceQueryLogWithResponse(t.Context(), client.QueryLogSettings{Enabled: enabled}))
}

func TestQueryLogIsOffUntilItIsTurnedOn(t *testing.T) {
	t.Parallel()
	start := time.Now()
	node, _ := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Reply(addressRecord(q.Name(), 60, 1))
	})
	setDefaultPolicy(t, node, createPolicy(t, node, client.FilteringPolicySettings{Name: "family", Block: &[]string{"ads.example"}}).Id)

	// A node counts and logs a query after it has sent the answer. So the test waits
	// for each query, and expects no order.
	askNode(t, node, clientQuery{name: "before.example."})
	requireCounted(t, node, queries("NOERROR", "upstream"))
	// It is counted before the query log looks at the setting, but a node that has
	// stopped logs nothing.
	node.Restart()
	setQueryLog(t, node, true)
	askFrom(t, node, "127.0.0.2", "udp", clientQuery{name: "Www.example."})
	node.RequireLogged(`"client":"127.0.0.2"`)
	askFrom(t, node, "127.0.0.3", "tcp", clientQuery{name: "www.example."})
	node.RequireLogged(`"client":"127.0.0.3"`)
	askNode(t, node, clientQuery{name: "ads.example.", recordType: dnsmessage.TypeAAAA})
	node.RequireLogged(`"name":"ads.example."`)
	node.Restart()
	askNode(t, node, clientQuery{name: "after-a-restart.example."})
	node.RequireLogged(`"name":"after-a-restart.example."`)
	askNode(t, node, clientQuery{name: "a \r\u0085\x7f\xffb.example."})
	node.RequireLogged(`b.example."`)
	malformed := clientQuery{name: "www.example."}.pack(t)
	malformed[11] = 1 // An additional record that is not there.
	exchange(t, "udp", node.DNSAddresses[0], malformed)
	node.RequireLogged(`"reason":"malformed"`)
	setQueryLog(t, node, false)
	askNode(t, node, clientQuery{name: "after.example."})
	// The others are after-a-restart.example and the one with control characters.
	requireMetrics(t, node, map[string]float64{queries("NOERROR", "upstream"): 3})

	logged := loggedQueries(t, node.StopAndReadLog())
	var got []string
	for _, q := range logged {
		got = append(got, strings.Join([]string{q.Client, q.Name, q.Type, q.Result, q.Reason}, " "))
		if q.Level != "INFO" || q.Time.Before(start) || q.Time.After(time.Now()) || q.DurationMS == nil || *q.DurationMS < 0 || *q.DurationMS > 30000 {
			t.Errorf("logged %+v", q)
		}
	}
	want := []string{
		"127.0.0.2 Www.example. A NOERROR upstream",
		"127.0.0.3 www.example. A NOERROR cache",
		"127.0.0.1 ads.example. AAAA NOERROR blocked",
		"127.0.0.1 after-a-restart.example. A NOERROR upstream",
		`127.0.0.1 a\032\013\194\133\127\255b.example. A NOERROR upstream`,
		"   FORMERR malformed",
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
}

// fillLog makes the node log more lines of its own than can wait. Unlike the
// problems of queries, a client that does not use TLS is logged every time.
func fillLog(t *testing.T, node *harness.Node) {
	t.Helper()
	for range 4500 {
		connection, err := net.Dial("tcp", node.Address)
		if err != nil {
			t.Fatal(err)
		}
		connection.SetDeadline(time.Now().Add(10 * time.Second))
		_, err = connection.Write([]byte("GET / HTTP/1.0\r\n\r\n"))
		if err == nil {
			_, err = io.Copy(io.Discard, connection)
		}
		connection.Close()
		if err != nil {
			t.Fatalf("the API did not answer while the log was stuck: %v", err)
		}
	}
}

func TestStuckLogReaderDelaysNoQuery(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	createRecordSet(t, node, zone, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	failing := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Negative(dnsmessage.RCodeServerFailure) })
	createUpstream(t, node, "failing", failing.address)
	setQueryLog(t, node, true)
	resume := node.StopReadingLog()
	defer resume()

	// More than a pipe and the events that can wait take together.
	const asked = 20000
	connection, err := net.Dial("udp", node.DNSAddresses[0])
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	packet, answer := clientQuery{name: "www.home.example."}.pack(t), make([]byte, 512)
	for range asked {
		if _, err := connection.Write(packet); err != nil {
			t.Fatal(err)
		}
		connection.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := connection.Read(answer); err != nil {
			t.Fatalf("a query was not answered while the log was stuck: %v", err)
		}
	}
	requireMetrics(t, node, map[string]float64{queries("NOERROR", "local"): asked, `cadastre_events_lost_total{consumer="metrics"}`: 0})
	// The node logs a warning about this one before it answers.
	connection.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := connection.Write(clientQuery{name: "broken.example."}.pack(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Read(answer); err != nil {
		t.Fatalf("a query that logs a problem was not answered while the log was stuck: %v", err)
	}
	requireMetrics(t, node, map[string]float64{queries("SERVFAIL", "upstreams-failed"): 1})
	const all = asked + 1
	lost, _ := metric(t, scrape(t, node), `cadastre_events_lost_total{consumer="query-log"}`)
	if lost == 0 || lost >= all {
		t.Errorf("%v events are counted as lost", lost)
	}
	fillLog(t, node)
	requireCounted(t, node, "cadastre_log_lines_lost_total")
	resume()
	log := node.StopAndReadLog()
	if logged := len(loggedQueries(t, log)); logged != all-int(lost) {
		t.Errorf("%d queries are in the log and %v were lost, of %d", logged, lost, all)
	}
	if !strings.Contains(log, "no upstream answered") {
		t.Error("the problem is not in the log")
	}
}

func TestOnlyTheOwnerChangesTheQueryLogUntilATakeover(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, owner, otherToken := t.Context(), writer(t, node, "opentofu"), createToken(t, node, "script", "admin", inAnHour()).Value
	other := node.Client(harness.WithToken(otherToken))
	on, off := client.QueryLogSettings{Enabled: true}, client.QueryLogSettings{}
	require := func(when string, enabled bool, wantOwner *client.Owner) {
		t.Helper()
		got, err := node.AdminClient().GetQueryLogWithResponse(ctx)
		if err != nil || got.JSON200 == nil || got.JSON200.Enabled != enabled {
			t.Fatalf("%s, the query log is %v, %s", when, err, got.Body)
		}
		requireOwner(t, "the query log "+when, got.JSON200.Owner, wantOwner)
	}
	require("at first", false, nil)
	requireStatus(t, "taking the default over", http.StatusNotFound, "default")(owner.TakeOverQueryLogWithResponse(ctx))
	requireStatus(t, "creating it", http.StatusCreated, "query-log")(owner.CreateQueryLogWithResponse(ctx, on))
	requireStatus(t, "creating it again", http.StatusConflict, "already set")(owner.CreateQueryLogWithResponse(ctx, on))
	requireStatus(t, "replacing it", http.StatusConflict, "opentofu")(other.ReplaceQueryLogWithResponse(ctx, off))
	requireStatus(t, "resetting it", http.StatusConflict, "opentofu")(other.ResetQueryLogWithResponse(ctx))
	require("after refusals", true, tokenOwner("opentofu"))
	requireStatus(t, "taking it over", http.StatusOK, `"script"`)(other.TakeOverQueryLogWithResponse(ctx))
	require("after the takeover", true, tokenOwner("script"))
	node.Restart()
	require("after a restart", true, tokenOwner("script"))
	requireStatus(t, "resetting it after that", http.StatusNoContent, "")(node.Client(harness.WithToken(otherToken)).ResetQueryLogWithResponse(ctx))
	require("after the reset", false, nil)
}
