package test

import (
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func createRule(t *testing.T, node *harness.Node, domain string, upstreams ...client.Upstream) client.ForwardingRule {
	t.Helper()
	response, err := node.AdminClient().CreateForwardingRuleWithResponse(t.Context(), ruleFor(domain, upstreams...))
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON201 == nil {
		t.Fatalf("creating the rule for %s answered %s: %s", domain, response.Status(), response.Body)
	}
	return *response.JSON201
}

func ruleFor(domain string, upstreams ...client.Upstream) client.ForwardingRuleSettings {
	settings := client.ForwardingRuleSettings{Domain: domain}
	for _, u := range upstreams {
		settings.UpstreamIds = append(settings.UpstreamIds, u.Id)
	}
	return settings
}

func listRules(t *testing.T, node *harness.Node) []client.ForwardingRule {
	t.Helper()
	response, err := node.AdminClient().ListForwardingRulesWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("listing the rules answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.ForwardingRules
}

func createUpstreamForRules(t *testing.T, node *harness.Node, name string, u *fakeUpstream) client.Upstream {
	t.Helper()
	only := true
	return createUpstreamWith(t, node, client.UpstreamSettings{Name: name, Address: u.address, OnlyForRules: &only})
}

func TestForwardingRulesSendDomainsToTheirUpstreams(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	general, tailscale, lab := startUpstream(t, answerWith(1)), startUpstream(t, answerWith(2)), startUpstream(t, answerWith(3))
	createUpstream(t, node, "a-general", general.address)
	forTailscale := createUpstreamForRules(t, node, "b-tailscale", tailscale)
	forLab := createUpstreamForRules(t, node, "c-lab", lab)
	createRule(t, node, "TS.net", forTailscale)
	createRule(t, node, "lab.ts.net", forLab)
	createRule(t, node, "168.192.in-addr.arpa", forLab)
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, node, zone.Id, recordSet("nas.home.example", "CNAME", 60, "nas.ts.net."))

	check := func() {
		t.Helper()
		for name, want := range map[string]string{
			"www.example.":              "192.0.2.1",
			"nets.net.":                 "192.0.2.1",
			"ts.net.":                   "192.0.2.2",
			"a.b.ts.NET.":               "192.0.2.2",
			"lab.ts.net.":               "192.0.2.3",
			"nas.lab.ts.net.":           "192.0.2.3",
			"1.1.168.192.in-addr.arpa.": "192.0.2.3",
			"1.1.10.in-addr.arpa.":      "192.0.2.1",
		} {
			requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A "+want)
		}
	}
	check()
	var alias dnsmessage.Message
	if err := alias.Unpack(exchange(t, "udp", node.DNSAddresses[0], clientQuery{name: "nas.home.example."}.pack(t))); err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, alias, "nas.home.example. 60 CNAME nas.ts.net.", "nas.ts.net. 60 A 192.0.2.2")

	rules := listRules(t, node)
	node.Restart()
	if got := listRules(t, node); len(got) != 3 || !reflect.DeepEqual(got, rules) {
		t.Errorf("after a restart the rules are %s, want %s", describe(got), describe(rules))
	}
	check()
}

func TestRuleWhoseUpstreamsAreDownAsksNoOthers(t *testing.T) {
	t.Parallel()
	node, general := startForwarding(t, answerWith(1))
	down := startUpstream(t, func(harness.UpstreamQuery) *dnsmessage.Message { return nil })
	createRule(t, node, "ts.net", createUpstreamForRules(t, node, "tailscale", down))
	for _, name := range []string{"nas.ts.net.", "other.ts.net."} {
		if got := (clientQuery{name: name}).ask(t, node); got.RCode != dnsmessage.RCodeServerFailure {
			t.Errorf("%s answered %+v", name, got)
		}
	}
	general.requireQueries(t, "names of the rule", 0)
}

func TestPlainUpstreamOfARuleIsAskedBesideEncryptedDefaults(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		secure, plain := startSecureUpstream(t, protocol, tlsName, answerWith(1)), startUpstream(t, answerWith(2))
		node := startTrusting(t, secure)
		createUpstreamWith(t, node, secure.settings("secure"))
		createRule(t, node, "ts.net", createUpstream(t, node, "plain", plain.address))
		requireAnswer(t, clientQuery{name: "nas.ts.net."}.ask(t, node), "nas.ts.net. 60 A 192.0.2.2")
		requireAnswer(t, clientQuery{name: "www.example."}.ask(t, node), "www.example. 60 A 192.0.2.1")
		plain.requireQueries(t, "one name of the rule", 1)
	})
}

func TestForwardingRulesAreAPIResources(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, api := t.Context(), node.AdminClient()
	a, b := createUpstream(t, node, "a", "192.0.2.1"), createUpstream(t, node, "b", "192.0.2.2")
	rule := createRule(t, node, "ts.net", a, b)

	requireStatus(t, "creating the same rule again", http.StatusOK, rule.Id)(api.CreateForwardingRuleWithResponse(ctx, ruleFor("ts.net", a, b)))
	requireStatus(t, "another rule for the domain", http.StatusConflict, "body.domain")(api.CreateForwardingRuleWithResponse(ctx, ruleFor("TS.net.", a)))
	requireStatus(t, "a wildcard", http.StatusUnprocessableEntity, "body.domain")(api.CreateForwardingRuleWithResponse(ctx, ruleFor("*.example", a)))
	requireStatus(t, "an absent upstream", http.StatusUnprocessableEntity, "body.upstream_ids[1]")(api.CreateForwardingRuleWithResponse(ctx, ruleFor("example", a, client.Upstream{Id: "none"})))
	requireStatus(t, "deleting an upstream of the rule", http.StatusConflict, "urn:cadastre:problem:upstream-in-rule")(api.DeleteUpstreamWithResponse(ctx, a.Id))

	requireStatus(t, "replacing the rule", http.StatusOK, "example")(api.ReplaceForwardingRuleWithResponse(ctx, rule.Id, ruleFor("example", b)))
	requireStatus(t, "deleting an upstream that is free", http.StatusNoContent, "")(api.DeleteUpstreamWithResponse(ctx, a.Id))
	rule.Domain, rule.UpstreamIds = "example", []string{b.Id}
	if one, err := api.GetForwardingRuleWithResponse(ctx, rule.Id); err != nil || one.JSON200 == nil || !reflect.DeepEqual(*one.JSON200, rule) {
		t.Errorf("reading the rule answered %s, %v", one.Body, err)
	}
	requireStatus(t, "deleting the rule", http.StatusNoContent, "")(api.DeleteForwardingRuleWithResponse(ctx, rule.Id))
	requireStatus(t, "deleting it again", http.StatusNotFound, "")(api.DeleteForwardingRuleWithResponse(ctx, rule.Id))
	requireStatus(t, "reading it", http.StatusNotFound, "")(api.GetForwardingRuleWithResponse(ctx, rule.Id))
}

func TestOnlyTheOwnerChangesRulesAndStaleAnswersUntilATakeover(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, owner := t.Context(), writer(t, node, "opentofu")
	otherToken := createToken(t, node, "script", "admin", inAnHour())
	other := node.Client(harness.WithToken(otherToken.Value))
	settings := ruleFor("ts.net", createUpstream(t, node, "a", "192.0.2.1"))
	created, err := owner.CreateForwardingRuleWithResponse(ctx, settings)
	if err != nil || created.JSON201 == nil {
		t.Fatalf("creating the rule: %v", err)
	}
	rule, age := created.JSON201.Id, client.StaleAnswersSettings{MaxAge: 60}
	staleOwner := func() *client.Owner {
		t.Helper()
		got, err := node.AdminClient().GetStaleAnswersWithResponse(ctx)
		if err != nil || got.JSON200 == nil {
			t.Fatalf("reading the setting for stale answers: %v", err)
		}
		return got.JSON200.Owner
	}
	requireOwner(t, "the default for stale answers", staleOwner(), nil)
	requireStatus(t, "taking the default over", http.StatusNotFound, "default")(owner.TakeOverStaleAnswersWithResponse(ctx))
	requireStatus(t, "replacing the default", http.StatusOK, "")(owner.ReplaceStaleAnswersWithResponse(ctx, age))

	refused := func(what string) func(answer, error) {
		return requireStatus(t, what, http.StatusConflict, `the API token "opentofu"`)
	}
	refused("creating the rule again")(other.CreateForwardingRuleWithResponse(ctx, settings))
	refused("replacing the rule")(other.ReplaceForwardingRuleWithResponse(ctx, rule, settings))
	refused("deleting the rule")(other.DeleteForwardingRuleWithResponse(ctx, rule))
	refused("creating the age")(other.CreateStaleAnswersWithResponse(ctx, age))
	refused("replacing the age")(other.ReplaceStaleAnswersWithResponse(ctx, age))
	refused("resetting the age")(other.ResetStaleAnswersWithResponse(ctx))

	requireStatus(t, "taking the rule over", http.StatusOK, `"script"`)(other.TakeOverForwardingRuleWithResponse(ctx, rule))
	requireStatus(t, "taking the age over", http.StatusOK, `"script"`)(other.TakeOverStaleAnswersWithResponse(ctx))
	requireStatus(t, "taking no rule over", http.StatusNotFound, "")(other.TakeOverForwardingRuleWithResponse(ctx, "none"))
	requireStatus(t, "renaming the token", http.StatusOK, "")(node.AdminClient().ReplaceApiTokenWithResponse(ctx, otherToken.Id,
		client.APITokenSettings{Name: "renamed", Role: "admin", ExpiresAt: inAnHour()}))
	requireOwner(t, "the rule after a rename", listRules(t, node)[0].Owner, tokenOwner("renamed"))
	requireOwner(t, "the age after a rename", staleOwner(), tokenOwner("renamed"))
	requireStatus(t, "deleting the rule after that", http.StatusNoContent, "")(other.DeleteForwardingRuleWithResponse(ctx, rule))
	requireStatus(t, "resetting the age after that", http.StatusNoContent, "")(other.ResetStaleAnswersWithResponse(ctx))
	requireOwner(t, "the age after a reset", staleOwner(), nil)
}

func TestExpiredAnswerIsServedWhileEveryUpstreamIsDown(t *testing.T) {
	t.Parallel()
	var down atomic.Bool
	var last atomic.Int32
	last.Store(1)
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if down.Load() {
			return nil
		}
		return q.Reply(addressRecord(q.Name(), 1, byte(last.Load())))
	})
	ask := func() dnsmessage.Message { return clientQuery{name: "www.example."}.ask(t, node) }
	requireAnswer(t, ask(), "www.example. 1 A 192.0.2.1")
	down.Store(true)
	last.Store(2)

	start := time.Now()
	for len(upstream.queries()) < 2 {
		if time.Since(start) > 30*time.Second {
			t.Fatal("the answer never expired")
		}
		time.Sleep(20 * time.Millisecond)
		got := ask()
		if len(upstream.queries()) > 1 {
			requireAnswer(t, got, "www.example. 30 A 192.0.2.1")
		}
	}
	requireAnswer(t, ask(), "www.example. 30 A 192.0.2.1")

	if scraped := scrape(t, node); !strings.Contains(scraped, queries("NOERROR", "stale")) {
		t.Errorf("no stale answer is counted:\n%s", scraped)
	}

	response, err := node.AdminClient().CreateStaleAnswersWithResponse(t.Context(), client.StaleAnswersSettings{MaxAge: 0})
	requireStatus(t, "forbidding stale answers", http.StatusCreated, "stale-answers")(response, err)
	if got := ask(); got.RCode != dnsmessage.RCodeServerFailure {
		t.Errorf("without stale answers, answered %+v", got)
	}
	requireStatus(t, "an age that is too long", http.StatusUnprocessableEntity, "body.max_age")(
		node.AdminClient().ReplaceStaleAnswersWithResponse(t.Context(), client.StaleAnswersSettings{MaxAge: 604801}))

	down.Store(false)
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if got := ask(); got.RCode == dnsmessage.RCodeSuccess {
			requireAnswer(t, got, "www.example. 1 A 192.0.2.2")
			return
		}
		if time.Since(start) > 30*time.Second {
			t.Fatal("the upstream that returned is never asked")
		}
	}
}
