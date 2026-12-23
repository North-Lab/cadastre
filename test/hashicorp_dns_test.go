package test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const labRecords = `
resource "dns_a_record_set" "id" {
  zone      = "home.example."
  name      = "id"
  addresses = ["192.0.2.30"]
  ttl       = 3600
}

resource "dns_a_record_set" "int_wildcard" {
  zone      = "home.example."
  name      = "*.int"
  addresses = ["192.0.2.50"]
  ttl       = 300
}

resource "dns_a_record_set" "apprise" {
  zone      = "home.example."
  name      = "apprise.int"
  addresses = ["192.0.2.30"]
  ttl       = 300
}
`

// startWithHashicorpDNS starts a node with the zone home.example and gives the
// provider the update key tofu.
func startWithHashicorpDNS(t *testing.T) (*harness.Node, client.Zone, *harness.Tofu) {
	t.Helper()
	node, zone := startWithTofuKey(t)
	return node, zone, harness.NewHashicorpDNSTofu(t, node, "tofu", testSecret(2))
}

func startWithTofuKey(t *testing.T) (*harness.Node, client.Zone) {
	t.Helper()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	createUpdateKey(t, node, client.NewUpdateKey{Name: "tofu", Zones: []string{"home.example", "2.0.192.in-addr.arpa"}, Secret: testSecret(2)})
	return node, zone
}

// requireRecordSets compares a whole zone with record sets written as
// "NAME TTL TYPE VALUE, VALUE by OWNER".
func requireRecordSets(t *testing.T, what string, node *harness.Node, zoneID string, want ...string) {
	t.Helper()
	got := []string{}
	for _, set := range listRecordSets(t, node, zoneID) {
		slices.Sort(set.Values)
		got = append(got, fmt.Sprintf("%s %d %s %s by %s", strings.TrimSuffix(set.Name, "."), set.Ttl, set.Type, strings.Join(set.Values, ", "), set.Owner.Name))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s the zone has\n%s\nwant\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func requireResolves(t *testing.T, node *harness.Node, name string, want ...string) {
	t.Helper()
	if got := resolve(t, node, name); !slices.Equal(got, want) {
		t.Errorf("%s answers %q, want %q", name, got, want)
	}
}

func TestHashicorpDNSManagesRecordSets(t *testing.T) {
	t.Parallel()
	node, zone, tofu := startWithHashicorpDNS(t)
	tofu.Write(labRecords)
	tofu.Apply()
	requireRecordSets(t, "after the first apply", node, zone.Id,
		"id.home.example 3600 A 192.0.2.30 by tofu",
		"*.int.home.example 300 A 192.0.2.50 by tofu",
		"apprise.int.home.example 300 A 192.0.2.30 by tofu",
	)
	requireResolves(t, node, "grafana.int.home.example.", "grafana.int.home.example. 300 A 192.0.2.50")
	requireResolves(t, node, "apprise.int.home.example.", "apprise.int.home.example. 300 A 192.0.2.30")

	tofu.Write(strings.NewReplacer(
		"3600", "600",
		`["192.0.2.50"]`, `["192.0.2.51", "192.0.2.52"]`,
	).Replace(labRecords))
	requirePlan(t, tofu, map[string]string{"dns_a_record_set.id": "delete create", "dns_a_record_set.int_wildcard": "update"})
	tofu.Apply()
	requireRecordSets(t, "after a new TTL and other addresses", node, zone.Id,
		"id.home.example 600 A 192.0.2.30 by tofu",
		"*.int.home.example 300 A 192.0.2.51, 192.0.2.52 by tofu",
		"apprise.int.home.example 300 A 192.0.2.30 by tofu",
	)

	tofu.MustRun("destroy", "-auto-approve")
	requireRecordSets(t, "after a destroy", node, zone.Id)
}

func TestHashicorpDNSMovesToAnotherServerWithItsState(t *testing.T) {
	t.Parallel()
	_, _, tofu := startWithHashicorpDNS(t)
	tofu.Write(labRecords)
	tofu.Apply()

	node, zone := startWithTofuKey(t)
	tofu.SendUpdatesTo(node)
	requirePlan(t, tofu, map[string]string{"dns_a_record_set.id": "create", "dns_a_record_set.int_wildcard": "create", "dns_a_record_set.apprise": "create"})
	tofu.Apply()
	if sets := listRecordSets(t, node, zone.Id); len(sets) != 3 {
		t.Errorf("the other server has %+v", sets)
	}
}

func TestHashicorpDNSReadsWhatTheNodeHas(t *testing.T) {
	t.Parallel()
	node, zone, tofu := startWithHashicorpDNS(t)
	tofu.Write(labRecords)
	tofu.Apply()

	tofu.MustRun("state", "rm", "dns_a_record_set.id", "dns_a_record_set.int_wildcard")
	tofu.MustRun("import", "dns_a_record_set.id", "id.home.example.")
	tofu.MustRun("import", "dns_a_record_set.int_wildcard", "*.int.home.example.")
	tofu.RequireEmptyPlan()

	api, ctx := node.AdminClient(), t.Context()
	for _, set := range listRecordSets(t, node, zone.Id) {
		switch strings.TrimSuffix(set.Name, ".") {
		case "id.home.example":
			requireStatus(t, "taking id over", 200, "")(api.TakeOverRecordSetWithResponse(ctx, zone.Id, set.Id))
			requireStatus(t, "changing id", 200, "")(api.ReplaceRecordSetWithResponse(ctx, zone.Id, set.Id, recordSet("id.home.example", "A", 3600, "192.0.2.99")))
		case "*.int.home.example":
			requireStatus(t, "taking the wildcard over", 200, "")(api.TakeOverRecordSetWithResponse(ctx, zone.Id, set.Id))
			requireStatus(t, "deleting the wildcard", 204, "")(api.DeleteRecordSetWithResponse(ctx, zone.Id, set.Id))
		}
	}
	requirePlan(t, tofu, map[string]string{"dns_a_record_set.id": "update", "dns_a_record_set.int_wildcard": "create"})
}

func TestHashicorpDNSManagesEveryTypeItKnows(t *testing.T) {
	t.Parallel()
	node, zone, tofu := startWithHashicorpDNS(t)
	reverse := createZone(t, node, client.ZoneSettings{Name: "2.0.192.in-addr.arpa"})
	const config = `
locals {
  zone = "home.example."
}

resource "dns_a_record_set" "ns" {
  zone      = local.zone
  name      = "ns"
  addresses = ["192.0.2.1"]
}

resource "dns_aaaa_record_set" "www" {
  zone      = local.zone
  name      = "www"
  addresses = ["2001:db8::1", "2001:db8::2"]
}

resource "dns_cname_record" "web" {
  zone  = local.zone
  name  = "web"
  cname = "www.home.example."
}

resource "dns_mx_record_set" "zone" {
  zone = local.zone
  mx {
    preference = 10
    exchange   = "mail.home.example."
  }
}

resource "dns_ns_record_set" "sub" {
  zone        = local.zone
  name        = "sub"
  nameservers = ["ns1.home.example.", "ns2.home.example."]
}

resource "dns_srv_record_set" "sip" {
  zone = local.zone
  name = "_sip._udp"
  srv {
    priority = 0
    weight   = 5
    port     = 5060
    target   = "sip.home.example."
  }
}

resource "dns_txt_record_set" "text" {
  zone = local.zone
  name = "text"
  txt  = ["v=spf1 -all", "a;b"]
}

resource "dns_ptr_record" "www" {
  zone = "2.0.192.in-addr.arpa."
  name = "1"
  ptr  = "www.home.example."
}
`
	tofu.Write(config)
	tofu.Apply()
	types := map[string]int{}
	for _, set := range append(listRecordSets(t, node, zone.Id), listRecordSets(t, node, reverse.Id)...) {
		types[set.Type] = len(set.Values)
	}
	if want := map[string]int{"A": 1, "AAAA": 2, "CNAME": 1, "MX": 1, "NS": 2, "SRV": 1, "TXT": 2, "PTR": 1}; !maps.Equal(types, want) {
		t.Errorf("the numbers of values are %v, want %v", types, want)
	}
	if got := ask(t, node, "udp", question{name: "text.home.example.", recordType: dnsmessage.TypeTXT}).Answers; len(got) != 2 {
		t.Errorf("the TXT record set answers %v", got)
	}

	tofu.Write(strings.ReplaceAll(config, `"www.home.example."`, `"ns.home.example."`))
	tofu.Apply()
	tofu.MustRun("destroy", "-auto-approve")
	requireRecordSets(t, "after a destroy", node, zone.Id)
	requireRecordSets(t, "after a destroy", node, reverse.Id)
}

func TestHashicorpDNSManagesALargeRecordSet(t *testing.T) {
	t.Parallel()
	node, zone, tofu := startWithHashicorpDNS(t)
	apply := func(addresses int) {
		t.Helper()
		tofu.Write(fmt.Sprintf(`
resource "dns_a_record_set" "many" {
  zone      = "home.example."
  name      = "many"
  addresses = [for i in range(%d) : "192.0.2.${i + 1}"]
}
`, addresses))
		tofu.Apply()
		if sets := listRecordSets(t, node, zone.Id); len(sets) != 1 || len(sets[0].Values) != addresses {
			t.Errorf("with %d addresses the zone has %+v", addresses, sets)
		}
	}
	// Each update fits in UDP. The second answer needs EDNS, and the third one TCP.
	apply(25)
	apply(50)
	apply(75)

	tofu.Setenv("DNS_UPDATE_TRANSPORT", "tcp")
	apply(200)
}
