package test

import (
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// listHost serves blocklists, and remembers the requests.
type listHost struct {
	server *httptest.Server

	mu       sync.Mutex
	files    map[string]string
	answer   http.HandlerFunc
	requests []*http.Request
}

// startListHost starts a host that nodes reach only as lists.example, which
// answerForLists resolves.
func startListHost(t *testing.T, files map[string]string) *listHost {
	t.Helper()
	h := &listHost{files: files}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.requests = append(h.requests, r)
		if h.answer != nil {
			h.answer(w, r)
			return
		}
		file, ok := h.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(file))))
		w.Header().Set("Last-Modified", "Wed, 21 Oct 2026 07:28:00 GMT")
		if r.Header.Get("If-None-Match") == w.Header().Get("ETag") {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		fmt.Fprint(w, file)
	}))
	t.Cleanup(h.server.Close)
	return h
}

func (h *listHost) url(path string) string {
	_, port, _ := net.SplitHostPort(h.server.Listener.Addr().String())
	return "http://lists.example:" + port + path
}

func (h *listHost) serve(path, file string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[path], h.answer = file, nil
}

// answerWith replaces the answer to every request.
func (h *listHost) answerWith(answer http.HandlerFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.answer = answer
}

func (h *listHost) lastRequest() *http.Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.requests[len(h.requests)-1]
}

func answerForLists(q harness.UpstreamQuery) *dnsmessage.Message {
	switch {
	case q.Name() == "lists.example." && q.Questions[0].Type == dnsmessage.TypeA:
		return q.Reply(cname("lists.example.", 60, "cdn.example."), resource("cdn.example.", 60, &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}}))
	case q.Name() == "lists.example.":
		return q.Reply()
	default:
		return answerPublicly(q)
	}
}

func createBlocklist(t *testing.T, node *harness.Node, name, url string) client.Blocklist {
	t.Helper()
	response, err := node.AdminClient().CreateBlocklistWithResponse(t.Context(), client.BlocklistSettings{Name: name, Url: url})
	if err != nil || response.JSON201 == nil {
		t.Fatalf("creating the blocklist %s: %v, %s", name, err, response.Body)
	}
	return *response.JSON201
}

// download makes the node check a list now, and returns the status after that.
func download(t *testing.T, node *harness.Node, id string) client.BlocklistStatus {
	t.Helper()
	response, err := node.AdminClient().DownloadBlocklistWithResponse(t.Context(), id)
	if err != nil || response.JSON200 == nil {
		t.Fatalf("downloading a blocklist: %v, %s", err, response.Body)
	}
	return *response.JSON200
}

func blocklistStatuses(t *testing.T, node *harness.Node) client.BlocklistStatusList {
	t.Helper()
	response, err := node.AdminClient().ListBlocklistStatusesWithResponse(t.Context())
	if err != nil || response.JSON200 == nil {
		t.Fatalf("reading the statuses: %v, %s", err, response.Body)
	}
	return *response.JSON200
}

func lastError(s client.BlocklistStatus) string {
	if s.LastError == nil {
		return ""
	}
	return *s.LastError
}

func requireBlocked(t *testing.T, node *harness.Node, source string, want map[string]bool) {
	t.Helper()
	for name, blocked := range want {
		answer := "192.0.2.200"
		if blocked {
			answer = "0.0.0.0"
		}
		if got := outcome(askFrom(t, node, source, "udp", clientQuery{name: name})); !strings.HasSuffix(got, " A "+answer) {
			t.Errorf("%s asks for %s and gets %q, want %s", source, name, got, answer)
		}
	}
}

func TestPoliciesShareBlocklistsOfEveryForm(t *testing.T) {
	t.Parallel()
	host := startListHost(t, map[string]string{
		"/plain":   "# ads\nads.example\nlists.example\ncdn.example\n",
		"/hosts":   "127.0.0.1 localhost\n0.0.0.0 tracker.example\n",
		"/adblock": "! malware\n||bad.example^\n||worse.example^$third-party\nexample.com##.ad\n",
	})
	node, _ := startForwarding(t, answerForLists)
	lists := map[string]client.Blocklist{}
	for _, name := range []string{"plain", "hosts", "adblock"} {
		lists[name] = createBlocklist(t, node, name, host.url("/"+name))
	}
	// Even clients in no group are refused the host of the lists.
	strict := createPolicy(t, node, client.FilteringPolicySettings{
		Name: "strict", BlocklistIds: &[]string{lists["plain"].Id, lists["hosts"].Id, lists["adblock"].Id}, Allow: &[]string{"good.ads.example"},
	})
	light := createPolicy(t, node, client.FilteringPolicySettings{Name: "light", BlocklistIds: &[]string{lists["adblock"].Id}})
	setDefaultPolicy(t, node, strict.Id)
	createGroup(t, node, client.ClientGroupSettings{Name: "tv", AddressRanges: &[]string{tv + "/32"}, FilteringPolicyId: &light.Id})
	for name, want := range map[string][2]int64{"plain": {3, 0}, "hosts": {1, 1}, "adblock": {1, 2}} {
		got := download(t, node, lists[name].Id)
		if got.Name != name || lastError(got) != "" || got.Version == nil || len(*got.Version) != 64 || got.Domains != want[0] || got.SkippedLines != want[1] || got.DownloadedAt == nil || got.CheckedAt == nil {
			t.Errorf("the status of %s is %s", name, describe(got))
		}
	}
	requireBlocked(t, node, stranger, map[string]bool{
		"ads.example.": true, "x.ads.example.": true, "good.ads.example.": false, "tracker.example.": true, "bad.example.": true, "worse.example.": false, "lists.example.": true,
	})
	requireBlocked(t, node, tv, map[string]bool{"ads.example.": false, "tracker.example.": false, "bad.example.": true})

	before := download(t, node, lists["plain"].Id)
	if r := host.lastRequest(); r.Header.Get("If-None-Match") == "" || r.Header.Get("If-Modified-Since") != "Wed, 21 Oct 2026 07:28:00 GMT" {
		t.Errorf("the next check sent the headers %v", r.Header)
	}
	if lastError(before) != "" || before.Domains != 3 {
		t.Errorf("after a check without news, the status is %s", describe(before))
	}
	host.serve("/plain", "ads.example\nnews.example\nmore.example\n")
	if after := download(t, node, lists["plain"].Id); lastError(after) != "" || *after.Version == *before.Version {
		t.Errorf("after an update, the status is %s", describe(after))
	}
	requireBlocked(t, node, stranger, map[string]bool{"news.example.": true, "ads.example.": true, "cdn.example.": false})

	statuses := blocklistStatuses(t, node)
	if statuses.NodeId != "node-1" || len(statuses.Blocklists) != 3 || statuses.Blocklists[0].BlocklistId != lists["adblock"].Id {
		t.Errorf("the node reports %s", describe(statuses))
	}
	requireStatus(t, "downloading an absent list", http.StatusNotFound, "absent")(node.AdminClient().DownloadBlocklistWithResponse(t.Context(), "absent"))
}

func TestFilteringDoesNotStopTheNodesOwnDownloads(t *testing.T) {
	t.Parallel()
	host := startListHost(t, map[string]string{"/ads": "lists.example\ncdn.example\n"})
	node, _ := startForwarding(t, answerForLists)
	list := createBlocklist(t, node, "ads", host.url("/ads"))
	// The answer 0.0.0.0 would not do, because a connection to it reaches this machine.
	nxdomain := client.FilteringPolicySettingsBlockedAnswer("nxdomain")
	setDefaultPolicy(t, node, createPolicy(t, node, client.FilteringPolicySettings{Name: "p", BlocklistIds: &[]string{list.Id}, BlockedAnswer: &nxdomain}).Id)
	download(t, node, list.Id)
	for _, name := range []string{"lists.example.", "cdn.example."} {
		if got := outcome(askFrom(t, node, stranger, "udp", clientQuery{name: name})); got != "NameError" {
			t.Fatalf("a client asks for %s and gets %q", name, got)
		}
	}

	// Without a connection left to use again, the node has to look the host up.
	host.server.CloseClientConnections()
	host.serve("/ads", "lists.example\ncdn.example\nnews.example\n")
	if got := download(t, node, list.Id); lastError(got) != "" || got.Domains != 3 {
		t.Errorf("after an update, the status is %s", describe(got))
	}
}

func TestBadUpdateLeavesTheLastGoodCopyInUse(t *testing.T) {
	t.Parallel()
	host := startListHost(t, map[string]string{"/ads": "ads.example\nb.example\nc.example\nd.example\ne.example\n"})
	node, _ := startForwarding(t, answerForLists)
	list := createBlocklist(t, node, "ads", host.url("/ads"))
	setDefaultPolicy(t, node, createPolicy(t, node, client.FilteringPolicySettings{Name: "p", BlocklistIds: &[]string{list.Id}}).Id)
	good := download(t, node, list.Id)
	write := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }
	}
	secure := httptest.NewTLSServer(http.NotFoundHandler())
	defer secure.Close()
	for name, test := range map[string]struct {
		answer http.HandlerFunc
		reason string
	}{
		"empty":       {write(""), "no domains"},
		"unparseable": {write("Too many requests, try again later\n"), "no domains"},
		"a web page":  {write("<html>\nads.example\n</html>\n"), "web page"},
		"smaller":     {write("ads.example\nb.example\n"), "only 2 domains"},
		"an error":    {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x.example", http.StatusBadGateway) }, "502"},
		"cut off": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, "x.example\n")
		}, "did not finish"},
		"a dead end": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:1/", http.StatusFound)
		}, "refused"},
		"untrustworthy": {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, secure.URL, http.StatusFound) }, "certificate"},
		"too large": {func(w http.ResponseWriter, _ *http.Request) {
			line := []byte(strings.Repeat("#", 1<<16-1) + "\n")
			for range 1025 {
				if _, err := w.Write(line); err != nil {
					return
				}
			}
			fmt.Fprint(w, "x.example\ny.example\nz.example\n")
		}, "larger than 64 MiB"},
	} {
		host.answerWith(test.answer)
		got := download(t, node, list.Id)
		if !strings.Contains(lastError(got), test.reason) || *got.Version != *good.Version || got.Domains != good.Domains {
			t.Errorf("%s: the status is %s", name, describe(got))
		}
		requireBlocked(t, node, stranger, map[string]bool{"ads.example.": true, "e.example.": true, "x.example.": false})
	}
	node.RequireLogged("a blocklist could not be updated")

	// Another URL is another list, so its size does not matter, and the last
	// good copy stays until it is there.
	replace := func(url string) {
		t.Helper()
		requireStatus(t, "changing the URL", http.StatusOK, url)(node.AdminClient().ReplaceBlocklistWithResponse(t.Context(), list.Id, client.BlocklistSettings{Name: "ads", Url: url}))
	}
	host.answerWith(http.NotFound)
	replace(host.url("/ads#absent"))
	if got := download(t, node, list.Id); !strings.Contains(lastError(got), "404") || got.Domains != good.Domains {
		t.Errorf("while the new URL does not work, the status is %s", describe(got))
	}
	requireBlocked(t, node, stranger, map[string]bool{"ads.example.": true})
	host.serve("/ads", "small.example\n")
	replace(host.url("/ads#small"))
	if got := download(t, node, list.Id); lastError(got) != "" || got.Domains != 1 {
		t.Errorf("after another URL, the status is %s", describe(got))
	}
	requireBlocked(t, node, stranger, map[string]bool{"ads.example.": false, "small.example.": true})
}

func TestSecureListIsNotFetchedOverAnInsecureConnection(t *testing.T) {
	t.Parallel()
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ads.example\n") }))
	defer plain.Close()
	provider := harness.NewIdentityProvider(t)
	config := harness.NewConfig(t)
	config.Env = provider.Trust()
	node := harness.Start(t, config)
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/away" {
			http.Redirect(w, r, plain.URL, http.StatusFound)
			return
		}
		fmt.Fprint(w, "ads.example\n")
	}))
	defer secure.Close()
	if got := download(t, node, createBlocklist(t, node, "stays", secure.URL+"/stays").Id); lastError(got) != "" || got.Domains != 1 {
		t.Errorf("a secure list has the status %s", describe(got))
	}
	if got := download(t, node, createBlocklist(t, node, "away", secure.URL+"/away").Id); !strings.Contains(lastError(got), "from https to http") || got.Version != nil {
		t.Errorf("a list that leaves https has the status %s", describe(got))
	}
}

func TestLastGoodCopyIsUsedStraightAfterARestartWithoutInternet(t *testing.T) {
	t.Parallel()
	host := startListHost(t, map[string]string{"/ads": "ads.example\nother.example\n", "/gone": "retired.example\n"})
	node, _ := startForwarding(t, answerForLists)
	list, gone := createBlocklist(t, node, "ads", host.url("/ads")), createBlocklist(t, node, "gone", host.url("/gone"))
	setDefaultPolicy(t, node, createPolicy(t, node, client.FilteringPolicySettings{Name: "p", BlocklistIds: &[]string{list.Id}}).Id)
	before := download(t, node, list.Id)
	download(t, node, gone.Id)
	requireStatus(t, "unsubscribing", http.StatusNoContent, "")(node.AdminClient().DeleteBlocklistWithResponse(t.Context(), gone.Id))
	host.server.Close()

	node.Restart()
	requireBlocked(t, node, stranger, map[string]bool{"x.ads.example.": true, "retired.example.": false})
	after := download(t, node, list.Id)
	if !reflect.DeepEqual([]any{after.Version, after.Domains, after.DownloadedAt}, []any{before.Version, before.Domains, before.DownloadedAt}) || !strings.Contains(lastError(after), "refused") {
		t.Errorf("after a restart, the status is %s, before it was %s", describe(after), describe(before))
	}
	files, err := os.ReadDir(node.Config.Path("data/blocklists"))
	if err != nil || len(files) != 1 {
		t.Errorf("the node keeps %v, %v", files, err)
	}
}

func TestBlocklistsAreOwnedAPIResources(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, api, other := t.Context(), node.AdminClient(), writer(t, node, "other")
	settings := client.BlocklistSettings{Name: "ads", Url: "http://127.0.0.1:1/ads"}
	list := createBlocklist(t, node, settings.Name, settings.Url)
	requireOwner(t, "the blocklist", list.Owner, emergencyAdmin)
	policy := createPolicy(t, node, client.FilteringPolicySettings{Name: "p", BlocklistIds: &[]string{list.Id}})
	if !reflect.DeepEqual(policy.BlocklistIds, &[]string{list.Id}) {
		t.Errorf("the policy is %s", describe(policy))
	}
	requireStatus(t, "creating the same again", http.StatusOK, list.Id)(api.CreateBlocklistWithResponse(ctx, settings))
	requireStatus(t, "reading it", http.StatusOK, settings.Url)(api.GetBlocklistWithResponse(ctx, list.Id))
	requireStatus(t, "a policy with an absent one", http.StatusUnprocessableEntity, "body.blocklist_ids[0]")(api.CreateFilteringPolicyWithResponse(ctx, client.FilteringPolicySettings{Name: "q", BlocklistIds: &[]string{"none"}}))
	requireStatus(t, "a file as the URL", http.StatusUnprocessableEntity, "body.url")(api.CreateBlocklistWithResponse(ctx, client.BlocklistSettings{Name: "f", Url: "file:///etc/hosts"}))
	requireStatus(t, "deleting it while a policy has it", http.StatusConflict, "take it out of the policy")(api.DeleteBlocklistWithResponse(ctx, list.Id))
	requireStatus(t, "changing another's", http.StatusConflict, "not-owner")(other.ReplaceBlocklistWithResponse(ctx, list.Id, settings))
	requireStatus(t, "taking it over", http.StatusOK, `"other"`)(other.TakeOverBlocklistWithResponse(ctx, list.Id))
	requireStatus(t, "changing it then", http.StatusOK, `"other"`)(other.ReplaceBlocklistWithResponse(ctx, list.Id, settings))
	node.Restart()
	lists, err := node.AdminClient().ListBlocklistsWithResponse(ctx)
	if err != nil || lists.JSON200 == nil || len(lists.JSON200.Blocklists) != 1 {
		t.Fatalf("after a restart: %v, %s", err, lists.Body)
	}
	requireOwner(t, "after a restart, the blocklist", lists.JSON200.Blocklists[0].Owner, tokenOwner("other"))
	if got := blocklistStatuses(t, node).Blocklists; len(got) != 1 || got[0].Version != nil || got[0].Domains != 0 {
		t.Errorf("a list that was never there has the status %s", describe(got))
	}
}
