package test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func startWithExternalDNS(t *testing.T) (*harness.Node, client.Zone, *harness.Kubernetes, *harness.ExternalDNS) {
	t.Helper()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	kubernetes, externalDNS := newKubernetesAndExternalDNS(t, node)
	return node, zone, kubernetes, externalDNS
}

// newKubernetesAndExternalDNS gives the zone home.example to an external-dns.
func newKubernetesAndExternalDNS(t *testing.T, node *harness.Node) (*harness.Kubernetes, *harness.ExternalDNS) {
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
		fmt.Sprintf("%s. %d A %s by external-dns", host, ttl, address),
		fmt.Sprintf(`_extdns.a-%s. 300 TXT "heritage=external-dns,external-dns/owner=k8s-lan,external-dns/resource=httproute/apps/%[1]s" by external-dns`, host),
	}
}

// requireNothingToSync runs external-dns again, which must not even send an
// update that changes nothing.
func requireNothingToSync(t *testing.T, what string, externalDNS *harness.ExternalDNS) {
	t.Helper()
	if log := externalDNS.MustSync(); !strings.Contains(log, "All records are already up to date") {
		t.Errorf("%s another run made changes: %s", what, log)
	}
}

func TestExternalDNSKeepsRecordSetsInStepWithRoutes(t *testing.T) {
	t.Parallel()
	node, zone, kubernetes, externalDNS := startWithExternalDNS(t)
	const roms, books = "roms.home.example", "books.home.example"

	kubernetes.Set("192.0.2.100", harness.HTTPRoute{Host: roms}, harness.HTTPRoute{Host: books, TTL: "600"},
		harness.HTTPRoute{Host: "photos.home.example"}, harness.HTTPRoute{Host: "excluded.int.home.example"})
	externalDNS.MustSync()
	requireRecordSets(t, "after the first run", node, zone.Id, slices.Concat(
		ownedByExternalDNS(roms, 300, "192.0.2.100"), ownedByExternalDNS(books, 600, "192.0.2.100"),
		ownedByExternalDNS("photos.home.example", 300, "192.0.2.100"))...)
	requireResolves(t, node, roms+".", roms+". 300 A 192.0.2.100")
	requireNothingToSync(t, "after the first run", externalDNS)

	kubernetes.Set("192.0.2.101", harness.HTTPRoute{Host: roms}, harness.HTTPRoute{Host: books, TTL: "900"})
	externalDNS.MustSync()
	requireRecordSets(t, "after another address and TTL and without a route", node, zone.Id, slices.Concat(
		ownedByExternalDNS(roms, 300, "192.0.2.101"), ownedByExternalDNS(books, 900, "192.0.2.101"))...)
	requireNothingToSync(t, "after the changes", externalDNS)

	kubernetes.Set("192.0.2.101")
	externalDNS.MustSync()
	requireRecordSets(t, "without routes", node, zone.Id)
}

// external-dns compares the TTL that the route wants with the one that it raised
// to the minimum, so each run sends the record set again.
func TestExternalDNSRepeatsATTLBelowItsMinimumWithoutAChange(t *testing.T) {
	t.Parallel()
	node, zone, kubernetes, externalDNS := startWithExternalDNS(t)
	kubernetes.Set("192.0.2.100", harness.HTTPRoute{Host: "roms.home.example", TTL: "60"})
	externalDNS.MustSync()
	before := serial(t, node, zone.Id)
	if log, sent := externalDNS.MustSync(), "Adding RR: roms.home.example 300 A 192.0.2.100"; !strings.Contains(log, sent) {
		t.Errorf("the second run did not log %q: %s", sent, log)
	}
	requireRecordSets(t, "after two runs", node, zone.Id, ownedByExternalDNS("roms.home.example", 300, "192.0.2.100")...)
	if after := serial(t, node, zone.Id); after != before {
		t.Errorf("the second run raised the serial number from %d to %d", before, after)
	}
}

func TestExternalDNSNeedsSeveralUpdatesForManyRoutes(t *testing.T) {
	t.Parallel()
	node, zone, kubernetes, externalDNS := startWithExternalDNS(t)
	var routes []harness.HTTPRoute
	var want []string
	for i := range 60 {
		host := fmt.Sprintf("app-%d.home.example", i)
		routes = append(routes, harness.HTTPRoute{Host: host})
		want = append(want, ownedByExternalDNS(host, 300, "192.0.2.100")...)
	}
	kubernetes.Set("192.0.2.100", routes...)
	externalDNS.MustSync()
	requireRecordSets(t, "after the first run", node, zone.Id, want...)
	requireNothingToSync(t, "after the first run", externalDNS)
}

// sharedZone is the zone home.example with record sets of both tools.
type sharedZone struct {
	node       *harness.Node
	id         string
	tofu       *harness.Tofu
	kubernetes *harness.Kubernetes
	content    []string
}

const sharedRoms = "roms.home.example"

func startWithBothTools(t *testing.T) sharedZone {
	t.Helper()
	node, zone, tofu := startWithHashicorpDNS(t)
	kubernetes, externalDNS := newKubernetesAndExternalDNS(t, node)
	tofu.Write(labRecords)
	tofu.Apply()
	kubernetes.Set("192.0.2.100", harness.HTTPRoute{Host: sharedRoms}, harness.HTTPRoute{Host: "id.home.example"})
	externalDNS.MustSync()
	shared := sharedZone{node, zone.Id, tofu, kubernetes, append(ownedByExternalDNS(sharedRoms, 300, "192.0.2.100"),
		"id.home.example. 3600 A 192.0.2.30 by tofu",
		"*.int.home.example. 300 A 192.0.2.50 by tofu",
		"apprise.int.home.example. 300 A 192.0.2.30 by tofu",
	)}
	shared.requireUnchanged(t, "after both tools")
	return shared
}

func (s sharedZone) requireUnchanged(t *testing.T, what string) {
	t.Helper()
	requireRecordSets(t, what, s.node, s.id, s.content...)
}

func TestExternalDNSAndHashicorpDNSShareAZone(t *testing.T) {
	t.Parallel()
	shared := startWithBothTools(t)
	shared.tofu.RequireEmptyPlan()
}

func TestExternalDNSCannotChangeWhatHashicorpDNSOwns(t *testing.T) {
	t.Parallel()
	shared := startWithBothTools(t)
	// Without its registry, external-dns takes every record set for its own.
	unregistered := newExternalDNS(t, shared.node, shared.kubernetes, "noop")
	requireRefused := func(attempt, sent string) {
		t.Helper()
		log := unregistered.Sync().Stderr
		if !strings.Contains(log, sent) || !strings.Contains(log, "REFUSED") {
			t.Errorf("external-dns did not try %s, or was not refused: %s", attempt, log)
		}
		shared.requireUnchanged(t, "after external-dns tried "+attempt)
	}
	requireRefused("to change a record set of tofu", "Adding RR: id.home.example 300 A 192.0.2.100")
	shared.kubernetes.Set("192.0.2.100", harness.HTTPRoute{Host: sharedRoms})
	requireRefused("to delete a record set of tofu", "Removing RR: id.home.example 3600 A 192.0.2.30")
	shared.node.RequireLogged(`belongs to the update key \"tofu\"`)
}

func TestHashicorpDNSCannotChangeWhatExternalDNSOwns(t *testing.T) {
	t.Parallel()
	shared := startWithBothTools(t)
	const address = "dns_a_record_set.roms"
	requireRefused := func(attempt, action string) {
		t.Helper()
		requirePlan(t, shared.tofu, map[string]string{address: action})
		if errs := shared.tofu.Refused("apply", "-auto-approve"); !strings.Contains(errs[0].Summary, "REFUSED") {
			t.Errorf("the error when tofu tried %s is %+v", attempt, errs)
		}
		shared.requireUnchanged(t, "after tofu tried "+attempt)
	}
	shared.tofu.Write(labRecords + `
resource "dns_a_record_set" "roms" {
  zone      = "home.example."
  name      = "roms"
  addresses = ["192.0.2.66"]
  ttl       = 300
}
`)
	requireRefused("to create a record set of external-dns", "create")
	shared.tofu.MustRun("import", address, sharedRoms+".")
	requireRefused("to change a record set of external-dns", "update")
	shared.tofu.Write(labRecords)
	requireRefused("to delete a record set of external-dns", "delete")
	shared.node.RequireLogged(`belongs to the update key \"external-dns\"`)
}
