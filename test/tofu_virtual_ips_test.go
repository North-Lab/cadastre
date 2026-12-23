package test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const virtualIPs = `
resource "cadastre_virtual_ip" "lan" {
  name              = "lan"
  address           = "192.0.2.53"
  virtual_router_id = 53
}
`

func listVirtualIPs(t *testing.T, node *harness.Node) []client.VirtualIP {
	t.Helper()
	response, err := node.AdminClient().ListVirtualIpsWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("listing the virtual IPs answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.VirtualIps
}

func TestTofuManagesVirtualIPs(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, virtualIPs)
	tofu.Apply()
	created := listVirtualIPs(t, node)
	want := []client.VirtualIP{{
		Id: created[0].Id, Name: "lan", Address: "192.0.2.53", VirtualRouterId: 53,
		NodeAddresses: &[]string{}, PreferredNodes: &[]string{}, TakeBackAfter: new(int64(300)), Owner: emergencyAdmin,
	}}
	if !reflect.DeepEqual(created, want) {
		t.Fatalf("OpenTofu created %s, want %s", describe(created), describe(want))
	}

	full := strings.Replace(virtualIPs, "= 53\n", `= 54
  node_addresses    = ["192.0.2.2", "192.0.2.1"]
  preferred_nodes   = ["node-2", "node-1"]
  take_back_after   = 60
`, 1)
	tofu.Write(full)
	requirePlan(t, tofu, map[string]string{"cadastre_virtual_ip.lan": "update"})
	tofu.Apply()
	got := listVirtualIPs(t, node)[0]
	if got.Id != want[0].Id || got.VirtualRouterId != 54 || len(*got.NodeAddresses) != 2 || !reflect.DeepEqual(*got.PreferredNodes, []string{"node-2", "node-1"}) || *got.TakeBackAfter != 60 {
		t.Errorf("after a change there is %s", describe(got))
	}
	// The order means something for the nodes, and nothing for the addresses.
	tofu.Write(strings.Replace(full, `"192.0.2.2", "192.0.2.1"`, `"192.0.2.1", "192.0.2.2"`, 1))
	requirePlan(t, tofu, map[string]string{})
	tofu.Write(strings.Replace(full, `"node-2", "node-1"`, `"node-1", "node-2"`, 1))
	requirePlan(t, tofu, map[string]string{"cadastre_virtual_ip.lan": "update"})

	tofu.Write(full)
	for _, name := range []string{"lan", got.Id} {
		tofu.MustRun("state", "rm", "cadastre_virtual_ip.lan")
		if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
			t.Errorf("creating what exists: %+v", errs)
		}
		tofu.MustRun("import", "cadastre_virtual_ip.lan", name)
		tofu.RequireEmptyPlan()
	}

	other := writer(t, node, "other")
	requireStatus(t, "taking it over", http.StatusOK, "")(other.TakeOverVirtualIpWithResponse(t.Context(), got.Id))
	if errs := tofu.Refused("destroy", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "takeover = true") {
		t.Errorf("a destroy without a takeover: %+v", errs)
	}
	tofu.Write(strings.Replace(full, "\n}\n", "\n  takeover = true\n}\n", 1))
	tofu.Apply()
	tofu.MustRun("destroy", "-auto-approve")
	if left := listVirtualIPs(t, node); len(left) != 0 {
		t.Errorf("after a destroy there are %s", describe(left))
	}
}

func TestTofuShowsVirtualIPMistakesInThePlan(t *testing.T) {
	t.Parallel()
	_, tofu := startWithTofu(t, virtualIPs)
	for reason, change := range map[string][2]string{
		"is not an IP address":          {"192.0.2.53", "192.0.2.53/24"},
		"is not from 1 to 255":          {"= 53", "= 256"},
		"not both IPv4 or both IPv6":    {"= 53", "= 53\n  node_addresses = [\"2001:db8::1\"]"},
		"with a letter or digit at":     {"= 53", "= 53\n  preferred_nodes = [\"dns 1\"]"},
		"0 seconds is not from 1 to 86": {"= 53", "= 53\n  take_back_after = 0"},
	} {
		tofu.Write(strings.Replace(virtualIPs, change[0], change[1], 1))
		if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(strings.Join(strings.Fields(errs[0].Detail), " "), reason) || errs[0].Snippet.Code == "" {
			t.Errorf("want %q: %+v", reason, errs)
		}
	}
}
