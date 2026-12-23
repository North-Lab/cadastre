package test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const reverseZone = `
resource "cadastre_zone" "reverse" {
  name = "2.0.192.in-addr.arpa"
}
`

func TestTofuManagesReverseRecords(t *testing.T) {
	t.Parallel()
	const (
		ptr10  = "10.2.0.192.in-addr.arpa."
		wanted = "reverse_records = true"
	)
	node, tofu := startWithTofu(t, homeZone+with(wanted, www))
	tofu.Apply()
	tofu.Write(homeZone + reverseZone + with(wanted, www))
	tofu.Apply()
	requirePTR(t, node, "after creating the reverse zone", ptr10, "300 PTR www.home.example.")

	tofu.Write(homeZone + reverseZone + www)
	requirePlan(t, tofu, map[string]string{"cadastre_record_set.www": "update"})
	tofu.Apply()
	requirePTR(t, node, "without the setting", ptr10)

	tofu.Write(homeZone + reverseZone + with(wanted, www))
	tofu.Apply()
	tofu.MustRun("state", "rm", "cadastre_record_set.www")
	tofu.MustRun("import", "cadastre_record_set.www", "home.example www.home.example A")
	tofu.RequireEmptyPlan()
	tofu.Write(homeZone + reverseZone + with(wanted, www) + strings.NewReplacer(`"www" {`, `"ptr" {`, `"A"`, `"PTR"`).Replace(www))
	if result := tofu.Run("import", "-no-color", "cadastre_record_set.ptr", "2.0.192.in-addr.arpa "+ptr10+" PTR"); result.Code == 0 || !strings.Contains(result.Stderr, "Cadastre generates it") {
		t.Errorf("importing a generated record set: %+v", result)
	}

	tofu.Write(homeZone + reverseZone + with(wanted, www))
	tofu.MustRun("destroy", "-auto-approve")
	if zones := listZones(t, node); len(zones) != 0 {
		t.Errorf("after a destroy there are still %+v", zones)
	}
}

func TestTofuShowsReverseConflictsWithoutPlanningAChange(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	tofu := harness.NewTofu(t, node)
	reverse := createZone(t, node, client.ZoneSettings{Name: "2.0.192.in-addr.arpa"}).Id
	createRecordSet(t, node, reverse, recordSet("10.2.0.192.in-addr.arpa", "PTR", 60, "hand.home.example."))
	const reads = `
data "cadastre_record_set" "www" {
  zone_id = cadastre_record_set.www.zone_id
  name    = cadastre_record_set.www.name
  type    = cadastre_record_set.www.type
}
data "cadastre_zone" "reverse" {
  name = "2.0.192.in-addr.arpa"
}
data "cadastre_record_set" "generated" {
  depends_on = [cadastre_record_set.www]
  zone_id    = data.cadastre_zone.reverse.id
  name       = "11.2.0.192.in-addr.arpa"
  type       = "PTR"
}
output "seen" {
  value = {
    wanted    = data.cadastre_record_set.www.reverse_records
    conflicts = data.cadastre_record_set.www.reverse_conflicts
    generated = [data.cadastre_record_set.www.generated, data.cadastre_record_set.generated.generated]
    values    = data.cadastre_record_set.generated.values
  }
}
`
	tofu.Write(homeZone + with("reverse_records = true", www) + reads)
	const warning = "192.0.2.10 has no generated reverse record"
	if out := tofu.MustRun("apply", "-auto-approve", "-no-color"); !strings.Contains(out, warning) {
		t.Errorf("the apply does not warn of the conflict:\n%s", out)
	}
	tofu.RequireEmptyPlan()
	if out := tofu.MustRun("plan", "-no-color"); !strings.Contains(out, warning) {
		t.Errorf("the plan does not warn of the conflict:\n%s", out)
	}
	var seen struct {
		Wanted    bool
		Conflicts []client.ReverseConflict
		Generated []bool
		Values    []string
	}
	if err := json.Unmarshal([]byte(tofu.MustRun("output", "-json", "seen")), &seen); err != nil {
		t.Fatal(err)
	}
	if !seen.Wanted || len(seen.Conflicts) != 1 || seen.Conflicts[0].Address != "192.0.2.10" ||
		describe(seen.Generated) != "[false,true]" || describe(seen.Values) != `["www.home.example."]` {
		t.Errorf("the data sources show %+v", seen)
	}
}

func TestTofuFindsReverseRecordsWithoutAnAddressInThePlan(t *testing.T) {
	t.Parallel()
	_, tofu := startWithTofu(t, homeZone+block("text", `
  txt             = ["text"]
  reverse_records = true
`))
	if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "only A and AAAA") || !strings.Contains(errs[0].Snippet.Code, "reverse_records") {
		t.Errorf("a TXT with reverse records: %+v", errs)
	}
}
