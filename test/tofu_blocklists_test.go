package test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const blocklists = `
resource "cadastre_blocklist" "ads" {
  name = "ads"
  url  = "http://127.0.0.1:1/ads"
}

resource "cadastre_blocklist" "malware" {
  name = "malware"
  url  = "http://127.0.0.1:1/malware"
}

resource "cadastre_filtering_policy" "family" {
  name          = "family"
  block         = ["tracker.example"]
  blocklist_ids = [cadastre_blocklist.ads.id, cadastre_blocklist.malware.id]
}

resource "cadastre_filtering_policy" "light" {
  name          = "light"
  blocklist_ids = [cadastre_blocklist.malware.id]
}
`

func listBlocklists(t *testing.T, node *harness.Node) []client.Blocklist {
	t.Helper()
	response, err := node.AdminClient().ListBlocklistsWithResponse(t.Context())
	if err != nil || response.JSON200 == nil {
		t.Fatalf("listing the blocklists: %v, %s", err, response.Body)
	}
	return response.JSON200.Blocklists
}

func TestTofuManagesBlocklists(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, blocklists)
	tofu.Apply()
	created, policies := listBlocklists(t, node), readFiltering(t, node).Policies
	if len(created) != 2 || len(policies) != 2 || len(*policies[0].BlocklistIds) != 2 || !reflect.DeepEqual(*policies[1].BlocklistIds, []string{created[1].Id}) {
		t.Fatalf("OpenTofu created %s and %s", describe(created), describe(policies))
	}
	tofu.Write(strings.Replace(blocklists, "[cadastre_blocklist.ads.id, cadastre_blocklist.malware.id]", "[cadastre_blocklist.malware.id, cadastre_blocklist.ads.id]", 1))
	requirePlan(t, tofu, map[string]string{})

	changed := strings.NewReplacer(`"http://127.0.0.1:1/ads"`, `"https://127.0.0.1:1/other"`, `"ads"
  url `, `"adverts"
  url `).Replace(blocklists)
	tofu.Write(changed)
	requirePlan(t, tofu, map[string]string{"cadastre_blocklist.ads": "update"})
	tofu.Apply()
	want := client.Blocklist{Id: created[0].Id, Name: "adverts", Url: "https://127.0.0.1:1/other", Owner: emergencyAdmin}
	if got := listBlocklists(t, node)[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("after a change there is %s, want %s", describe(got), describe(want))
	}

	for _, id := range []string{"adverts", want.Id} {
		tofu.MustRun("state", "rm", "cadastre_blocklist.ads")
		if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
			t.Errorf("creating what exists: %+v", errs)
		}
		tofu.MustRun("import", "cadastre_blocklist.ads", id)
		tofu.RequireEmptyPlan()
	}

	other := writer(t, node, "other")
	requireStatus(t, "taking it over", http.StatusOK, "")(other.TakeOverBlocklistWithResponse(t.Context(), want.Id))
	tofu.Write(blocklists)
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "takeover = true") {
		t.Errorf("changing another's: %+v", errs)
	}
	tofu.Write(strings.Replace(blocklists, "\n}\n", "\n  takeover = true\n}\n", 1))
	tofu.Apply()
	tofu.MustRun("destroy", "-auto-approve")
	if left := listBlocklists(t, node); len(left) != 0 {
		t.Errorf("after a destroy there are %s", describe(left))
	}
}

func TestTofuShowsBlocklistMistakesInThePlan(t *testing.T) {
	t.Parallel()
	_, tofu := startWithTofu(t, blocklists)
	for reason, change := range map[string][2]string{
		"not a full address": {"http://127.0.0.1:1/ads", "127.0.0.1/ads"},
		"1 to 63":            {`"ads"` + "\n  url", `"a/b"` + "\n  url"},
		// The policy's blocklists are not known yet.
		"write tracker.example": {`"tracker.example"`, `"*.tracker.example"`},
	} {
		tofu.Write(strings.Replace(blocklists, change[0], change[1], 1))
		if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(strings.Join(strings.Fields(errs[0].Detail), " "), reason) || errs[0].Snippet.Code == "" {
			t.Errorf("want %q: %+v", reason, errs)
		}
	}
}
