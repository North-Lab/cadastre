package test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
)

const tailnet = `
resource "cadastre_upstream" "tailscale" {
  name           = "tailscale"
  address        = "100.100.100.100"
  only_for_rules = true
}
`

const tailnetRule = `
resource "cadastre_forwarding_rule" "tailnet" {
  domain       = "ts.net"
  upstream_ids = [cadastre_upstream.tailscale.id]
}
`

func TestTofuManagesForwardingRules(t *testing.T) {
	t.Parallel()
	both := strings.Replace(tailnetRule, "tailscale.id", "tailscale.id, cadastre_upstream.quad9.id", 1)
	node, tofu := startWithTofu(t, strings.Replace(tailnet+tailnetRule, `"ts.net"`, `"*.ts.net"`, 1))
	// The upstream does not exist yet, so its ID is not known.
	if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, `write "ts.net"`) || !strings.Contains(errs[0].Snippet.Code, "domain") {
		t.Errorf("a wildcard: %+v", errs)
	}
	tofu.Write(quad9 + tailnet + both)
	tofu.Apply()
	upstreams, rule := listUpstreams(t, node), listRules(t, node)[0]
	if only := upstreams[1].OnlyForRules; only == nil || !*only || len(rule.UpstreamIds) != 2 {
		t.Errorf("the upstreams are %s, and the rule %s", describe(upstreams), describe(rule))
	}

	tofu.Write(quad9 + tailnet + strings.Replace(tailnetRule, "ts.net", "TS.net.", 1))
	requirePlan(t, tofu, map[string]string{"cadastre_forwarding_rule.tailnet": "update"})
	tofu.Apply()
	if got := listRules(t, node)[0]; got.Id != rule.Id || got.Domain != "TS.net." || !slices.Equal(got.UpstreamIds, []string{upstreams[1].Id}) {
		t.Errorf("after a change the rule is %s", describe(got))
	}
	tofu.Write(quad9 + tailnet + strings.Replace(tailnetRule, "[cadastre_upstream.tailscale.id]", "[]", 1))
	if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "at least one") {
		t.Errorf("no upstreams: %+v", errs)
	}

	tofu.Write(quad9 + tailnet + strings.Replace(tailnetRule, "ts.net", "TS.net.", 1))
	for _, id := range []string{"ts.net", rule.Id} {
		tofu.MustRun("state", "rm", "cadastre_forwarding_rule.tailnet")
		tofu.MustRun("import", "cadastre_forwarding_rule.tailnet", id)
		tofu.RequireEmptyPlan()
	}
	tofu.MustRun("state", "rm", "cadastre_forwarding_rule.tailnet")
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("creating a rule that exists: %+v", errs)
	}
	if result := tofu.Run("import", "-no-color", "cadastre_forwarding_rule.tailnet", "none"); result.Code == 0 || !strings.Contains(result.Stderr, `"none"`) {
		t.Errorf("importing an absent rule exited with %d: %s", result.Code, result.Stderr)
	}
	tofu.MustRun("import", "cadastre_forwarding_rule.tailnet", "ts.net")
	tofu.MustRun("destroy", "-auto-approve")
	if rules, upstreams := listRules(t, node), listUpstreams(t, node); len(rules)+len(upstreams) != 0 {
		t.Errorf("after a destroy there are %s and %s", describe(rules), describe(upstreams))
	}
}

func TestTofuRemovesAnUpstreamFromARuleAndDeletesIt(t *testing.T) {
	t.Parallel()
	const lifecycle = "lifecycle {\n    create_before_destroy = true\n  }"
	both := strings.Replace(tailnetRule, "tailscale.id", "tailscale.id, cadastre_upstream.quad9.id", 1)
	node, tofu := startWithTofu(t, quad9+tailnet+both)
	tofu.Apply()
	tofu.Write(tailnet + tailnetRule)
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, `"ts.net"`) || !strings.Contains(errs[0].Detail, "create_before_destroy") {
		t.Errorf("without create_before_destroy: %+v", errs)
	}
	tofu.Write(with(lifecycle, quad9) + tailnet + both)
	tofu.Apply()
	tofu.Write(tailnet + tailnetRule)
	tofu.Apply()
	if got := listUpstreams(t, node); len(got) != 1 {
		t.Errorf("the upstreams are %s", describe(got))
	}
}

const staleAnswers = `
resource "cadastre_stale_answers" "lab" {
  max_age = 259200
}
`

func TestTofuManagesStaleAnswers(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, staleAnswers)
	maxAge := func() int32 {
		t.Helper()
		got, err := node.AdminClient().GetStaleAnswersWithResponse(t.Context())
		if err != nil || got.JSON200 == nil {
			t.Fatalf("reading the setting: %v", err)
		}
		return got.JSON200.MaxAge
	}
	tofu.Apply()
	if got := maxAge(); got != 259200 {
		t.Errorf("the age is %d", got)
	}
	for age, reason := range map[string]string{"604801": "7 days", "-1": "negative"} {
		tofu.Write(strings.Replace(staleAnswers, "259200", age, 1))
		if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, reason) || !strings.Contains(errs[0].Snippet.Code, "max_age") {
			t.Errorf("the age %s: %+v", age, errs)
		}
	}
	never := strings.Replace(staleAnswers, "259200", "0", 1)
	tofu.Write(never)
	requirePlan(t, tofu, map[string]string{"cadastre_stale_answers.lab": "update"})
	tofu.Apply()

	tofu.MustRun("state", "rm", "cadastre_stale_answers.lab")
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("creating what is set: %+v", errs)
	}
	if result := tofu.Run("import", "-no-color", "cadastre_stale_answers.lab", "other"); result.Code == 0 || !strings.Contains(result.Stderr, "stale-answers") {
		t.Errorf("importing with another ID exited with %d: %s", result.Code, result.Stderr)
	}
	tofu.MustRun("import", "cadastre_stale_answers.lab", "stale-answers")
	tofu.RequireEmptyPlan()
	tofu.MustRun("destroy", "-auto-approve")
	if got := maxAge(); got != 86400 {
		t.Errorf("after a destroy the age is %d", got)
	}
}

func TestTofuTakesOverRulesAndStaleAnswersOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, tailnet+tailnetRule+staleAnswers)
	tofu.Apply()
	other, ctx := writer(t, node, "other"), t.Context()
	requireStatus(t, "taking the rule", http.StatusOK, "")(other.TakeOverForwardingRuleWithResponse(ctx, listRules(t, node)[0].Id))
	requireStatus(t, "taking the age", http.StatusOK, "")(other.TakeOverStaleAnswersWithResponse(ctx))
	requireStatus(t, "changing the age", http.StatusOK, "")(other.ReplaceStaleAnswersWithResponse(ctx, client.StaleAnswersSettings{MaxAge: 1}))
	moved := strings.Replace(tailnetRule, "ts.net", "beta.tailscale.net", 1)
	tofu.Write(tailnet + moved + staleAnswers)
	errs := tofu.Refused("apply", "-auto-approve")
	for _, err := range errs {
		if !strings.Contains(err.Detail, `the API token "other"`) || !strings.Contains(err.Detail, "takeover = true") {
			t.Errorf("without a takeover: %+v", err)
		}
	}
	if len(errs) != 2 {
		t.Errorf("without a takeover: %d errors, want 2: %+v", len(errs), errs)
	}
	const takeover = "takeover = true"
	tofu.Write(tailnet + with(takeover, moved) + with(takeover, staleAnswers))
	tofu.Apply()
	requireOwner(t, "the rule", listRules(t, node)[0].Owner, emergencyAdmin)
	requireStatus(t, "taking the rule back", http.StatusOK, "")(other.TakeOverForwardingRuleWithResponse(ctx, listRules(t, node)[0].Id))
	requireStatus(t, "taking the age back", http.StatusOK, "")(other.TakeOverStaleAnswersWithResponse(ctx))
	tofu.MustRun("destroy", "-auto-approve")
}
