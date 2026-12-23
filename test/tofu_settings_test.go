package test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
)

const quad9 = `
resource "cadastre_upstream" "quad9" {
  name    = "quad9"
  address = "9.9.9.9"
}
`

const access = `
resource "cadastre_client_access" "lab" {
  allowed_ranges = ["127.0.0.0/8", "192.0.2.0/24"]
}
`

func TestTofuManagesUpstreams(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, quad9)
	tofu.Apply()
	created := listUpstreams(t, node)[0]

	tofu.Write(strings.NewReplacer(`"quad9"
  address`, `"dns.quad9.net"
  address`, "9.9.9.9", "[2620:fe::fe]:53").Replace(quad9))
	requirePlan(t, tofu, map[string]string{"cadastre_upstream.quad9": "update"})
	tofu.Apply()
	want := created
	want.Name, want.Address, want.Owner = "dns.quad9.net", "[2620:fe::fe]:53", emergencyAdmin
	if got := listUpstreams(t, node); !reflect.DeepEqual(got, []client.Upstream{want}) {
		t.Errorf("the upstreams are %+v, want %+v", got, want)
	}

	for reason, config := range map[string]string{
		"not an IP address": strings.Replace(quad9, "9.9.9.9", "dns.quad9.net", 1),
		"not a name for an upstream": strings.Replace(quad9, `"quad9"
  address`, `"quad 9"
  address`, 1),
	} {
		tofu.Write(config)
		if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, reason) || errs[0].Snippet.Code == "" {
			t.Errorf("want %q: %+v", reason, errs)
		}
	}

	tofu.Write(quad9)
	if _, err := node.AdminClient().DeleteUpstreamWithResponse(t.Context(), created.Id); err != nil {
		t.Fatal(err)
	}
	requirePlan(t, tofu, map[string]string{"cadastre_upstream.quad9": "create"})
	existing := createUpstream(t, node, "quad9", "9.9.9.9")
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("creating an upstream that exists: %+v", errs)
	}
	for _, id := range []string{"quad9", existing.Id} {
		tofu.MustRun("import", "cadastre_upstream.quad9", id)
		tofu.RequireEmptyPlan()
		tofu.MustRun("state", "rm", "cadastre_upstream.quad9")
	}
	if result := tofu.Run("import", "-no-color", "cadastre_upstream.quad9", "none"); result.Code == 0 || !strings.Contains(result.Stderr, `"none"`) {
		t.Errorf("importing an absent upstream exited with %d: %s", result.Code, result.Stderr)
	}
	tofu.MustRun("import", "cadastre_upstream.quad9", "quad9")
	tofu.MustRun("destroy", "-auto-approve")
	if got := listUpstreams(t, node); len(got) != 0 {
		t.Errorf("after a destroy the upstreams are %+v", got)
	}
}

func TestTofuManagesClientAccess(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, access)
	defaults := allowedRanges(t, node)
	tofu.Apply()
	if got := allowedRanges(t, node); len(got) != 2 {
		t.Errorf("the ranges are %q", got)
	}
	tofu.Write(strings.Replace(access, `"127.0.0.0/8", "192.0.2.0/24"`, `"192.0.2.0/24", "127.0.0.0/8"`, 1))
	requirePlan(t, tofu, map[string]string{})
	tofu.Write(strings.Replace(access, "192.0.2.0/24", "2001:db8::/32", 1))
	requirePlan(t, tofu, map[string]string{"cadastre_client_access.lab": "update"})
	tofu.Apply()
	if got := allowedRanges(t, node); !slices.Contains(got, "2001:db8::/32") {
		t.Errorf("the ranges are %q", got)
	}

	tofu.Write(strings.Replace(access, "192.0.2.0/24", "192.0.2.1/24", 1))
	if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "did you mean 192.0.2.0/24") || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), "allowed_ranges ") {
		t.Errorf("a range with a typo: %+v", errs)
	}

	tofu.Write(access)
	tofu.MustRun("state", "rm", "cadastre_client_access.lab")
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("replacing ranges that something else set: %+v", errs)
	}
	// Someone can also have set the very ranges that are the defaults.
	if set, err := node.AdminClient().ReplaceClientAccessWithResponse(t.Context(), client.ClientAccessSettings{AllowedRanges: defaults}); err != nil || set.JSON200 == nil {
		t.Fatalf("setting the default ranges answered %s, %v", set.Body, err)
	}
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("replacing default ranges that something else set: %+v", errs)
	}
	if result := tofu.Run("import", "-no-color", "cadastre_client_access.lab", "other"); result.Code == 0 || !strings.Contains(result.Stderr, "client-access") {
		t.Errorf("importing with another ID exited with %d: %s", result.Code, result.Stderr)
	}
	tofu.MustRun("import", "cadastre_client_access.lab", "client-access")
	tofu.Apply()

	tofu.MustRun("destroy", "-auto-approve")
	if got := allowedRanges(t, node); !slices.Equal(got, defaults) {
		t.Errorf("after a destroy the ranges are %q, want %q", got, defaults)
	}
}

const encryptedUpstreams = `
resource "cadastre_upstream" "dot" {
  name     = "quad9"
  address  = "9.9.9.9"
  protocol = "dot"
  tls_name = "dns.quad9.net"
}

resource "cadastre_upstream" "doh" {
  name     = "nextdns"
  address  = "45.90.28.0"
  protocol = "doh"
  tls_name = "dns.nextdns.io"
  path     = "/abc123"
}

resource "cadastre_upstream" "router" {
  name               = "router"
  address            = "192.0.2.1"
  mix_with_encrypted = true
}
`

func TestTofuManagesEncryptedUpstreams(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, encryptedUpstreams)
	tofu.Apply()
	describeAll := func() string {
		var all []string
		for _, u := range listUpstreams(t, node) {
			u.Id, u.Owner = "", nil
			all = append(all, describe(u))
		}
		return strings.Join(all, "\n")
	}
	want := `{"address":"45.90.28.0","id":"","mix_with_encrypted":false,"name":"nextdns","only_for_rules":false,"path":"/abc123","protocol":"doh","tls_name":"dns.nextdns.io"}
{"address":"9.9.9.9","id":"","mix_with_encrypted":false,"name":"quad9","only_for_rules":false,"protocol":"dot","tls_name":"dns.quad9.net"}
{"address":"192.0.2.1","id":"","mix_with_encrypted":true,"name":"router","only_for_rules":false,"protocol":"plain"}`
	if got := describeAll(); got != want {
		t.Errorf("the upstreams are\n%s\nwant\n%s", got, want)
	}

	for resource, name := range map[string]string{"dot": "quad9", "doh": "nextdns", "router": "router"} {
		tofu.MustRun("state", "rm", "cadastre_upstream."+resource)
		tofu.MustRun("import", "cadastre_upstream."+resource, name)
	}
	tofu.RequireEmptyPlan()

	for reason, change := range map[string][2]string{
		"needs the name that its certificate has": {`tls_name = "dns.quad9.net"`, ""},
		"plain DNS has no TLS":                    {`protocol = "dot"`, ""},
		"must be plain, dot or doh":               {`protocol = "dot"`, `protocol = "doq"`},
		"leave it out":                            {`path     = "/abc123"`, `path = ""`},
		"must start with /":                       {`"/abc123"`, `"abc123"`},
	} {
		tofu.Write(strings.Replace(encryptedUpstreams, change[0], change[1], 1))
		if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(strings.Join(strings.Fields(errs[0].Detail), " "), reason) {
			t.Errorf("want %q: %+v", reason, errs)
		}
	}

	tofu.Write(strings.NewReplacer(`"/abc123"`, `""`, `"dns.nextdns.io"`, `""`).Replace(encryptedUpstreams))
	if errs := tofu.Refused("plan"); len(errs) != 2 {
		t.Errorf("two empty settings gave %+v, want an error for each", errs)
	}

	tofu.Write(strings.NewReplacer("  path     = \"/abc123\"\n", "", "  mix_with_encrypted = true\n", "").Replace(encryptedUpstreams))
	requirePlan(t, tofu, map[string]string{"cadastre_upstream.doh": "update", "cadastre_upstream.router": "update"})
	tofu.Apply()
	want = strings.NewReplacer(`"path":"/abc123",`, "", "true", "false").Replace(want)
	if got := describeAll(); got != want {
		t.Errorf("after a change the upstreams are\n%s\nwant\n%s", got, want)
	}
}
