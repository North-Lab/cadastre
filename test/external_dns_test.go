package test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// startWithExternalDNS gives the zone home.example to an external-dns.
func startWithExternalDNS(t *testing.T, node *harness.Node) (*harness.Kubernetes, *harness.ExternalDNS) {
	t.Helper()
	createUpdateKey(t, node, client.NewUpdateKey{
		Name: "external-dns", Zones: []string{"home.example"}, Secret: testSecret(3),
		Types: &[]string{"A", "TXT"}, ZoneTransfers: new(true),
	})
	kubernetes := harness.NewKubernetes(t)
	return kubernetes, newExternalDNS(t, node, kubernetes, "txt")
}

// newExternalDNS has the settings of homelab-redux, apart from the registry.
func newExternalDNS(t *testing.T, node *harness.Node, kubernetes *harness.Kubernetes, registry string) *harness.ExternalDNS {
	t.Helper()
	return harness.NewExternalDNS(t, node, kubernetes, "external-dns", testSecret(3),
		"--source=gateway-httproute", "--gateway-name=edge", "--gateway-namespace=gateways",
		"--domain-filter=home.example", "--exclude-domains=int.home.example",
		"--policy=sync", "--registry="+registry, "--txt-owner-id=k8s-lan", "--txt-prefix=_extdns.",
		"--rfc2136-zone=home.example", "--rfc2136-axfr", "--rfc2136-min-ttl=5m",
	)
}

// ownedByExternalDNS is a name's A record set and the TXT record set in which
// external-dns remembers that it made it. That one always has the minimum TTL.
func ownedByExternalDNS(host string, ttl int, address string) []string {
	return []string{
		fmt.Sprintf("%s %d A %s by external-dns", host, ttl, address),
		fmt.Sprintf(`_extdns.a-%s 300 TXT "heritage=external-dns,external-dns/owner=k8s-lan,external-dns/resource=httproute/apps/%[1]s" by external-dns`, host),
	}
}

func TestExternalDNSKeepsRecordsInStepWithRoutes(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	kubernetes, externalDNS := startWithExternalDNS(t, node)
	roms, photos, books := "roms.home.example", "photos.home.example", "books.home.example"
	requireUnchangedBySync := func(what string) {
		t.Helper()
		before := serial(t, node, zone.Id)
		externalDNS.MustSync()
		if after := serial(t, node, zone.Id); after != before {
			t.Errorf("%s a second run raised the serial number from %d to %d", what, before, after)
		}
	}

	kubernetes.Set("192.0.2.100", harness.Route{Host: roms}, harness.Route{Host: photos, TTL: "60"}, harness.Route{Host: books, TTL: "600"},
		harness.Route{Host: "excluded.int.home.example"})
	externalDNS.MustSync()
	want := append(ownedByExternalDNS(roms, 300, "192.0.2.100"), ownedByExternalDNS(photos, 300, "192.0.2.100")...)
	requireRecordSets(t, "after the first run", node, zone.Id, append(want, ownedByExternalDNS(books, 600, "192.0.2.100")...)...)
	requireResolves(t, node, roms+".", roms+". 300 A 192.0.2.100")
	requireUnchangedBySync("after the first run")

	kubernetes.Set("192.0.2.101", harness.Route{Host: roms}, harness.Route{Host: books, TTL: "900"})
	externalDNS.MustSync()
	requireRecordSets(t, "after another address and TTL and without a route", node, zone.Id,
		append(ownedByExternalDNS(roms, 300, "192.0.2.101"), ownedByExternalDNS(books, 900, "192.0.2.101")...)...)
	requireUnchangedBySync("after the changes")

	kubernetes.Set("192.0.2.101")
	externalDNS.MustSync()
	requireRecordSets(t, "without routes", node, zone.Id)
}

func TestExternalDNSCreatesMoreRecordsThanOneUpdateHas(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	kubernetes, externalDNS := startWithExternalDNS(t, node)
	var routes []harness.Route
	var want []string
	for i := range 60 {
		host := fmt.Sprintf("app-%d.home.example", i)
		routes = append(routes, harness.Route{Host: host})
		want = append(want, ownedByExternalDNS(host, 300, "192.0.2.100")...)
	}
	kubernetes.Set("192.0.2.100", routes...)
	externalDNS.MustSync()
	requireRecordSets(t, "after the first run", node, zone.Id, want...)
	before := serial(t, node, zone.Id)
	externalDNS.MustSync()
	if after := serial(t, node, zone.Id); after != before {
		t.Errorf("a second run raised the serial number from %d to %d", before, after)
	}
}

func TestExternalDNSAndHashicorpDNSShareAZone(t *testing.T) {
	t.Parallel()
	node, zone, tofu := startWithHashicorpDNS(t)
	kubernetes, externalDNS := startWithExternalDNS(t, node)
	const roms = "roms.home.example"

	tofu.Write(labRecords)
	tofu.Apply()
	kubernetes.Set("192.0.2.100", harness.Route{Host: roms}, harness.Route{Host: "id.home.example"})
	externalDNS.MustSync()
	both := append(ownedByExternalDNS(roms, 300, "192.0.2.100"),
		"id.home.example 3600 A 192.0.2.30 by tofu",
		"*.int.home.example 300 A 192.0.2.50 by tofu",
		"apprise.int.home.example 300 A 192.0.2.30 by tofu",
	)
	requireRecordSets(t, "after both tools", node, zone.Id, both...)
	tofu.RequireEmptyPlan()

	// Without its registry, external-dns takes every record in the zone for its own.
	refused := newExternalDNS(t, node, kubernetes, "noop").Sync()
	if !strings.Contains(refused.Stderr, "REFUSED") {
		t.Errorf("external-dns without a registry was not refused: %s", refused.Stderr)
	}
	node.RequireLogged(`belongs to the update key \"tofu\"`)
	requireRecordSets(t, "after external-dns tried to delete the records of tofu", node, zone.Id, both...)

	tofu.Write(labRecords + `
resource "dns_a_record_set" "roms" {
  zone      = "home.example."
  name      = "roms"
  addresses = ["192.0.2.66"]
  ttl       = 300
}
`)
	if errs := tofu.Refused("apply", "-auto-approve"); !strings.Contains(errs[0].Summary, "REFUSED") {
		t.Errorf("the error is %+v", errs)
	}
	node.RequireLogged(`belongs to the update key \"external-dns\"`)
	tofu.MustRun("import", "dns_a_record_set.roms", roms+".")
	tofu.Write(labRecords)
	if errs := tofu.Refused("apply", "-auto-approve"); !strings.Contains(errs[0].Summary, "REFUSED") {
		t.Errorf("the error for a deletion is %+v", errs)
	}
	requireRecordSets(t, "after tofu tried to change and delete a record of external-dns", node, zone.Id, both...)
}
