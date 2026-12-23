package test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
)

const filtering = `
resource "cadastre_network" "lan" {
  name          = "lan"
  address_range = "192.168.0.0/16"
}

resource "cadastre_filtering_policy" "family" {
  name  = "family"
  block = ["ads.example", "tracker.example"]
}

resource "cadastre_client_group" "everyone" {
  name                = "everyone"
  network_ids         = [cadastre_network.lan.id]
  filtering_policy_id = cadastre_filtering_policy.family.id
}

resource "cadastre_default_filtering_policy" "this" {
  filtering_policy_id = cadastre_filtering_policy.family.id
}
`

func TestTofuManagesFiltering(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, filtering)
	tofu.Apply()
	created := readFiltering(t, node)
	if len(created.Networks) != 1 || len(created.Groups) != 1 || len(created.Policies) != 1 || created.Default.FilteringPolicyId == nil {
		t.Fatalf("OpenTofu created %s", describe(created))
	}

	tofu.Write(strings.Replace(filtering, `"ads.example", "tracker.example"`, `"tracker.example", "ads.example"`, 1))
	requirePlan(t, tofu, map[string]string{})
	changed := strings.NewReplacer(
		`"ads.example", "tracker.example"]`, `"ads.example"]`+"\n  allow = [\"good.ads.example\"]\n  blocked_answer = \"nxdomain\"",
		`"192.168.0.0/16"`, `"2001:DB8::/32"`,
		`"everyone"
  network_ids `, `"all"
  address_ranges = ["10.0.0.0/8"]
  network_ids `,
	).Replace(filtering)
	tofu.Write(changed)
	requirePlan(t, tofu, map[string]string{"cadastre_network.lan": "update", "cadastre_filtering_policy.family": "update", "cadastre_client_group.everyone": "update"})
	tofu.Apply()
	got := readFiltering(t, node)
	nxdomain := client.FilteringPolicyBlockedAnswer("nxdomain")
	want := filteringObjects{
		Networks: []client.Network{{Id: created.Networks[0].Id, Name: "lan", AddressRange: "2001:DB8::/32", Owner: emergencyAdmin}},
		Groups: []client.ClientGroup{{Id: created.Groups[0].Id, Name: "all", NetworkIds: &[]string{created.Networks[0].Id},
			AddressRanges: &[]string{"10.0.0.0/8"}, FilteringPolicyId: &created.Policies[0].Id, Owner: emergencyAdmin}},
		Policies: []client.FilteringPolicy{{Id: created.Policies[0].Id, Name: "family", Block: &[]string{"ads.example"},
			Allow: &[]string{"good.ads.example"}, BlocklistIds: &[]string{}, BlockedAnswer: &nxdomain, Owner: emergencyAdmin}},
		Default: created.Default,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("after a change there are %s, want %s", describe(got), describe(want))
	}

	addresses := map[string]string{
		"cadastre_network.lan": "lan", "cadastre_filtering_policy.family": "family",
		"cadastre_client_group.everyone": "all", "cadastre_default_filtering_policy.this": "default-filtering-policy",
	}
	for address := range addresses {
		tofu.MustRun("state", "rm", address)
	}
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 2 || !strings.Contains(errs[0].Detail, "import") || !strings.Contains(errs[1].Detail, "import") {
		t.Errorf("creating what exists: %+v", errs)
	}
	for address, name := range addresses {
		tofu.MustRun("import", address, name)
	}
	tofu.RequireEmptyPlan()
	for address, id := range map[string]string{
		"cadastre_network.lan": want.Networks[0].Id, "cadastre_filtering_policy.family": want.Policies[0].Id, "cadastre_client_group.everyone": want.Groups[0].Id,
	} {
		tofu.MustRun("state", "rm", address)
		tofu.MustRun("import", address, id)
		if result := tofu.Run("import", "-no-color", strings.Replace(address, ".", ".x", 1), "none"); result.Code == 0 {
			t.Errorf("importing an absent %s worked", address)
		}
	}
	tofu.RequireEmptyPlan()

	// Without the optional settings, everything goes back to its default.
	tofu.Write(filtering)
	tofu.Apply()
	requireStatus(t, "resetting the default outside OpenTofu", http.StatusNoContent, "")(node.AdminClient().ResetDefaultFilteringPolicyWithResponse(t.Context()))
	requirePlan(t, tofu, map[string]string{"cadastre_default_filtering_policy.this": "create"})
	if result := tofu.Run("import", "-no-color", "cadastre_default_filtering_policy.other", "default-filtering-policy"); result.Code == 0 {
		t.Error("importing a default that is not set worked")
	}
	tofu.Apply()
	tofu.MustRun("destroy", "-auto-approve")
	if left := readFiltering(t, node); len(left.Networks)+len(left.Groups)+len(left.Policies) != 0 || left.Default.FilteringPolicyId != nil {
		t.Errorf("after a destroy there are %s", describe(left))
	}
}

func TestTofuShowsFilteringMistakesInThePlan(t *testing.T) {
	t.Parallel()
	_, tofu := startWithTofu(t, filtering)
	for reason, change := range map[string][2]string{
		"did you mean 192.168.0.0/16": {"192.168.0.0/16", "192.168.0.1/16"},
		"write tracker.example":       {"tracker.example", "*.tracker.example"},
		"use zero-address":            {`["ads.example", "tracker.example"]`, `["ads.example"]` + "\n  blocked_answer = \"refused\""},
		"it is empty":                 {"  filtering_policy_id = cadastre_filtering_policy.family.id\n}\n\nresource \"cadastre_default", "  filtering_policy_id = \"\"\n}\n\nresource \"cadastre_default"},
		"delete the default instead":  {"\"this\" {\n  filtering_policy_id = cadastre_filtering_policy.family.id", "\"this\" {\n  filtering_policy_id = \"\""},
		// The group's network is not known yet.
		"is not an address range": {"network_ids  ", "address_ranges = [\"192.0.2.1\"]\n  network_ids  "},
	} {
		tofu.Write(strings.Replace(filtering, change[0], change[1], 1))
		if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(strings.Join(strings.Fields(errs[0].Detail), " "), reason) || errs[0].Snippet.Code == "" {
			t.Errorf("want %q: %+v", reason, errs)
		}
	}
}

func TestTofuTakesOverFilteringOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, filtering)
	tofu.Apply()
	ctx, other, held := t.Context(), writer(t, node, "other"), readFiltering(t, node)
	take := func() {
		t.Helper()
		requireStatus(t, "taking the network over", http.StatusOK, "")(other.TakeOverNetworkWithResponse(ctx, held.Networks[0].Id))
		requireStatus(t, "taking the group over", http.StatusOK, "")(other.TakeOverClientGroupWithResponse(ctx, held.Groups[0].Id))
		requireStatus(t, "taking the policy over", http.StatusOK, "")(other.TakeOverFilteringPolicyWithResponse(ctx, held.Policies[0].Id))
		requireStatus(t, "taking the default over", http.StatusOK, "")(other.TakeOverDefaultFilteringPolicyWithResponse(ctx))
	}
	take()
	// Dependencies come later, so only the group and the default are tried.
	errs := tofu.Refused("destroy", "-auto-approve")
	for _, err := range errs {
		if !strings.Contains(err.Detail, "takeover = true") {
			t.Errorf("a destroy without a takeover: %+v", err)
		}
	}
	if len(errs) != 2 {
		t.Errorf("a destroy without a takeover: %+v", errs)
	}
	tofu.Write(strings.ReplaceAll(filtering, "\n}\n", "\n  takeover = true\n}\n"))
	tofu.Apply()
	take()
	tofu.MustRun("destroy", "-auto-approve")
	if left := readFiltering(t, node); len(left.Networks)+len(left.Groups)+len(left.Policies) != 0 {
		t.Errorf("after a destroy there are %s", describe(left))
	}
}

// The documentation gives this as the way to remove a network and what uses it at once.
func TestTofuRemovesANetworkFromAGroupAndDeletesIt(t *testing.T) {
	t.Parallel()
	const beforeDestroy = "\n  lifecycle {\n    create_before_destroy = true\n  }\n}\n"
	config := strings.Replace(filtering, "\n}\n", beforeDestroy, 1)
	node, tofu := startWithTofu(t, config)
	tofu.Apply()
	_, withoutNetwork, _ := strings.Cut(config, beforeDestroy)
	tofu.Write(strings.Replace(withoutNetwork, "[cadastre_network.lan.id]", "[]", 1))
	tofu.Apply()
	if left := readFiltering(t, node); len(left.Networks) != 0 || len(left.Groups) != 1 {
		t.Errorf("there are %s", describe(left))
	}
}
