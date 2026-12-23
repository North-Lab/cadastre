package test

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// Clients ask from these, which are all addresses of this machine.
const (
	tv       = "127.0.0.2"
	desktop  = "127.0.0.3"
	stranger = "127.0.0.9"
)

func createNetwork(t *testing.T, node *harness.Node, name, addressRange string) client.Network {
	t.Helper()
	response, err := node.AdminClient().CreateNetworkWithResponse(t.Context(), client.NetworkSettings{Name: name, AddressRange: addressRange})
	if err != nil || response.JSON201 == nil {
		t.Fatalf("creating the network %s: %v, %s", name, err, response.Body)
	}
	return *response.JSON201
}

func createPolicy(t *testing.T, node *harness.Node, settings client.FilteringPolicySettings) client.FilteringPolicy {
	t.Helper()
	response, err := node.AdminClient().CreateFilteringPolicyWithResponse(t.Context(), settings)
	if err != nil || response.JSON201 == nil {
		t.Fatalf("creating the filtering policy %s: %v, %s", settings.Name, err, response.Body)
	}
	return *response.JSON201
}

func createGroup(t *testing.T, node *harness.Node, settings client.ClientGroupSettings) client.ClientGroup {
	t.Helper()
	response, err := node.AdminClient().CreateClientGroupWithResponse(t.Context(), settings)
	if err != nil || response.JSON201 == nil {
		t.Fatalf("creating the client group %s: %v, %s", settings.Name, err, response.Body)
	}
	return *response.JSON201
}

func setDefaultPolicy(t *testing.T, node *harness.Node, id string) {
	t.Helper()
	requireStatus(t, "setting the default policy", http.StatusOK, id)(node.AdminClient().ReplaceDefaultFilteringPolicyWithResponse(t.Context(), client.DefaultFilteringPolicySettings{FilteringPolicyId: id}))
}

func askFrom(t *testing.T, node *harness.Node, source, network string, q clientQuery) dnsmessage.Message {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(exchangeFrom(t, source, network, node.DNSAddresses[0], q.pack(t))); err != nil {
		t.Fatal(err)
	}
	return m
}

// outcome is the code and the records of the answer section, on one line.
func outcome(m dnsmessage.Message) string {
	return strings.Join(append([]string{strings.TrimPrefix(m.RCode.String(), "RCode")}, show(m.Answers)...), ", ")
}

const (
	blockedAds = "Success, ads.example. 10 A 0.0.0.0"
	publicAds  = "Success, ads.example. 60 A 192.0.2.200"
)

func TestGroupsGetTheirOwnAnswersWhoeverFillsTheCache(t *testing.T) {
	t.Parallel()
	for _, order := range [][]string{{tv, desktop}, {desktop, tv}} {
		node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
			if q.Name() == "alias.example." {
				return q.Reply(cname("alias.example.", 60, "ads.example."), addressRecord("ads.example.", 60, 200))
			}
			return answerPublicly(q)
		})
		home := createNetwork(t, node, "home", "127.0.0.0/29")
		strict := createPolicy(t, node, client.FilteringPolicySettings{Name: "strict", Block: &[]string{"ads.example"}})
		createGroup(t, node, client.ClientGroupSettings{Name: "everyone", NetworkIds: &[]string{home.Id}, FilteringPolicyId: &strict.Id})
		createGroup(t, node, client.ClientGroupSettings{Name: "desktop", AddressRanges: &[]string{desktop + "/32"}})
		// The question ads.example. is blocked before the cache, so only the alias lets
		// the filtered group fill it.
		for asked, want := range map[string]map[string]string{
			"ads.example.":   {tv: blockedAds, desktop: publicAds},
			"alias.example.": {tv: "Success, alias.example. 10 A 0.0.0.0", desktop: "Success, alias.example. 60 CNAME ads.example., ads.example. 60 A 192.0.2.200"},
		} {
			before := len(upstream.queries())
			for range 2 {
				for _, source := range order {
					for _, network := range []string{"udp", "tcp"} {
						if got := outcome(askFrom(t, node, source, network, clientQuery{name: asked})); got != want[source] {
							t.Errorf("%s asks for %s over %s and gets %q, want %q", source, asked, network, got, want[source])
						}
					}
				}
			}
			upstream.requireQueries(t, asked+" for two groups", before+1)
		}

		if got := outcome(askFrom(t, node, stranger, "udp", clientQuery{name: "ads.example."})); got != publicAds {
			t.Errorf("without a default policy, a client in no group gets %q", got)
		}
		setDefaultPolicy(t, node, strict.Id)
		if got := outcome(askFrom(t, node, stranger, "udp", clientQuery{name: "ads.example."})); got != blockedAds {
			t.Errorf("with a default policy, a client in no group gets %q", got)
		}
		if got := outcome(askFrom(t, node, desktop, "udp", clientQuery{name: "ads.example."})); got != publicAds {
			t.Errorf("a group without a policy gets %q from the default", got)
		}
	}
}

func TestBlockedNamesAnswerAsThePolicySays(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if name := q.Name(); strings.HasPrefix(name, "alias.") {
			return q.Reply(cname(name, 60, "middle.example."), cname("middle.example.", 60, "x.ads.example."), addressRecord("x.ads.example.", 60, 1))
		}
		return answerPublicly(q)
	})
	settings := client.FilteringPolicySettings{Name: "mine", Block: &[]string{"Ads.Example"}, Allow: &[]string{"good.ads.example", "alias.allowed.example"}}
	policy := createPolicy(t, node, settings)
	setDefaultPolicy(t, node, policy.Id)
	const soa = "ads.example. 10 SOA ads.example. nobody.invalid. 1 3600 1200 604800 10"
	check := func(name string, recordType dnsmessage.Type, want string) dnsmessage.Message {
		t.Helper()
		got := askFrom(t, node, stranger, "udp", clientQuery{name: name, recordType: recordType, ad: true})
		if outcome(got) != want || got.Authoritative || !got.RecursionAvailable {
			t.Errorf("%s %s answers %q, header %+v, want %q", name, recordType, outcome(got), got.Header, want)
		}
		return got
	}

	check("ads.example.", dnsmessage.TypeA, blockedAds)
	check("X.ADS.example.", dnsmessage.TypeA, "Success, X.ADS.example. 10 A 0.0.0.0")
	check("ads.example.", dnsmessage.TypeAAAA, "Success, ads.example. 10 AAAA ::")
	if got := check("ads.example.", dnsmessage.TypeHTTPS, "Success"); !slices.Equal(show(got.Authorities), []string{soa}) {
		t.Errorf("no data comes with %q", show(got.Authorities))
	}
	upstream.requireQueries(t, "blocked names", 0)
	check("good.ads.example.", dnsmessage.TypeA, "Success, good.ads.example. 60 A 192.0.2.200")
	check("myads.example.", dnsmessage.TypeA, "Success, myads.example. 60 A 192.0.2.200")
	for range 2 {
		check("alias.example.", dnsmessage.TypeA, "Success, alias.example. 10 A 0.0.0.0")
	}
	check("alias.allowed.example.", dnsmessage.TypeA, "Success, alias.allowed.example. 60 CNAME middle.example., middle.example. 60 CNAME x.ads.example., x.ads.example. 60 A 192.0.2.1")

	nxdomain := client.FilteringPolicySettingsBlockedAnswer("nxdomain")
	settings.BlockedAnswer = &nxdomain
	settings.Allow = nil
	requireStatus(t, "asking for NXDOMAIN", http.StatusOK, "nxdomain")(node.AdminClient().ReplaceFilteringPolicyWithResponse(t.Context(), policy.Id, settings))
	for _, recordType := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsmessage.TypeHTTPS} {
		if got := check("ads.example.", recordType, "NameError"); !slices.Equal(show(got.Authorities), []string{soa}) {
			t.Errorf("a name error comes with %q", show(got.Authorities))
		}
	}
	check("alias.example.", dnsmessage.TypeA, "NameError")
	check("good.ads.example.", dnsmessage.TypeA, "NameError")
}

func TestLocalNamesAreNeverFilteredButWhatFallsThroughAnOverlayIs(t *testing.T) {
	t.Parallel()
	node, _ := startForwarding(t, answerPublicly)
	local := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	overlay := createZone(t, node, overlayZone("over.example"))
	createRecordSet(t, node, local.Id, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	createRecordSet(t, node, local.Id, recordSet("cdn.home.example", "CNAME", 60, "cdn.elsewhere.example."))
	createRecordSet(t, node, overlay.Id, recordSet("nas.gone.over.example", "A", 60, "192.0.2.2"))
	nxdomain := client.FilteringPolicySettingsBlockedAnswer("nxdomain")
	setDefaultPolicy(t, node, createPolicy(t, node, client.FilteringPolicySettings{Name: "all", Block: &[]string{"."}, BlockedAnswer: &nxdomain}).Id)
	for name, want := range map[string]string{
		"www.home.example.":      "Success, www.home.example. 60 A 192.0.2.1",
		"cdn.home.example.":      "Success, cdn.home.example. 60 CNAME cdn.elsewhere.example., cdn.elsewhere.example. 60 A 192.0.2.200",
		"nas.gone.over.example.": "Success, nas.gone.over.example. 60 A 192.0.2.2",
		"public.over.example.":   "NameError",
		// A name error would deny the local name below it.
		"gone.over.example.": "Success",
		"elsewhere.example.": "NameError",
	} {
		if got := outcome(askFrom(t, node, stranger, "udp", clientQuery{name: name})); got != want {
			t.Errorf("%s answers %q, want %q", name, got, want)
		}
	}
}

type filteringObjects struct {
	Networks []client.Network
	Groups   []client.ClientGroup
	Policies []client.FilteringPolicy
	Default  client.DefaultFilteringPolicy
}

func readFiltering(t *testing.T, node *harness.Node) filteringObjects {
	t.Helper()
	ctx, api := t.Context(), node.AdminClient()
	networks, err1 := api.ListNetworksWithResponse(ctx)
	groups, err2 := api.ListClientGroupsWithResponse(ctx)
	policies, err3 := api.ListFilteringPoliciesWithResponse(ctx)
	fallback, err4 := api.GetDefaultFilteringPolicyWithResponse(ctx)
	for _, err := range []error{err1, err2, err3, err4} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if networks.JSON200 == nil || groups.JSON200 == nil || policies.JSON200 == nil || fallback.JSON200 == nil {
		t.Fatalf("reading answered %s, %s, %s, %s", networks.Body, groups.Body, policies.Body, fallback.Body)
	}
	return filteringObjects{networks.JSON200.Networks, groups.JSON200.ClientGroups, policies.JSON200.FilteringPolicies, *fallback.JSON200}
}

func TestFilteringObjectsAreAPIResourcesThatSurviveARestart(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, api := t.Context(), node.AdminClient()
	if empty := readFiltering(t, node); len(empty.Networks)+len(empty.Groups)+len(empty.Policies) != 0 || empty.Default.FilteringPolicyId != nil || empty.Default.Owner != nil {
		t.Errorf("a new cluster has %s", describe(empty))
	}
	lan := createNetwork(t, node, "lan", "2001:DB8::/32")
	family := createPolicy(t, node, client.FilteringPolicySettings{Name: "family", Block: &[]string{"Ads.example."}})
	if *family.BlockedAnswer != "zero-address" || !reflect.DeepEqual(*family.Allow, []string{}) || !reflect.DeepEqual(*family.Block, []string{"Ads.example."}) {
		t.Errorf("the policy is %s", describe(family))
	}
	everyone := createGroup(t, node, client.ClientGroupSettings{Name: "everyone", NetworkIds: &[]string{lan.Id}, FilteringPolicyId: &family.Id})
	setDefaultPolicy(t, node, family.Id)

	lanSettings := client.NetworkSettings{Name: "lan", AddressRange: "2001:DB8::/32"}
	requireStatus(t, "creating the same network again", http.StatusOK, lan.Id)(api.CreateNetworkWithResponse(ctx, lanSettings))
	requireStatus(t, "creating the same policy again", http.StatusOK, family.Id)(api.CreateFilteringPolicyWithResponse(ctx, client.FilteringPolicySettings{Name: "family", Block: &[]string{"Ads.example."}}))
	requireStatus(t, "creating the same group again", http.StatusOK, everyone.Id)(api.CreateClientGroupWithResponse(ctx, client.ClientGroupSettings{Name: "everyone", NetworkIds: &[]string{lan.Id}, FilteringPolicyId: &family.Id}))
	requireStatus(t, "reading a network", http.StatusOK, "2001:DB8::/32")(api.GetNetworkWithResponse(ctx, lan.Id))
	requireStatus(t, "reading a group", http.StatusOK, lan.Id)(api.GetClientGroupWithResponse(ctx, everyone.Id))
	requireStatus(t, "reading a policy", http.StatusOK, "Ads.example.")(api.GetFilteringPolicyWithResponse(ctx, family.Id))
	requireStatus(t, "a wildcard entry", http.StatusUnprocessableEntity, "body.block[0]")(api.CreateFilteringPolicyWithResponse(ctx, client.FilteringPolicySettings{Name: "wild", Block: &[]string{"*.example"}}))
	requireStatus(t, "deleting a network in use", http.StatusConflict, "everyone")(api.DeleteNetworkWithResponse(ctx, lan.Id))
	requireStatus(t, "deleting a policy in use", http.StatusConflict, "everyone")(api.DeleteFilteringPolicyWithResponse(ctx, family.Id))

	before := readFiltering(t, node)
	node.Restart()
	if after := readFiltering(t, node); !reflect.DeepEqual(after, before) {
		t.Errorf("after a restart there are %s, want %s", describe(after), describe(before))
	}

	api = node.AdminClient()
	for _, code := range []int{http.StatusNoContent, http.StatusNotFound} {
		requireStatus(t, "deleting the group", code, "")(api.DeleteClientGroupWithResponse(ctx, everyone.Id))
	}
	requireStatus(t, "deleting the network", http.StatusNoContent, "")(api.DeleteNetworkWithResponse(ctx, lan.Id))
	requireStatus(t, "deleting the default policy", http.StatusConflict, "the default")(api.DeleteFilteringPolicyWithResponse(ctx, family.Id))
	requireStatus(t, "resetting the default", http.StatusNoContent, "")(api.ResetDefaultFilteringPolicyWithResponse(ctx))
	requireStatus(t, "deleting the policy", http.StatusNoContent, "")(api.DeleteFilteringPolicyWithResponse(ctx, family.Id))
}

func TestOnlyTheOwnerChangesFilteringUntilATakeover(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx := t.Context()
	otherToken := createToken(t, node, "other", "admin", inAnHour())
	other := node.Client(harness.WithToken(otherToken.Value))
	networkSettings := client.NetworkSettings{Name: "lan", AddressRange: "10.0.0.0/8"}
	groupSettings := client.ClientGroupSettings{Name: "everyone"}
	policySettings := client.FilteringPolicySettings{Name: "family"}
	network := createNetwork(t, node, "lan", "10.0.0.0/8").Id
	group, policy := createGroup(t, node, groupSettings).Id, createPolicy(t, node, policySettings).Id
	fallback := client.DefaultFilteringPolicySettings{FilteringPolicyId: policy}
	requireStatus(t, "taking no default over", http.StatusNotFound, "nobody")(other.TakeOverDefaultFilteringPolicyWithResponse(ctx))
	requireStatus(t, "creating the default", http.StatusCreated, "emergency-admin")(node.AdminClient().CreateDefaultFilteringPolicyWithResponse(ctx, fallback))
	requireStatus(t, "creating it again", http.StatusConflict, "already set")(node.AdminClient().CreateDefaultFilteringPolicyWithResponse(ctx, fallback))

	change := func(code int, reason string) {
		t.Helper()
		requireStatus(t, "replacing the network", code, reason)(other.ReplaceNetworkWithResponse(ctx, network, networkSettings))
		requireStatus(t, "replacing the group", code, reason)(other.ReplaceClientGroupWithResponse(ctx, group, groupSettings))
		requireStatus(t, "replacing the policy", code, reason)(other.ReplaceFilteringPolicyWithResponse(ctx, policy, policySettings))
		requireStatus(t, "replacing the default", code, reason)(other.ReplaceDefaultFilteringPolicyWithResponse(ctx, fallback))
	}
	change(http.StatusConflict, "urn:cadastre:problem:not-owner")
	requireStatus(t, "taking the network over", http.StatusOK, `"other"`)(other.TakeOverNetworkWithResponse(ctx, network))
	requireStatus(t, "taking the group over", http.StatusOK, `"other"`)(other.TakeOverClientGroupWithResponse(ctx, group))
	requireStatus(t, "taking the policy over", http.StatusOK, `"other"`)(other.TakeOverFilteringPolicyWithResponse(ctx, policy))
	requireStatus(t, "taking the default over", http.StatusOK, `"other"`)(other.TakeOverDefaultFilteringPolicyWithResponse(ctx))
	change(http.StatusOK, `"other"`)

	requireStatus(t, "renaming the token", http.StatusOK, "")(node.AdminClient().ReplaceApiTokenWithResponse(ctx, otherToken.Id,
		client.APITokenSettings{Name: "renamed", Role: "admin", ExpiresAt: inAnHour()}))
	held := readFiltering(t, node)
	for what, owner := range map[string]*client.Owner{
		"the network": held.Networks[0].Owner, "the group": held.Groups[0].Owner, "the policy": held.Policies[0].Owner, "the default": held.Default.Owner,
	} {
		requireOwner(t, what+" after a rename", owner, tokenOwner("renamed"))
	}
	change(http.StatusOK, `"renamed"`)
}
