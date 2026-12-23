package test

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func withReverse(settings client.RecordSetSettings) client.RecordSetSettings {
	yes := true
	settings.ReverseRecords = &yes
	return settings
}

func requirePTR(t *testing.T, node *harness.Node, when, name string, want ...string) {
	t.Helper()
	got := show(ask(t, node, "udp", question{name: name, recordType: dnsmessage.TypePTR}).Answers)
	for i := range want {
		want[i] = name + " " + want[i]
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s: %s answers %q, want %q", when, name, got, want)
	}
}

func TestReverseRecordsFollowTheirAddresses(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api, ctx := node.AdminClient(), t.Context()
	home := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	reverse := createZone(t, node, client.ZoneSettings{Name: "2.0.192.in-addr.arpa"}).Id
	last := serial(t, node, reverse)
	raised := func(when string) {
		t.Helper()
		now := serial(t, node, reverse)
		if now <= last {
			t.Errorf("%s: the reverse zone has serial %d after %d", when, now, last)
		}
		last = now
	}

	www := withReverse(recordSet("www.home.example", "A", 60, "192.0.2.1"))
	set := createRecordSet(t, node, home, www)
	requirePTR(t, node, "after creating", ptr1, "60 PTR www.home.example.")
	raised("after creating")

	www.Values, www.Ttl = []string{"192.0.2.2"}, 90
	requireStatus(t, "replacing", 200, `"reverse_records":true`)(api.ReplaceRecordSetWithResponse(ctx, home, set.Id, www))
	requirePTR(t, node, "after another address", ptr1)
	requirePTR(t, node, "after another address", ptr2, "90 PTR www.home.example.")
	raised("after another address")

	www.ReverseRecords = nil
	requireStatus(t, "replacing", 200, `"reverse_records":false`)(api.ReplaceRecordSetWithResponse(ctx, home, set.Id, www))
	requirePTR(t, node, "without the setting", ptr2)
	raised("without the setting")

	requireStatus(t, "replacing", 200, "")(api.ReplaceRecordSetWithResponse(ctx, home, set.Id, withReverse(www)))
	requirePTR(t, node, "with the setting again", ptr2, "90 PTR www.home.example.")
	requireStatus(t, "deleting", 204, "")(api.DeleteRecordSetWithResponse(ctx, home, set.Id))
	requirePTR(t, node, "after deleting", ptr2)
	raised("after deleting")

	createRecordSet(t, node, home, withReverse(www))
	requirePTR(t, node, "after creating again", ptr2, "90 PTR www.home.example.")
	requireStatus(t, "deleting the zone", 204, "")(api.DeleteZoneWithResponse(ctx, home, nil))
	requirePTR(t, node, "after deleting the zone", ptr2)
}

const (
	ptr1 = "1.2.0.192.in-addr.arpa."
	ptr2 = "2.2.0.192.in-addr.arpa."
)

func getRecordSet(t *testing.T, node *harness.Node, zone, id string) client.RecordSet {
	t.Helper()
	got, err := node.AdminClient().GetRecordSetWithResponse(t.Context(), zone, id)
	if err != nil || got.JSON200 == nil {
		t.Fatalf("reading the record set: %v, %s", err, got.Body)
	}
	return *got.JSON200
}

// requireConflict wants one conflict that names the address and has the reason,
// or none when the address is empty.
func requireConflict(t *testing.T, when string, set client.RecordSet, address, reason string) {
	t.Helper()
	var got []client.ReverseConflict
	if set.ReverseConflicts != nil {
		got = *set.ReverseConflicts
	}
	if address == "" {
		if len(got) != 0 {
			t.Errorf("%s: conflicts %+v, want none", when, got)
		}
		return
	}
	if len(got) != 1 || got[0].Address != address || !strings.Contains(got[0].Reason, reason) {
		t.Errorf("%s: conflicts %+v, want one for %s with %q", when, got, address, reason)
	}
}

func generatedIn(t *testing.T, node *harness.Node, zone string) []client.RecordSet {
	t.Helper()
	var generated []client.RecordSet
	for _, set := range listRecordSets(t, node, zone) {
		if set.Generated != nil && *set.Generated {
			generated = append(generated, set)
		}
	}
	return generated
}

func TestReverseZonesAtAnyLabelWorkForIPv4AndIPv6(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	home := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	set4 := createRecordSet(t, node, home, withReverse(recordSet("www.home.example", "A", 60, "192.0.2.1", "10.1.2.3")))
	createRecordSet(t, node, home, withReverse(recordSet("www.home.example", "AAAA", 60, "2001:DB8::a1")))
	requireConflict(t, "without a reverse zone", set4, "", "")
	const ptr6 = "1.a.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.8.b.d.0.1.0.0.2.ip6.arpa."
	for _, zone := range []string{
		"in-addr.arpa", "192.in-addr.arpa", "2.0.192.IN-ADDR.arpa.", "1.2.0.192.in-addr.arpa",
		"ip6.arpa", "0.0.2.ip6.arpa", "0.0.0.0.8.b.d.0.1.0.0.2.ip6.arpa", ptr6,
	} {
		name := ptr1
		if strings.HasSuffix(zone, "ip6.arpa") || strings.HasSuffix(zone, "ip6.arpa.") {
			name = ptr6
		}
		created := createZone(t, node, client.ZoneSettings{Name: zone})
		requirePTR(t, node, "after creating "+zone, name, "60 PTR www.home.example.")
		want := 1
		if zone == "in-addr.arpa" {
			want = 2
		}
		if got := generatedIn(t, node, created.Id); len(got) != want {
			t.Errorf("%s has the generated record sets %+v, want %d", zone, got, want)
		}
		if created.Serial != serial(t, node, created.Id) {
			t.Errorf("creating %s answered with the serial %d, and a read with %d", zone, created.Serial, serial(t, node, created.Id))
		}
	}
	zones := listZones(t, node)
	for _, zone := range zones {
		if zone.Name == "192.in-addr.arpa" {
			if got := generatedIn(t, node, zone.Id); len(got) != 0 {
				t.Errorf("%s still has %+v, though a more specific zone exists", zone.Name, got)
			}
		}
	}
	for _, zone := range zones {
		if strings.HasPrefix(zone.Name, "1.2.0") || strings.HasPrefix(zone.Name, "2.0.192") {
			requireStatus(t, "deleting "+zone.Name, 204, "")(node.AdminClient().DeleteZoneWithResponse(t.Context(), zone.Id, nil))
		}
	}
	requirePTR(t, node, "after deleting the more specific zones", ptr1, "60 PTR www.home.example.")
	node.Restart()
	requirePTR(t, node, "after a restart", ptr1, "60 PTR www.home.example.")
	requirePTR(t, node, "after a restart", ptr6, "60 PTR www.home.example.")
}

func TestPTRWrittenByHandIsKeptAndReported(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api, ctx := node.AdminClient(), t.Context()
	home := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	reverse := createZone(t, node, client.ZoneSettings{Name: "2.0.192.in-addr.arpa"}).Id
	byHand := createRecordSet(t, node, reverse, recordSet(ptr1, "PTR", 30, "hand.home.example."))
	set := createRecordSet(t, node, home, withReverse(recordSet("www.home.example", "A", 60, "192.0.2.1", "192.0.2.2")))
	const reason = "was not generated"
	requireConflict(t, "the answer to the creation", set, "192.0.2.1", reason)
	requireConflict(t, "a read", getRecordSet(t, node, home, set.Id), "192.0.2.1", byHand.Id)
	requireConflict(t, "the list", listRecordSets(t, node, home)[0], "192.0.2.1", "the emergency admin")
	requirePTR(t, node, "beside one by hand", ptr1, "30 PTR hand.home.example.")
	requirePTR(t, node, "beside one by hand", ptr2, "60 PTR www.home.example.")

	requireStatus(t, "deleting the one by hand", 204, "")(api.DeleteRecordSetWithResponse(ctx, reverse, byHand.Id))
	requirePTR(t, node, "after deleting the one by hand", ptr1, "60 PTR www.home.example.")
	requireConflict(t, "after deleting the one by hand", getRecordSet(t, node, home, set.Id), "", "")

	for _, test := range []struct{ name, recordType, value, reason string }{
		{ptr1, "PTR", "hand.home.example.", reason},
		{ptr1, "CNAME", "1.0/25.2.0.192.in-addr.arpa.", "it has a CNAME"},
		{ptr1, "NS", "ns.home.example.", "is delegated"},
	} {
		inTheWay := createRecordSet(t, node, reverse, recordSet(test.name, test.recordType, 30, test.value))
		requireConflict(t, "after a "+test.recordType, getRecordSet(t, node, home, set.Id), "192.0.2.1", test.reason)
		if got := generatedIn(t, node, reverse); len(got) != 1 || got[0].Name != ptr2 {
			t.Errorf("after a %s the generated record sets are %+v", test.recordType, got)
		}
		requireStatus(t, "deleting the "+test.recordType, 204, "")(api.DeleteRecordSetWithResponse(ctx, reverse, inTheWay.Id))
		requirePTR(t, node, "after deleting the "+test.recordType, ptr1, "60 PTR www.home.example.")
	}

	before := serial(t, node, reverse)
	requireStatus(t, "a refused creation", 422, "")(api.CreateRecordSetWithResponse(ctx, reverse, recordSet(ptr1, "PTR", 30, "short")))
	requireStatus(t, "a refused creation", 409, "own name")(api.CreateRecordSetWithResponse(ctx, reverse, recordSet("2.0.192.in-addr.arpa", "CNAME", 30, "a.example.")))
	// This one also takes the live generated records away until it is refused.
	otherTTL := withReverse(recordSet("www.home.example", "A", 90, "192.0.2.1", "192.0.2.2"))
	requireStatus(t, "a refused creation", 409, "already has a A record set")(api.CreateRecordSetWithResponse(ctx, home, otherTTL))
	requirePTR(t, node, "after refused changes", ptr1, "60 PTR www.home.example.")
	requirePTR(t, node, "after refused changes", ptr2, "60 PTR www.home.example.")
	if after := serial(t, node, reverse); after != before {
		t.Errorf("serial %d after refused changes, want still %d", after, before)
	}
}

func TestNamesThatShareAnAddressAllGetAReverseRecordInOrder(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api, ctx := node.AdminClient(), t.Context()
	home := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	reverse := createZone(t, node, client.ZoneSettings{Name: "2.0.192.in-addr.arpa"}).Id
	createRecordSet(t, node, home, withReverse(recordSet("b.home.example", "A", 60, "192.0.2.1")))
	createRecordSet(t, node, home, withReverse(recordSet("C.home.example", "A", 90, "192.0.2.1")))
	a := createRecordSet(t, node, home, withReverse(recordSet("a.home.example", "A", 30, "192.0.2.1")))
	createRecordSet(t, node, home, recordSet("d.home.example", "A", 10, "192.0.2.1"))
	requirePTR(t, node, "with three names", ptr1, "30 PTR a.home.example.", "30 PTR b.home.example.", "30 PTR C.home.example.")
	requireStatus(t, "deleting one", 204, "")(api.DeleteRecordSetWithResponse(ctx, home, a.Id))
	requirePTR(t, node, "with two names", ptr1, "60 PTR b.home.example.", "60 PTR C.home.example.")
	if got := generatedIn(t, node, reverse); len(got) != 1 {
		t.Errorf("the reverse zone has %+v, want one record set", got)
	}
}

func TestGeneratedRecordSetsCannotBeEdited(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api, ctx := node.AdminClient(), t.Context()
	home := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	reverse := createZone(t, node, client.ZoneSettings{Name: "2.0.192.in-addr.arpa"}).Id
	createRecordSet(t, node, home, withReverse(recordSet("www.home.example", "A", 60, "192.0.2.1")))
	generated := generatedIn(t, node, reverse)
	if len(generated) != 1 || generated[0].Name != ptr1 || generated[0].Type != "PTR" || generated[0].Owner != nil {
		t.Fatalf("the generated record sets are %+v", generated)
	}
	id := generated[0].Id
	if got := getRecordSet(t, node, reverse, id); got.Generated == nil || !*got.Generated {
		t.Errorf("a read does not show that it is generated: %+v", got)
	}
	refused := func(what string) func(answer, error) {
		return requireStatus(t, what, 409, "generated from the addresses of www.home.example.")
	}
	refused("replacing")(api.ReplaceRecordSetWithResponse(ctx, reverse, id, recordSet(ptr1, "PTR", 60, "x.example.")))
	refused("deleting")(api.DeleteRecordSetWithResponse(ctx, reverse, id))
	refused("taking over")(api.TakeOverRecordSetWithResponse(ctx, reverse, id))
	requirePTR(t, node, "after refused changes", ptr1, "60 PTR www.home.example.")
	node.Restart()
	if got := generatedIn(t, node, reverse); describe(got) != describe(generated) {
		t.Errorf("after a restart they are %s, want %s", describe(got), describe(generated))
	}
	requireStatus(t, "deleting the reverse zone", 204, "")(node.AdminClient().DeleteZoneWithResponse(ctx, reverse, nil))
}

func TestReverseRecordsNeedAnAddressAndAName(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api, ctx := node.AdminClient(), t.Context()
	home := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	for reason, settings := range map[string]client.RecordSetSettings{
		"only A and AAAA": recordSet("www.home.example", "TXT", 60, `"text"`),
		"a wildcard":      recordSet("*.home.example", "A", 60, "192.0.2.1"),
	} {
		requireStatus(t, reason, 422, reason)(api.CreateRecordSetWithResponse(ctx, home, withReverse(settings)))
		requireStatus(t, reason, 422, "body.reverse_records")(api.CreateRecordSetWithResponse(ctx, home, withReverse(settings)))
	}
}

func TestUpdateCannotChangeAGeneratedRecordSet(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	home := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	reverse := createZone(t, node, client.ZoneSettings{Name: "2.0.192.in-addr.arpa"}).Id
	createRecordSet(t, node, home, withReverse(recordSet("www.home.example", "A", 60, "192.0.2.1")))
	_, key := createUpdateKey(t, node, client.NewUpdateKey{Name: "dhcp", Zones: []string{"2.0.192.in-addr.arpa"}})
	before := serial(t, node, reverse)

	addPTR := func(name string) rawRR { return rawRR{name, dnsmessage.TypePTR, 1, 300, string(rawName("x.example"))} }
	key.update(t, node, "deleting it", updateOf("2.0.192.in-addr.arpa", deleteName(ptr1)), codeRefused)
	key.update(t, node, "adding to it", updateOf("2.0.192.in-addr.arpa", addPTR(ptr2), addPTR(ptr1)), codeRefused)
	requirePTR(t, node, "after the refusals", ptr1, "60 PTR www.home.example.")
	requirePTR(t, node, "after the refusals", ptr2)
	if now := serial(t, node, reverse); now != before {
		t.Errorf("the refusals raised the serial from %d to %d", before, now)
	}
	key.update(t, node, "a prerequisite sees it", updateOf("2.0.192.in-addr.arpa", addPTR(ptr2)).after(nameExists(ptr1)), codeSuccess)
	requirePTR(t, node, "after another record set", ptr2, "300 PTR x.example.")

	entries := auditHistory(t, node, client.ListAuditHistoryParams{WriterKind: new("update-key")}).Entries
	if len(entries) != 1 || deref(entries[0].Object.Name) != ptr2 {
		t.Errorf("the entries of the key are %s, want only the record set that it made", describe(entries))
	}
}
