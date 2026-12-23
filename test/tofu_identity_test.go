package test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const pocketID = `
resource "cadastre_identity_provider" "pocket_id" {
  issuer           = "https://id.example.com"
  client_id        = "cadastre"
  admin_groups     = ["dns_admins"]
  read_only_groups = ["guests", "family"]
}
`

func readIdentityProvider(t *testing.T, node *harness.Node) *client.IdentityProvider {
	t.Helper()
	response, err := node.AdminClient().GetIdentityProviderWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return response.JSON200
}

func TestTofuManagesTheIdentityProvider(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, pocketID)
	tofu.Apply()
	got := readIdentityProvider(t, node)
	if got == nil || got.Issuer != "https://id.example.com" || got.ClientId != "cadastre" || !slices.Equal(*got.AdminGroups, []string{"dns_admins"}) || len(*got.ReadOnlyGroups) != 2 {
		t.Errorf("the identity provider is %s", describe(got))
	}

	tofu.Write(strings.NewReplacer(`"dns_admins"`, `"admins"`, `  read_only_groups = ["guests", "family"]`, "", "example.com", "example.net").Replace(pocketID))
	requirePlan(t, tofu, map[string]string{"cadastre_identity_provider.pocket_id": "update"})
	tofu.Apply()
	got = readIdentityProvider(t, node)
	if got == nil || got.Issuer != "https://id.example.net" || !slices.Equal(*got.AdminGroups, []string{"admins"}) || len(*got.ReadOnlyGroups) != 0 {
		t.Errorf("after the change the identity provider is %s", describe(got))
	}

	if response, err := node.AdminClient().DeleteIdentityProviderWithResponse(t.Context()); err != nil || response.StatusCode() != http.StatusNoContent {
		t.Fatalf("deleting answered %v, %v", response, err)
	}
	requirePlan(t, tofu, map[string]string{"cadastre_identity_provider.pocket_id": "create"})
	tofu.Apply()
	tofu.MustRun("destroy", "-auto-approve")
	if got := readIdentityProvider(t, node); got != nil {
		t.Errorf("after a destroy there is still %s", describe(got))
	}
}

func TestTofuRefusesAnIdentityProviderThatExistsUntilItIsImported(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, pocketID)
	response, err := node.AdminClient().CreateIdentityProviderWithResponse(t.Context(), client.IdentityProviderSettings{
		Issuer: "https://id.example.com", ClientId: "cadastre", AdminGroups: &[]string{"dns_admins"}, ReadOnlyGroups: &[]string{"family", "guests"},
	})
	if err != nil || response.JSON201 == nil {
		t.Fatalf("setting it answered %v, %v", response, err)
	}
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import identity-provider") {
		t.Errorf("creating it again: %+v", errs)
	}
	if result := tofu.Run("import", "-no-color", "cadastre_identity_provider.pocket_id", "other"); result.Code == 0 || !strings.Contains(result.Stderr, "identity-provider") {
		t.Errorf("importing another ID: %+v", result)
	}
	tofu.MustRun("import", "cadastre_identity_provider.pocket_id", "identity-provider")
	tofu.RequireEmptyPlan()
}

func TestTofuFindsMistakesInTheIdentityProviderInThePlan(t *testing.T) {
	t.Parallel()
	_, tofu := startWithTofu(t, pocketID)
	for _, test := range []struct{ old, new, code string }{
		{"https://", "http://", "issuer "},
		{`"cadastre"`, `""`, "client_id "},
		{`"family"`, `"dns_admins"`, "read_only_groups "},
	} {
		tofu.Write(strings.Replace(pocketID, test.old, test.new, 1))
		if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), test.code) {
			t.Errorf("%s: %+v", test.new, errs)
		}
	}
}

func TestTofuTakesTheIdentityProviderOverOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, pocketID)
	other := writer(t, node, "other")
	ctx := t.Context()
	settings := client.IdentityProviderSettings{Issuer: "https://id.example.com", ClientId: "old", AdminGroups: &[]string{"dns_admins"}}
	requireStatus(t, "setting it", http.StatusCreated, "")(other.CreateIdentityProviderWithResponse(ctx, settings))
	refused := func(command, reason string) {
		t.Helper()
		if errs := tofu.Refused(command, "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, `the API token "other"`) || !strings.Contains(errs[0].Detail, reason) {
			t.Errorf("%s: %+v", command, errs)
		}
	}
	refused("apply", "import identity-provider")
	tofu.MustRun("import", "cadastre_identity_provider.pocket_id", "identity-provider")
	refused("apply", "takeover = true")
	refused("destroy", "takeover = true")
	requireOwner(t, "it after refused changes", readIdentityProvider(t, node).Owner, tokenOwner("other"))

	tofu.Write(with("takeover = true", pocketID))
	tofu.Apply()
	if got := readIdentityProvider(t, node); got.ClientId != "cadastre" {
		t.Errorf("after the takeover it is %s", describe(got))
	} else {
		requireOwner(t, "it after the takeover", got.Owner, emergencyAdmin)
	}
	tofu.RequireEmptyPlan()

	requireStatus(t, "taking it back", http.StatusOK, "")(other.TakeOverIdentityProviderWithResponse(ctx))
	tofu.MustRun("destroy", "-auto-approve")
	if got := readIdentityProvider(t, node); got != nil {
		t.Errorf("after a destroy there is still %s", describe(got))
	}
}
