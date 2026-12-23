package test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func with(setting, config string) string {
	return strings.Replace(config, "\n}\n", "\n  "+setting+"\n}\n", 1)
}

// inZone names the zone by its ID, so that OpenTofu goes on with the record set
// when it cannot change the zone.
func inZone(id, config string) string {
	return strings.Replace(config, "cadastre_zone.home.id", `"`+id+`"`, 1)
}

func TestTofuTakesOverOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, "")
	tofu.Setenv("CADASTRE_PASSWORD", "")
	tofu.Setenv("CADASTRE_TOKEN", createToken(t, node, "opentofu", "admin", inAnHour()).Value)
	refresh := int32(1)
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example", Soa: &client.SOA{Refresh: &refresh}}).Id
	tofu.Write(homeZone + inZone(zone, www) + dashboardToken)
	createRecordSet(t, node, zone, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	createToken(t, node, "dashboard", "admin", "2999-01-31T00:00:00.0+01:00")
	tofu.MustRun("import", "cadastre_zone.home", "home.example")
	tofu.MustRun("import", "cadastre_record_set.www", "home.example www.home.example A")
	tofu.MustRun("import", "cadastre_api_token.dashboard", "dashboard")

	for _, command := range []string{"apply", "destroy"} {
		errs := tofu.Refused(command, "-auto-approve")
		for _, err := range errs {
			if !strings.Contains(err.Detail, "the emergency admin") || !strings.Contains(err.Detail, "takeover = true") {
				t.Errorf("%s without a takeover: %+v", command, err)
			}
		}
		if len(errs) != 3 {
			t.Errorf("%s without a takeover: %+v", command, errs)
		}
	}
	requireOwner(t, "the record set", listRecordSets(t, node, zone)[0].Owner, emergencyAdmin)

	const takeover = "takeover = true"
	taking := with(takeover, homeZone) + with(takeover, www) + with(takeover, dashboardToken)
	tofu.Write(taking)
	tofu.Apply()
	mine := tokenOwner("opentofu")
	check := func() {
		t.Helper()
		requireOwner(t, "the zone", listZones(t, node)[0].Owner, mine)
		requireOwner(t, "the record set", listRecordSets(t, node, zone)[0].Owner, mine)
		tokens, _ := listTokens(t, node)
		requireOwner(t, "the token", tokens[0].Owner, mine)
	}
	check()
	tofu.Write(homeZone + www + dashboardToken)
	tofu.Apply()
	check()

	tofu.Write(homeZone + www + strings.Replace(dashboardToken, `= "dashboard"`, `= "opentofu"`, 1))
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "already exists") || strings.Contains(errs[0].Detail, "takeover") {
		t.Errorf("with a name that is taken: %+v", errs)
	}

	tofu.Write(taking)
	tofu.Apply()
	set := listRecordSets(t, node, zone)[0].Id
	tokens, _ := listTokens(t, node)
	admin := node.AdminClient()
	requireStatus(t, "taking the zone back", http.StatusOK, "")(admin.TakeOverZoneWithResponse(t.Context(), zone))
	requireStatus(t, "taking the record set back", http.StatusOK, "")(admin.TakeOverRecordSetWithResponse(t.Context(), zone, set))
	requireStatus(t, "taking the token back", http.StatusOK, "")(admin.TakeOverApiTokenWithResponse(t.Context(), tokens[0].Id))
	tofu.MustRun("destroy", "-auto-approve")
	if zones := listZones(t, node); len(zones) != 0 {
		t.Errorf("after a destroy there are still %+v", zones)
	}
	if tokens, _ := listTokens(t, node); len(tokens) != 1 || tokens[0].Name != "opentofu" {
		t.Errorf("after a destroy the tokens are %+v, want only the one of OpenTofu", tokens)
	}
}

func TestTofuTakesOverSettingsOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, quad9+access)
	other := writer(t, node, "other")
	ctx := t.Context()
	ranges := client.ClientAccessSettings{AllowedRanges: []string{"127.0.0.0/8"}}
	requireStatus(t, "creating the upstream", http.StatusCreated, "")(other.CreateUpstreamWithResponse(ctx, client.UpstreamSettings{Name: "quad9", Address: "192.0.2.53"}))
	requireStatus(t, "setting client access", http.StatusCreated, "")(other.CreateClientAccessWithResponse(ctx, ranges))
	refused := func(what string, reason string, args ...string) {
		t.Helper()
		errs := tofu.Refused(args...)
		for _, err := range errs {
			if !strings.Contains(err.Detail, `the API token "other"`) || !strings.Contains(err.Detail, reason) {
				t.Errorf("%s: %+v", what, err)
			}
		}
		if len(errs) != 2 {
			t.Errorf("%s: %d errors, want 2: %+v", what, len(errs), errs)
		}
	}
	refused("creating what exists", "import", "apply", "-auto-approve")
	tofu.MustRun("import", "cadastre_upstream.quad9", "quad9")
	tofu.MustRun("import", "cadastre_client_access.lab", "client-access")
	refused("a change without a takeover", "takeover = true", "apply", "-auto-approve")
	refused("a destroy without a takeover", "takeover = true", "destroy", "-auto-approve")

	const takeover = "takeover = true"
	tofu.Write(with(takeover, quad9) + with(takeover, access))
	tofu.Apply()
	requireOwner(t, "the upstream", listUpstreams(t, node)[0].Owner, emergencyAdmin)

	// The defaults belong to nobody, so there is nothing to take over.
	requireStatus(t, "resetting client access", http.StatusNoContent, "")(node.AdminClient().ResetClientAccessWithResponse(ctx))
	tofu.Apply()

	requireStatus(t, "taking the upstream back", http.StatusOK, "")(other.TakeOverUpstreamWithResponse(ctx, listUpstreams(t, node)[0].Id))
	requireStatus(t, "taking client access back", http.StatusOK, "")(other.TakeOverClientAccessWithResponse(ctx))
	tofu.MustRun("destroy", "-auto-approve")
	if got := listUpstreams(t, node); len(got) != 0 {
		t.Errorf("after a destroy the upstreams are %+v", got)
	}
	if got := allowedRanges(t, node); len(got) == 2 {
		t.Errorf("after a destroy the ranges are still %q", got)
	}
}

func TestTofuAsksForAnImportOfWhatOthersMade(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, "")
	other := writer(t, node, "other")
	ctx := t.Context()
	created, err := other.CreateZoneWithResponse(ctx, client.ZoneSettings{Name: "home.example"})
	if err != nil || created.JSON201 == nil {
		t.Fatalf("creating the zone: %v", err)
	}
	zone := created.JSON201.Id
	requireStatus(t, "creating the record set", http.StatusCreated, "")(other.CreateRecordSetWithResponse(ctx, zone, recordSet("www.home.example", "A", 60, "192.0.2.1")))
	requireStatus(t, "creating the token", http.StatusCreated, "")(other.CreateApiTokenWithResponse(ctx, client.APITokenSettings{Name: "dashboard", Role: "read-only", ExpiresAt: inAnHour()}))

	const takeover = "takeover = true"
	alias := strings.NewReplacer(`"www" {`, `"alias" {`, `"A"`, `"CNAME"`, `"192.0.2.10", "192.0.2.11"`, `"web.home.example."`).Replace(www)
	tofu.Write(with(takeover, homeZone) + with(takeover, inZone(zone, www)) + with(takeover, dashboardToken) + inZone(zone, alias))
	details := map[string]string{}
	for _, err := range tofu.Refused("apply", "-auto-approve") {
		details[err.Address] = err.Detail
	}
	for _, address := range []string{"cadastre_zone.home", "cadastre_record_set.www", "cadastre_api_token.dashboard"} {
		if detail := details[address]; !strings.Contains(detail, `the API token "other"`) || !strings.Contains(detail, "import it first") {
			t.Errorf("creating %s: %q", address, detail)
		}
	}
	if detail, refused := details["cadastre_record_set.alias"]; !refused || strings.Contains(detail, "import") {
		t.Errorf("creating a CNAME beside the record set of another: %q", detail)
	}
}

func TestTofuDeletesRecordSetsOfOthersOnlyByForce(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone)
	tofu.Apply()
	zone := listZones(t, node)[0].Id
	externalDNS := node.Client(harness.WithToken(createToken(t, node, "external-dns", "admin", inAnHour()).Value))
	requireStatus(t, "creating a record set", http.StatusCreated, "")(
		externalDNS.CreateRecordSetWithResponse(t.Context(), zone, recordSet("a.home.example", "A", 60, "192.0.2.1")))
	if errs := tofu.Refused("destroy", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, `the API token "external-dns"`) ||
		!strings.Contains(errs[0].Detail, "force_destroy = true") || strings.Contains(errs[0].Detail, "takeover") {
		t.Errorf("without force: %+v", errs)
	}
	tofu.Write(with("force_destroy = true", homeZone))
	tofu.Apply()
	tofu.MustRun("destroy", "-auto-approve")
	if zones := listZones(t, node); len(zones) != 0 {
		t.Errorf("after a destroy there are still %+v", zones)
	}
}
