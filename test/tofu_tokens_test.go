package test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const dashboardToken = `
resource "cadastre_api_token" "dashboard" {
  name       = "dashboard"
  role       = "read-only"
  expires_at = "2999-01-31T00:00:00.0+01:00"
}
output "value" {
  value     = cadastre_api_token.dashboard.value
  sensitive = true
}
`

func tokenOutput(t *testing.T, tofu *harness.Tofu) string {
	t.Helper()
	var value string
	if err := json.Unmarshal([]byte(tofu.MustRun("output", "-json", "value")), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestTofuManagesTokens(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, dashboardToken)
	tofu.Apply()
	value := tokenOutput(t, tofu)
	if code := statusCodeWith(t, node, value); code != http.StatusOK {
		t.Errorf("the token gets %d", code)
	}
	if shown := tofu.MustRun("show", "-no-color"); strings.Contains(shown, value) {
		t.Error("OpenTofu shows the value")
	}
	before, _ := listTokens(t, node)

	tofu.Write(strings.NewReplacer(`"dashboard"
  role`, `"grafana"
  role`, "2999", "2998", "read-only", "admin").Replace(dashboardToken))
	requirePlan(t, tofu, map[string]string{"cadastre_api_token.dashboard": "update"})
	tofu.Apply()
	want := client.APIToken{Id: before[0].Id, Name: "grafana", Role: "admin", ExpiresAt: "2998-01-31T00:00:00.0+01:00", Owner: emergencyAdmin}
	if after, _ := listTokens(t, node); len(after) != 1 || !reflect.DeepEqual(after[0], want) {
		t.Errorf("the tokens are %+v, want %+v", after, want)
	}
	if tokenOutput(t, tofu) != value {
		t.Error("the value changed")
	}

	if response, err := node.AdminClient().DeleteApiTokenWithResponse(t.Context(), want.Id); err != nil || response.StatusCode() != http.StatusNoContent {
		t.Fatalf("revoking answered %v, %v", response, err)
	}
	requirePlan(t, tofu, map[string]string{"cadastre_api_token.dashboard": "create"})
	tofu.Apply()
	renewed := tokenOutput(t, tofu)
	if code := statusCodeWith(t, node, renewed); renewed == value || code != http.StatusOK {
		t.Errorf("after a revocation outside OpenTofu, the token is new: %v, and gets %d", renewed != value, code)
	}

	tofu.MustRun("destroy", "-auto-approve")
	if after, _ := listTokens(t, node); len(after) != 0 {
		t.Errorf("after a destroy there are still %+v", after)
	}
}

func TestTofuRefusesATokenThatExistsUntilItIsImported(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, dashboardToken)
	token := createToken(t, node, "dashboard", "read-only", "2999-01-31T00:00:00.0+01:00")
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "already exists") {
		t.Errorf("creating it again: %+v", errs)
	}
	for _, id := range []string{"dashboard", token.Id} {
		tofu.MustRun("import", "cadastre_api_token.dashboard", id)
		tofu.Apply()
		tofu.MustRun("state", "rm", "cadastre_api_token.dashboard")
	}
	tofu.MustRun("import", "cadastre_api_token.dashboard", "dashboard")
	tofu.Write(strings.Replace(dashboardToken, "2999", "2998", 1))
	tofu.Apply()
	if code := statusCodeWith(t, node, token.Value); code != http.StatusOK {
		t.Errorf("after the import the token gets %d", code)
	}
	if result := tofu.Run("import", "-no-color", "cadastre_api_token.other", "none"); result.Code == 0 {
		t.Error("a token that does not exist was imported")
	}
}

func TestTofuFindsMistakesInATokenBeforeItAppliesThem(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, dashboardToken)
	tofu.Apply()
	before, _ := listTokens(t, node)
	for _, test := range []struct{ old, new, code string }{
		{`"read-only"`, `"root"`, "role "},
		{`"2999-01-31T00:00:00.0+01:00"`, `"2999-01-31"`, "expires_at "},
		{`= "dashboard"`, `= ""`, "name "},
		{"2999", "2020", "expires_at "},
	} {
		tofu.Write(strings.Replace(dashboardToken, test.old, test.new, 1))
		if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), test.code) {
			t.Errorf("%s: %+v", test.new, errs)
		}
	}
	if after, _ := listTokens(t, node); len(after) != 1 || !reflect.DeepEqual(after[0], before[0]) {
		t.Errorf("the tokens are %+v, want %+v", after, before)
	}
}

func TestTofuLogsInWithAToken(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone)
	admin := createToken(t, node, "opentofu", "admin", inAnHour())
	readOnly := createToken(t, node, "reader", "read-only", inAnHour())

	tofu.Setenv("CADASTRE_TOKEN", admin.Value)
	if errs := tofu.Refused("plan"); !strings.Contains(errs[0].Detail, "CADASTRE_PASSWORD") || !strings.Contains(errs[0].Detail, "CADASTRE_TOKEN") {
		t.Errorf("with a token and a password: %+v", errs)
	}
	tofu.Setenv("CADASTRE_PASSWORD", "")
	tofu.Setenv("CADASTRE_TOKEN", readOnly.Value)
	if errs := tofu.Refused("apply", "-auto-approve"); !strings.Contains(errs[0].Detail, "read-only token cannot change") {
		t.Errorf("with a read-only token: %+v", errs)
	}
	tofu.Setenv("CADASTRE_TOKEN", admin.Value)
	tofu.Apply()
	tofu.Setenv("CADASTRE_TOKEN", readOnly.Value)
	tofu.RequireEmptyPlan()

	// A setting in the block wins over both variables.
	tofu.Setenv("CADASTRE_TOKEN", "wrong")
	tofu.Setenv("CADASTRE_PASSWORD", "wrong")
	for _, setting := range []string{
		`token = "` + admin.Value + `"`,
		`password = "` + harness.AdminPassword + `"`,
	} {
		tofu.Write(homeZone + `
provider "cadastre" {
  ` + setting + `
}
`)
		tofu.RequireEmptyPlan()
	}
}

func TestTofuPlansNoReplacementOfATokenWhoseExpiryHasPassed(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, dashboardToken)
	expiry := time.Now().Add(shortly).Format(time.RFC3339Nano)
	tofu.Write(strings.Replace(dashboardToken, "2999-01-31T00:00:00.0+01:00", expiry, 1))
	token := createToken(t, node, "dashboard", "read-only", expiry)
	for statusCodeWith(t, node, token.Value) != http.StatusUnauthorized {
		time.Sleep(20 * time.Millisecond)
	}
	tofu.MustRun("import", "cadastre_api_token.dashboard", "dashboard")
	tofu.Apply()
	if errs := tofu.Refused("plan", "-replace=cadastre_api_token.dashboard"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "has passed") {
		t.Errorf("replacing it: %+v", errs)
	}
}
