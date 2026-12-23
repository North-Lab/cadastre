package test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
)

func updateKeyBlock(settings string) string {
	return `
resource "cadastre_update_key" "dns" {
  name   = "external-dns"
  zones  = ["home.example"]
  ` + settings + `
}
`
}

const keyAddress = "cadastre_update_key.dns"

func withSecret(fill byte) string { return `secret = "` + testSecret(fill) + `"` }

func TestTofuManagesUpdateKeysAndNoticesAChangedSecret(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+updateKeyBlock(withSecret(1)))
	tofu.Apply()
	if shown := tofu.MustRun("show", "-no-color"); strings.Contains(shown, testSecret(1)) {
		t.Error("OpenTofu shows the secret")
	}
	try := func(what string, fill byte, code int) {
		t.Helper()
		key := signerOf("external-dns", "hmac-sha256", testSecret(fill))
		if got := key.send(t, node, "udp", updateOf("home.example", addA("www.home.example", 1))); got.code != code {
			t.Errorf("%s: an update answered %+v", what, got)
		}
	}
	try("at first", 1, codeSuccess)

	tofu.Write(homeZone + updateKeyBlock(withSecret(2)))
	requirePlan(t, tofu, map[string]string{keyAddress: "update"})
	tofu.Apply()
	try("the old secret", 1, codeNotAuth)
	try("the new secret", 2, codeSuccess)

	keys, _ := listUpdateKeys(t, node)
	changed := client.ChangedUpdateKey{Name: "external-dns", Zones: keys[0].Zones, Secret: new(testSecret(3))}
	requireStatus(t, "changing the secret outside OpenTofu", http.StatusOK, "")(node.AdminClient().ReplaceUpdateKeyWithResponse(t.Context(), keys[0].Id, changed))
	requirePlan(t, tofu, map[string]string{keyAddress: "update"})
	tofu.Apply()
	try("after a secret changed outside OpenTofu", 2, codeSuccess)

	tofu.Write(homeZone + strings.Replace(updateKeyBlock(withSecret(2)+`
  algorithm = "hmac-sha512"
  names     = ["*.home.example", "home.example"]
  types     = ["TXT", "A"]
  zone_transfers = true`), "external-dns", "renamed", 1))
	requirePlan(t, tofu, map[string]string{keyAddress: "update"})
	tofu.Apply()
	after, _ := listUpdateKeys(t, node)
	if len(after) != 1 || after[0].Id != keys[0].Id || after[0].Name != "renamed" || *after[0].Algorithm != "hmac-sha512" ||
		after[0].Names == nil || len(*after[0].Names) != 2 || after[0].Types == nil || len(*after[0].Types) != 2 ||
		!*after[0].ZoneTransfers {
		t.Errorf("the keys are %s", describe(after))
	}
	tofu.Write(homeZone + updateKeyBlock(withSecret(2)))
	tofu.Apply()
	if after, _ := listUpdateKeys(t, node); after[0].Names != nil || after[0].Types != nil || *after[0].ZoneTransfers || *after[0].Algorithm != "hmac-sha256" {
		t.Errorf("without the limits, the keys are %s", describe(after))
	}
	tofu.Write(homeZone)
	tofu.Apply()
	if after, _ := listUpdateKeys(t, node); len(after) != 0 {
		t.Errorf("there are still %s", describe(after))
	}
}

func TestTofuImportsAnUpdateKeyByNameAndID(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, updateKeyBlock(withSecret(1)))
	key, _ := createUpdateKey(t, node, client.NewUpdateKey{Name: "external-dns", Zones: []string{"home.example"}})
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("creating it again: %+v", errs)
	}
	for _, id := range []string{"External-DNS.", key.Id} {
		tofu.MustRun("import", keyAddress, id)
		tofu.Apply()
		tofu.MustRun("state", "rm", keyAddress)
	}
	if after, _ := listUpdateKeys(t, node); !reflect.DeepEqual(after, []client.UpdateKey{key}) {
		t.Errorf("importing changed the keys to %s", describe(after))
	}
	if result := tofu.Run("import", "-no-color", keyAddress, "none"); result.Code == 0 {
		t.Error("a key that does not exist was imported")
	}
}

func TestTofuTakesAnUpdateKeyOver(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, updateKeyBlock(withSecret(1)))
	response, err := writer(t, node, "script").CreateUpdateKeyWithResponse(t.Context(), client.NewUpdateKey{
		Name: "external-dns", Zones: []string{"home.example"}, Secret: testSecret(1),
	})
	if err != nil || response.JSON201 == nil {
		t.Fatalf("creating the key: %v", err)
	}
	tofu.MustRun("import", keyAddress, "external-dns")
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "takeover = true") {
		t.Errorf("without a takeover: %+v", errs)
	}
	tofu.Write(updateKeyBlock(withSecret(1) + "\n  takeover = true"))
	tofu.Apply()
	keys, _ := listUpdateKeys(t, node)
	requireOwner(t, "the key", keys[0].Owner, emergencyAdmin)
}

func TestTofuFindsMistakesInAnUpdateKeyBeforeItAppliesThem(t *testing.T) {
	t.Parallel()
	good := updateKeyBlock(withSecret(1) + "\n  algorithm = \"hmac-sha256\"\n  names = [\"*.home.example\"]\n  types = [\"A\"]")
	_, tofu := startWithTofu(t, good)
	for _, test := range []struct{ old, new, code string }{
		{`"external-dns"`, `"external dns"`, "name "},
		{`["home.example"]`, `[]`, "zones "},
		{`["home.example"]`, `["a..b"]`, "zones "},
		{testSecret(1), "c2hvcnQ=", "secret "},
		{"hmac-sha256", "hmac-md5", "algorithm "},
		{"*.home.example", "*.lab.example", "names "},
		{`["A"]`, `["FUTURE"]`, "types "},
	} {
		tofu.Write(strings.Replace(good, test.old, test.new, 1))
		errs := tofu.Refused("plan")
		if len(errs) != 1 || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), test.code) {
			t.Errorf("%s: %+v", test.new, errs)
		}
	}
}
