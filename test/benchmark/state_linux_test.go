package benchmark

import (
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sync/errgroup"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
	"github.com/North-Lab/cadastre/internal/load"
)

const (
	localNames   = 2000
	publicNames  = 2000
	blockedNames = 1000
	// writers fill the state at the same time, which Raft stores together.
	writers = 32
	// largeName starts names with so many addresses, which fill the cache soon.
	largeName    = "large-"
	largeAnswer  = 25
	upstreamName = "fake"
)

var (
	publicAddress = netip.MustParseAddr("198.51.100.7")
	zeroAddress   = netip.IPv4Unspecified()
)

// node is a node with everything that the release targets assume.
type node struct {
	*harness.Node
	t         *testing.T
	api       *client.ClientWithResponses
	zone      string
	blocklist string
	// lists is what the host of the blocklist serves.
	lists *lists
	// questions are about local, public and blocked names, in no order.
	questions []load.Question
}

type lists struct{ version atomic.Int64 }

// ServeHTTP sends a version only once, so that a node that starts again has no list to read.
func (l *lists) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	version := int(l.version.Load())
	tag := fmt.Sprintf(`"%d"`, version)
	w.Header().Set("ETag", tag)
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeList(w, version)
}

func writeList(w io.Writer, version int) {
	for i := range harness.BlockedDomainsTarget {
		fmt.Fprintf(w, "0.0.0.0 %s\n", blockedName(i, version))
	}
}

// blockedName has the same first names in every version, so that they are blocked all the time.
func blockedName(i, version int) string {
	if i < blockedNames {
		version = 0
	}
	return fmt.Sprintf("host-%d.tracking-%d.v%d.example", i, i%1000, version)
}

func localName(i int) string  { return fmt.Sprintf("host-%d.home.arpa.", i) }
func publicName(i int) string { return fmt.Sprintf("www.site-%d.example.", i) }

func localAddress(i int) netip.Addr {
	return netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})
}

func startNode(t *testing.T) *node {
	t.Helper()
	n := &node{Node: harness.Start(t, harness.NewConfig(t)), t: t, lists: &lists{}}
	n.connect()
	n.createUpstream()
	n.createZone()
	n.createBlocklist()
	n.chooseQuestions()
	n.warmUp()
	return n
}

// connect makes a client that keeps its connections and has a token, as tools do.
func (n *node) connect() {
	n.t.Helper()
	created, err := n.AdminClient().CreateApiTokenWithResponse(n.t.Context(), client.APITokenSettings{
		Name: fmt.Sprintf("benchmark-%d", time.Now().UnixNano()), Role: "admin", ExpiresAt: time.Now().Add(24 * time.Hour).Format(time.RFC3339),
	})
	n.require("creating a token", err, created, http.StatusCreated)
	n.api = n.Client(client.WithHTTPClient(n.PersistentHTTPClient(writers)), harness.WithToken(created.JSON201.Value))
}

func (n *node) require(what string, err error, response interface{ StatusCode() int }, status int) {
	n.t.Helper()
	if err != nil {
		n.t.Fatalf("%s: %v", what, err)
	}
	if response.StatusCode() != status {
		n.t.Fatalf("%s answered %d", what, response.StatusCode())
	}
}

func (n *node) createUpstream() {
	n.t.Helper()
	address := harness.StartUpstream(n.t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.IsCheck() || q.Questions[0].Type != dnsmessage.TypeA {
			return q.Reply()
		}
		address := func(a netip.Addr) dnsmessage.Resource {
			return dnsmessage.Resource{
				Header: dnsmessage.ResourceHeader{Name: q.Questions[0].Name, Class: dnsmessage.ClassINET, TTL: 86400},
				Body:   &dnsmessage.AResource{A: a.As4()},
			}
		}
		switch {
		case q.Name() == "lists.example.":
			return q.Reply(address(netip.MustParseAddr("127.0.0.1")))
		case strings.HasPrefix(q.Name(), largeName):
			var all []dnsmessage.Resource
			for i := range largeAnswer - 1 {
				all = append(all, address(localAddress(i)))
			}
			return q.Reply(append(all, address(publicAddress))...)
		default:
			return q.Reply(address(publicAddress))
		}
	})
	created, err := n.api.CreateUpstreamWithResponse(n.t.Context(), client.UpstreamSettings{Name: upstreamName, Address: address})
	n.require("creating the upstream", err, created, http.StatusCreated)
}

func (n *node) createZone() {
	n.t.Helper()
	zone, err := n.api.CreateZoneWithResponse(n.t.Context(), client.ZoneSettings{Name: "home.arpa"})
	n.require("creating the zone", err, zone, http.StatusCreated)
	n.zone = zone.JSON201.Id
	n.inParallel(localNames, func(i int) error {
		_, err := n.createRecordSet(client.RecordSetSettings{Name: localName(i), Type: "A", Ttl: 300, Values: []string{localAddress(i).String()}})
		return err
	})
}

func (n *node) createRecordSet(settings client.RecordSetSettings) (id string, err error) {
	created, err := n.api.CreateRecordSetWithResponse(n.t.Context(), n.zone, settings)
	if err != nil {
		return "", err
	}
	if created.JSON201 == nil {
		return "", fmt.Errorf("creating %s answered %s: %s", settings.Name, created.Status(), created.Body)
	}
	return created.JSON201.Id, nil
}

func (n *node) deleteRecordSet(id string) error {
	deleted, err := n.api.DeleteRecordSetWithResponse(n.t.Context(), n.zone, id)
	if err == nil && deleted.StatusCode() != http.StatusNoContent {
		err = fmt.Errorf("deleting a record set answered %s: %s", deleted.Status(), deleted.Body)
	}
	return err
}

func (n *node) replaceRecordSet(id string, settings client.RecordSetSettings) error {
	replaced, err := n.api.ReplaceRecordSetWithResponse(n.t.Context(), n.zone, id, settings)
	if err == nil && replaced.JSON200 == nil {
		err = fmt.Errorf("replacing %s answered %s: %s", settings.Name, replaced.Status(), replaced.Body)
	}
	return err
}

// fillHistory makes so many changes that the audit history has reached its size
// limit, and that Raft still has thousands to repeat at the next start.
func (n *node) fillHistory() {
	n.t.Helper()
	const changes, valueSize = 9000, 200
	if !n.remembersTheUpstream() {
		n.t.Fatal("the audit history does not show that the upstream was created")
	}
	ids := make([]string, writers)
	settings := func(i int) client.RecordSetSettings {
		values := make([]string, 10)
		for v := range values {
			values[v] = fmt.Sprintf("%q", fmt.Sprintf("%0*d", valueSize, i*len(values)+v))
		}
		return client.RecordSetSettings{Name: fmt.Sprintf("history-%d.home.arpa.", i%writers), Type: "TXT", Ttl: 300, Values: values}
	}
	n.inParallel(writers, func(i int) (err error) {
		ids[i], err = n.createRecordSet(settings(i))
		return err
	})
	n.inParallel(changes, func(i int) error { return n.replaceRecordSet(ids[i%writers], settings(writers+i)) })
	if n.remembersTheUpstream() {
		n.t.Fatal("the audit history is not full, because it still has one of its first entries")
	}
}

func (n *node) remembersTheUpstream() bool {
	n.t.Helper()
	object := upstreamName
	history, err := n.api.ListAuditHistoryWithResponse(n.t.Context(), &client.ListAuditHistoryParams{Object: &object})
	n.require("reading the audit history", err, history, http.StatusOK)
	return len(history.JSON200.Entries) > 0
}

func (n *node) fillCache() {
	n.t.Helper()
	const step = 2000
	limit := n.metric("cadastre_cache_limit_bytes")
	for asked := 0; n.metric("cadastre_cache_bytes") < .97*limit; asked += step {
		if asked > 100*step {
			n.t.Fatal("the cache does not become full")
		}
		var questions []load.Question
		for i := range step {
			questions = append(questions, n.question(fmt.Sprintf("%s%d.example.", largeName, asked+i), publicAddress))
		}
		if r, err := load.AtOnce(n.t.Context(), n.DNSAddresses[0], questions, step, writers); err != nil || r.Answered() != step {
			n.t.Fatalf("filling the cache: %v, %s", err, r)
		}
	}
}

func (n *node) diskMiB() float64 {
	n.t.Helper()
	var size int64
	err := filepath.WalkDir(n.Config.Path("data"), func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			size += info.Size()
		}
		return err
	})
	if err != nil {
		n.t.Fatal(err)
	}
	return float64(size) / (1 << 20)
}

func (n *node) inParallel(count int, do func(i int) error) {
	n.t.Helper()
	var all errgroup.Group
	all.SetLimit(writers)
	for i := range count {
		all.Go(func() error { return do(i) })
	}
	if err := all.Wait(); err != nil {
		n.t.Fatal(err)
	}
}

func (n *node) createBlocklist() {
	n.t.Helper()
	host := httptest.NewServer(n.lists)
	n.t.Cleanup(host.Close)
	_, port, _ := strings.Cut(host.Listener.Addr().String(), ":")
	list, err := n.api.CreateBlocklistWithResponse(n.t.Context(), client.BlocklistSettings{Name: "big", Url: "http://lists.example:" + port + "/"})
	n.require("creating the blocklist", err, list, http.StatusCreated)
	n.blocklist = list.JSON201.Id
	policy, err := n.api.CreateFilteringPolicyWithResponse(n.t.Context(), client.FilteringPolicySettings{Name: "everyone", BlocklistIds: &[]string{n.blocklist}})
	n.require("creating the filtering policy", err, policy, http.StatusCreated)
	chosen, err := n.api.ReplaceDefaultFilteringPolicyWithResponse(n.t.Context(), client.DefaultFilteringPolicySettings{FilteringPolicyId: policy.JSON201.Id})
	n.require("choosing the filtering policy", err, chosen, http.StatusOK)
	n.replaceBlocklist()
}

// replaceBlocklist gives almost every domain another name.
func (n *node) replaceBlocklist() {
	n.t.Helper()
	n.lists.version.Add(1)
	status, err := n.api.DownloadBlocklistWithResponse(n.t.Context(), n.blocklist)
	n.require("downloading the blocklist", err, status, http.StatusOK)
	if got := status.JSON200; got.Domains != harness.BlockedDomainsTarget || got.LastError != nil {
		n.t.Fatalf("the blocklist has %d domains: %s", got.Domains, status.Body)
	}
}

func (n *node) chooseQuestions() {
	n.t.Helper()
	add := func(count int, name func(int) string, want func(int) netip.Addr) {
		for i := range count {
			n.questions = append(n.questions, n.question(name(i), want(i)))
		}
	}
	add(localNames, localName, localAddress)
	add(publicNames, publicName, func(int) netip.Addr { return publicAddress })
	add(blockedNames, func(i int) string { return blockedName(i, 0) + "." }, func(int) netip.Addr { return zeroAddress })
	rand.New(rand.NewPCG(1, 2)).Shuffle(len(n.questions), func(i, j int) { n.questions[i], n.questions[j] = n.questions[j], n.questions[i] })
}

func (n *node) question(name string, want netip.Addr) load.Question {
	n.t.Helper()
	q, err := load.NewQuestion(name, want)
	if err != nil {
		n.t.Fatal(err)
	}
	return q
}

// warmUp brings every public name into the cache.
func (n *node) warmUp() {
	n.t.Helper()
	r, err := load.AtOnce(n.t.Context(), n.DNSAddresses[0], n.questions, len(n.questions), 16)
	if err != nil || r.Answered() != len(n.questions) {
		n.t.Fatalf("warming up: %v, %s", err, r)
	}
}
