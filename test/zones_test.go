package test

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func listZones(t *testing.T, node *harness.Node) []client.Zone {
	t.Helper()
	response, err := node.AdminClient().ListZonesWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("listing zones answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.Zones
}

func listRecordSets(t *testing.T, node *harness.Node, zoneID string) []client.RecordSet {
	t.Helper()
	response, err := node.AdminClient().ListRecordSetsWithResponse(t.Context(), zoneID)
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("listing record sets answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.RecordSets
}

func serial(t *testing.T, node *harness.Node, zoneID string) int32 {
	t.Helper()
	response, err := node.AdminClient().GetZoneWithResponse(t.Context(), zoneID)
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("reading the zone answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.Serial
}

func resolve(t *testing.T, node *harness.Node, name string) []string {
	t.Helper()
	return show(ask(t, node, "udp", question{name: name, recordType: dnsmessage.TypeA}).Answers)
}

func TestZonesAndRecordSetsSurviveARestart(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	for _, name := range []string{"home.example", "Lab.Example."} {
		zone := createZone(t, node, client.ZoneSettings{Name: name})
		createRecordSet(t, node, zone.Id, recordSet("www."+name, "A", 60, "192.0.2.1"))
		createRecordSet(t, node, zone.Id, recordSet("*."+name, "CNAME", 60, "www.home.example."))
	}
	zones := listZones(t, node)
	sets := listRecordSets(t, node, zones[0].Id)
	if len(zones) != 2 || len(sets) != 2 || zones[0].Id == zones[1].Id || sets[0].Id == sets[1].Id {
		t.Fatalf("zones %+v, record sets %+v", zones, sets)
	}
	if zones[1].Name != "Lab.Example." {
		t.Errorf("the name reads as %q, not as it was written", zones[1].Name)
	}

	node.Restart()
	if got := resolve(t, node, "x.lab.example."); !slices.Equal(got, []string{"x.lab.example. 60 CNAME www.home.example.", "www.home.example. 60 A 192.0.2.1"}) {
		t.Errorf("after a restart the answer is %q", got)
	}
	if got := listZones(t, node); !reflect.DeepEqual(got, zones) {
		t.Errorf("zones after a restart %+v, want %+v", got, zones)
	}
	if got := listRecordSets(t, node, zones[0].Id); !reflect.DeepEqual(got, sets) {
		t.Errorf("record sets after a restart %+v, want %+v", got, sets)
	}
}

func TestEveryWriteIsVisibleInDNSAtOnceAndRaisesTheSerial(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api := node.AdminClient()
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	last := zone.Serial
	raised := func(change string) {
		t.Helper()
		now := serial(t, node, zone.Id)
		if now <= last {
			t.Errorf("%s: serial %d after %d", change, now, last)
		}
		last = now
		soa := ask(t, node, "udp", question{name: "home.example.", recordType: dnsmessage.TypeSOA}).Answers
		if got := soa[0].Body.(*dnsmessage.SOAResource).Serial; got != uint32(now) {
			t.Errorf("%s: the SOA has serial %d, and the API %d", change, got, now)
		}
	}

	set := createRecordSet(t, node, zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	if got := resolve(t, node, "www.home.example."); !slices.Equal(got, []string{"www.home.example. 60 A 192.0.2.1"}) {
		t.Errorf("after creating: %q", got)
	}
	raised("creating a record set")

	replaced, err := api.ReplaceRecordSetWithResponse(t.Context(), zone.Id, set.Id, recordSet("www.home.example", "A", 90, "192.0.2.2"))
	if err != nil {
		t.Fatal(err)
	}
	if replaced.JSON200 == nil || replaced.JSON200.Id != set.Id || replaced.JSON200.Ttl != 90 {
		t.Errorf("replacing answered %s: %s", replaced.Status(), replaced.Body)
	}
	if got := resolve(t, node, "www.home.example."); !slices.Equal(got, []string{"www.home.example. 90 A 192.0.2.2"}) {
		t.Errorf("after replacing: %q", got)
	}
	raised("replacing a record set")

	mailbox, zero := `joe\.north.home.example.`, int32(0)
	settings := client.ZoneSettings{Name: "home.example", Soa: &client.SOA{Mailbox: &mailbox, NegativeTtl: &zero}}
	changed, err := api.ReplaceZoneWithResponse(t.Context(), zone.Id, settings)
	if err != nil {
		t.Fatal(err)
	}
	if changed.JSON200 == nil || *changed.JSON200.Soa.Mailbox != mailbox || changed.JSON200.Soa.NegativeTtl == nil || *changed.JSON200.Soa.NegativeTtl != 0 {
		t.Errorf("replacing the zone answered %s: %s", changed.Status(), changed.Body)
	}
	packet := exchange(t, "udp", node.DNSAddresses[0], question{name: "home.example.", recordType: dnsmessage.TypeSOA}.pack(t))
	if !strings.Contains(string(packet), "\x09joe.north\x04home") {
		t.Errorf("the SOA does not have the mailbox: %q", packet)
	}
	if now := serial(t, node, zone.Id); now <= last {
		t.Errorf("replacing the zone: serial %d after %d", now, last)
	} else {
		last = now
	}
	settings.Soa = nil
	if _, err := api.ReplaceZoneWithResponse(t.Context(), zone.Id, settings); err != nil {
		t.Fatal(err)
	}
	raised("going back to the default SOA")

	deleted, err := api.DeleteRecordSetWithResponse(t.Context(), zone.Id, set.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got := ask(t, node, "udp", question{name: "www.home.example.", recordType: dnsmessage.TypeA}); deleted.StatusCode() != http.StatusNoContent || got.RCode != dnsmessage.RCodeNameError {
		t.Errorf("deleting answered %s, and then DNS %s", deleted.Status(), got.RCode)
	}
	raised("deleting a record set")

	gone, err := api.DeleteZoneWithResponse(t.Context(), zone.Id, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := ask(t, node, "udp", question{name: "home.example.", recordType: dnsmessage.TypeSOA}); gone.StatusCode() != http.StatusNoContent || got.RCode != dnsmessage.RCodeRefused {
		t.Errorf("deleting the zone answered %s, and then DNS %s", gone.Status(), got.RCode)
	}
}

func TestRepeatingAWriteChangesNothing(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api := node.AdminClient()
	settings := client.ZoneSettings{Name: "home.example"}
	zone := createZone(t, node, settings)
	if again, err := api.CreateZoneWithResponse(t.Context(), settings); err != nil || again.JSON200 == nil || !reflect.DeepEqual(*again.JSON200, zone) {
		t.Errorf("creating the zone again: %v, %s: %s, want 200 and %+v", err, again.Status(), again.Body, zone)
	}
	www := recordSet("www.home.example", "A", 60, "192.0.2.1")
	set := createRecordSet(t, node, zone.Id, www)
	before := serial(t, node, zone.Id)

	if again, err := api.CreateRecordSetWithResponse(t.Context(), zone.Id, www); err != nil || again.JSON200 == nil || !reflect.DeepEqual(*again.JSON200, set) {
		t.Errorf("creating the record set again: %v, %s: %s, want 200 and %+v", err, again.Status(), again.Body, set)
	}
	if replaced, err := api.ReplaceRecordSetWithResponse(t.Context(), zone.Id, set.Id, www); err != nil || !reflect.DeepEqual(*replaced.JSON200, set) {
		t.Errorf("replacing it with itself: %v, %s", err, replaced.Body)
	}
	if replaced, err := api.ReplaceZoneWithResponse(t.Context(), zone.Id, settings); err != nil || replaced.JSON200 == nil {
		t.Errorf("replacing the zone with itself: %v", err)
	}
	if after := serial(t, node, zone.Id); after != before {
		t.Errorf("serial %d, want still %d", after, before)
	}
	if _, err := api.DeleteRecordSetWithResponse(t.Context(), zone.Id, set.Id); err != nil {
		t.Fatal(err)
	}
	before = serial(t, node, zone.Id)
	if again, err := api.DeleteRecordSetWithResponse(t.Context(), zone.Id, set.Id); err != nil || again.StatusCode() != http.StatusNotFound {
		t.Errorf("deleting again: %v, %s", err, again.Status())
	}
	if after := serial(t, node, zone.Id); after != before {
		t.Errorf("serial %d after deleting again, want still %d", after, before)
	}
}

func TestRefusedWritesNameTheAttributeAndTheReason(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api := node.AdminClient()
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	www := createRecordSet(t, node, zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	createRecordSet(t, node, zone.Id, recordSet("alias.home.example", "CNAME", 60, "www.home.example."))
	before := serial(t, node, zone.Id)

	for _, test := range []struct {
		settings client.RecordSetSettings
		status   int
		location string
		reason   string
	}{
		{recordSet("www.elsewhere.example", "A", 60, "192.0.2.1"), 422, "body.name", "not in the zone"},
		{recordSet("www..home.example", "A", 60, "192.0.2.1"), 422, "body.name", "empty label"},
		{recordSet(`HP 4\.1.home.example`, "A", 60, "192.0.2.1"), 422, "body.name", "dot inside a label"},
		{recordSet("a.home.example", "SOA", 60, "x"), 422, "body.type", "soa settings make that record"},
		{recordSet("a.home.example", "RRSIG", 60, "x"), 422, "body.type", "does not sign its zones"},
		{recordSet("a.home.example", "ANY", 60, "x"), 422, "body.type", "only exists in a question"},
		{recordSet("a.home.example", "NOPE", 60, "x"), 422, "body.type", "not a supported record type"},
		{recordSet("a.home.example", "SRV", 60, "0 5 5060 sip"), 422, "body.values[0]", "trailing dot"},
		{recordSet("a.home.example", "HTTPS", 60, "1 . alpn=h2,h3 port=443", "1 . port=443 alpn=h2,h3"), 422, "body.values[1]", "more than once"},
		{recordSet("home.example", "DS", 60, "60485 13 2 "+digest32), 409, "body.type", "zone above"},
		{recordSet("a.home.example", "A", -1, "192.0.2.1"), 422, "body.ttl", ">= 0"},
		{recordSet("a.home.example", "A", 60), 422, "body.values", ""},
		{recordSet("a.home.example", "A", 60, "192.0.2.1", "192.0.2"), 422, "body.values[1]", "IPv4"},
		{recordSet("a.home.example", "AAAA", 60, "2001:db8::1", "2001:DB8:0::1"), 422, "body.values[1]", "more than once"},
		{recordSet("a.home.example", "CNAME", 60, "b.home.example.", "c.home.example."), 422, "body.values", "only one CNAME"},
		{recordSet("*.home.example", "NS", 60, "ns.home.example."), 422, "body.type", "wildcard"},
		{recordSet("home.example", "CNAME", 60, "www.home.example."), 409, "body.type", "SOA"},
		{recordSet("www.home.example", "CNAME", 60, "b.home.example."), 409, "body.type", "other record sets"},
		{recordSet("ALIAS.home.example", "A", 60, "192.0.2.1"), 409, "body.type", "CNAME"},
		{recordSet("WWW.home.example", "A", 60, "192.0.2.9"), 409, "body.name", www.Id},
	} {
		response, err := api.CreateRecordSetWithResponse(t.Context(), zone.Id, test.settings)
		if err != nil {
			t.Fatal(err)
		}
		if body := string(response.Body); response.StatusCode() != test.status || !strings.Contains(body, `"`+test.location+`"`) || !strings.Contains(body, test.reason) && !strings.Contains(body, strings.ReplaceAll(test.reason, ">", `\u003e`)) {
			t.Errorf("%+v answered %s: %s", test.settings, response.Status(), body)
		}
	}

	for _, settings := range []client.RecordSetSettings{
		recordSet("other.home.example", "A", 60, "192.0.2.1"),
		recordSet("www.home.example", "TXT", 60, `"x"`),
	} {
		if response, err := api.ReplaceRecordSetWithResponse(t.Context(), zone.Id, www.Id, settings); err != nil || response.StatusCode() != 422 {
			t.Errorf("replacing it with %+v: %v, %s", settings, err, response.Body)
		}
	}
	if response, err := api.ReplaceZoneWithResponse(t.Context(), zone.Id, client.ZoneSettings{Name: "other.example"}); err != nil || response.StatusCode() != 422 {
		t.Errorf("renaming the zone: %v, %s", err, response.Body)
	}
	ttl := int32(1)
	if response, err := api.CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: "HOME.example.", Soa: &client.SOA{Ttl: &ttl}}); err != nil || response.StatusCode() != 409 || !strings.Contains(string(response.Body), zone.Id) {
		t.Errorf("creating the zone with other settings: %v, %s", err, response.Body)
	}
	if after := serial(t, node, zone.Id); after != before {
		t.Errorf("serial %d after refused writes, want still %d", after, before)
	}
}

func TestObjectsThatDoNotExistAnswer404(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	web := node.HTTPClient()
	for _, target := range []string{
		"GET /v1/zones/none", "DELETE /v1/zones/none", "GET /v1/zones/none/record-sets",
		"GET /v1/zones/" + zone.Id + "/record-sets/none", "DELETE /v1/zones/" + zone.Id + "/record-sets/none",
	} {
		method, path, _ := strings.Cut(target, " ")
		request, err := http.NewRequestWithContext(t.Context(), method, node.URL()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.SetBasicAuth(harness.AdminUser, harness.AdminPassword)
		response, err := web.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Errorf("%s answered %s", target, response.Status)
		}
	}
}

func TestNullSOASettingMeansTheDefault(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	want := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	for _, soa := range []string{`null`, `{}`, `{"refresh":null,"mailbox":null}`} {
		body := strings.NewReader(`{"name":"home.example","soa":` + soa + `}`)
		response, err := node.AdminClient().CreateZoneWithBodyWithResponse(t.Context(), "application/json", body)
		if err != nil {
			t.Fatal(err)
		}
		if response.JSON200 == nil || !reflect.DeepEqual(*response.JSON200, want) {
			t.Errorf("soa %s answered %s: %s", soa, response.Status(), response.Body)
		}
	}
}

func TestWritesToObjectsThatDoNotExistAnswer404(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api := node.AdminClient()
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	www := recordSet("www.home.example", "A", 60, "192.0.2.1")

	replacedZone, err := api.ReplaceZoneWithResponse(t.Context(), "none", client.ZoneSettings{Name: "home.example"})
	if err != nil {
		t.Fatal(err)
	}
	created, err := api.CreateRecordSetWithResponse(t.Context(), "none", www)
	if err != nil {
		t.Fatal(err)
	}
	replacedSet, err := api.ReplaceRecordSetWithResponse(t.Context(), zone.Id, "none", www)
	if err != nil {
		t.Fatal(err)
	}
	for request, status := range map[string]int{
		"replacing a zone":                 replacedZone.StatusCode(),
		"creating a record set in no zone": created.StatusCode(),
		"replacing a record set":           replacedSet.StatusCode(),
	} {
		if status != http.StatusNotFound {
			t.Errorf("%s answered %d", request, status)
		}
	}
}
