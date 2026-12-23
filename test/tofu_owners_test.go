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

func TestTofuTakesOverOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+www+dashboardToken)
	tofu.Setenv("CADASTRE_PASSWORD", "")
	tofu.Setenv("CADASTRE_TOKEN", createToken(t, node, "opentofu", "admin", inAnHour()).Value)
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	createRecordSet(t, node, zone, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	createToken(t, node, "dashboard", "admin", "2999-01-31T00:00:00.0+01:00")
	tofu.MustRun("import", "cadastre_zone.home", "home.example")
	tofu.MustRun("import", "cadastre_record_set.www", "home.example www.home.example A")
	tofu.MustRun("import", "cadastre_api_token.dashboard", "dashboard")

	for _, command := range []string{"apply", "destroy"} {
		errs := tofu.Refused(command, "-auto-approve")
		for _, err := range errs {
			if !strings.Contains(err.Detail, "the emergency admin") {
				t.Errorf("%s without a takeover: %+v", command, err)
			}
		}
		if len(errs) < 2 {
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

	tofu.Write(taking)
	tofu.Apply()
	set := listRecordSets(t, node, zone)[0].Id
	requireAnswer(t, "taking the record set back", http.StatusOK, "")(node.AdminClient().TakeOverRecordSetWithResponse(t.Context(), zone, set))
	tofu.MustRun("destroy", "-auto-approve")
	if zones := listZones(t, node); len(zones) != 0 {
		t.Errorf("after a destroy there are still %+v", zones)
	}
}

func TestTofuDeletesRecordSetsOfOthersOnlyByForce(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone)
	tofu.Apply()
	zone := listZones(t, node)[0].Id
	externalDNS := node.Client(harness.WithToken(createToken(t, node, "external-dns", "admin", inAnHour()).Value))
	requireAnswer(t, "creating a record set", http.StatusCreated, "")(
		externalDNS.CreateRecordSetWithResponse(t.Context(), zone, recordSet("a.home.example", "A", 60, "192.0.2.1")))
	if errs := tofu.Refused("destroy", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, `the API token "external-dns"`) || !strings.Contains(errs[0].Detail, "force_destroy") {
		t.Errorf("without force: %+v", errs)
	}
	tofu.Write(with("force_destroy = true", homeZone))
	tofu.Apply()
	tofu.MustRun("destroy", "-auto-approve")
	if zones := listZones(t, node); len(zones) != 0 {
		t.Errorf("after a destroy there are still %+v", zones)
	}
}
