package test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const publicSOA = "example. 60 SOA ns.example. joe.example. 1 0 0 0 60"

// answerPublicly has an address for every name but those that start with one of these words.
func answerPublicly(q harness.UpstreamQuery) *dnsmessage.Message {
	switch name := q.Name(); {
	case strings.HasPrefix(name, "gone."):
		m := q.Negative(dnsmessage.RCodeNameError, soaRecord("example.", 60, 60))
		m.AuthenticData = true
		return m
	case strings.HasPrefix(name, "dangling."):
		m := q.Negative(dnsmessage.RCodeNameError, soaRecord("example.", 60, 60))
		m.Answers = []dnsmessage.Resource{cname(name, 60, "gone.elsewhere.example.")}
		m.AuthenticData = true
		return m
	case strings.HasPrefix(name, "empty."):
		return q.Negative(dnsmessage.RCodeSuccess, soaRecord("example.", 60, 60))
	case strings.HasPrefix(name, "broken."):
		return q.Negative(dnsmessage.RCodeServerFailure)
	default:
		m := q.Reply(addressRecord(name, 60, 200))
		m.AuthenticData = true
		return m
	}
}

func overlayZone(name string) client.ZoneSettings {
	overlay := true
	return client.ZoneSettings{Name: name, Overlay: &overlay}
}

func askNode(t *testing.T, node *harness.Node, q clientQuery) dnsmessage.Message {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(exchange(t, "udp", node.DNSAddresses[0], q.pack(t))); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestOverlayZoneAsksUpstreamOnlyForNamesItDoesNotHold(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, answerPublicly)
	zone := createZone(t, node, overlayZone("home.example"))
	for _, set := range []client.RecordSetSettings{
		recordSet("www.home.example", "A", 60, "192.0.2.1"),
		recordSet("*.apps.home.example", "A", 60, "192.0.2.2"),
	} {
		createRecordSet(t, node, zone.Id, set)
	}
	lab := createZone(t, node, client.ZoneSettings{Name: "lab.home.example"})
	createRecordSet(t, node, lab.Id, recordSet("nas.lab.home.example", "A", 60, "192.0.2.3"))

	for _, test := range []struct {
		what       string
		name       string
		recordType dnsmessage.Type
		code       dnsmessage.RCode
		answer     string
		authority  string
		asked      bool
	}{
		{"a name it holds", "www.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "www.home.example. 60 A 192.0.2.1", "", false},
		{"another type of a name it holds", "www.home.example.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, "", "home.example.", false},
		{"a name below a wildcard", "any.apps.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "any.apps.home.example. 60 A 192.0.2.2", "", false},
		{"another type below a wildcard", "any.apps.home.example.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, "", "home.example.", false},
		{"a name it does not hold", "Public.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "Public.home.example. 60 A 192.0.2.200", "", true},
		{"a name that does not exist publicly", "gone.home.example.", dnsmessage.TypeA, dnsmessage.RCodeNameError, "", "example.", true},
		{"a type that does not exist publicly", "empty.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "", "example.", true},
		{"a name in the zone below", "nas.lab.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "nas.lab.home.example. 60 A 192.0.2.3", "", false},
		{"a missing name in the zone below", "tv.lab.home.example.", dnsmessage.TypeA, dnsmessage.RCodeNameError, "", "lab.home.example.", false},
	} {
		before := len(upstream.queries())
		got := askNode(t, node, clientQuery{name: test.name, recordType: test.recordType})
		var authority []string
		for _, r := range got.Authorities {
			authority = append(authority, r.Header.Name.String())
		}
		if got.RCode != test.code || strings.Join(show(got.Answers), ", ") != test.answer || strings.Join(authority, ", ") != test.authority {
			t.Errorf("%s: %s, answer %q, authority %q", test.what, got.RCode, show(got.Answers), show(got.Authorities))
		}
		if test.authority == "example." && !slices.Equal(show(got.Authorities), []string{publicSOA}) {
			t.Errorf("%s: the SOA is %q, not the public one", test.what, show(got.Authorities))
		}
		if asked := len(upstream.queries()) > before; asked != test.asked || got.Authoritative == test.asked {
			t.Errorf("%s: asked upstream %v, authoritative %v", test.what, asked, got.Authoritative)
		}
	}
}

func TestZoneIsSwitchedBetweenAuthoritativeAndOverlay(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, answerPublicly)
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	if zone.Overlay == nil || *zone.Overlay {
		t.Errorf("by default the zone is %s", describe(zone))
	}
	last := zone.Serial
	replace := func(body string, overlay bool) {
		t.Helper()
		response, err := node.AdminClient().ReplaceZoneWithBodyWithResponse(t.Context(), zone.Id, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if got := response.JSON200; got == nil || *got.Overlay != overlay || got.Serial <= last {
			t.Fatalf("%s answered %s: %s", body, response.Status(), response.Body)
		}
		last = response.JSON200.Serial
	}
	requireCode := func(want dnsmessage.RCode, queries int) {
		t.Helper()
		if got := askNode(t, node, clientQuery{name: "public.home.example."}); got.RCode != want {
			t.Errorf("answered %s, want %s", got.RCode, want)
		}
		upstream.requireQueries(t, "a name that the zone does not hold", queries)
	}

	requireCode(dnsmessage.RCodeNameError, 0)
	replace(`{"name":"home.example","overlay":true}`, true)
	requireCode(dnsmessage.RCodeSuccess, 1)

	if again, err := node.AdminClient().CreateZoneWithResponse(t.Context(), overlayZone("home.example")); err != nil || again.JSON200 == nil {
		t.Errorf("creating the same overlay again: %v, %s", err, again.Body)
	}
	if other, err := node.AdminClient().CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: "home.example"}); err != nil || other.StatusCode() != 409 {
		t.Errorf("creating it as authoritative: %v, %s", err, other.Body)
	}
	before := listZones(t, node)
	node.Restart()
	if after := listZones(t, node); !reflect.DeepEqual(after, before) {
		t.Errorf("after a restart the zones are %s, want %s", describe(after), describe(before))
	}

	replace(`{"name":"home.example","overlay":null}`, false)
	requireCode(dnsmessage.RCodeNameError, 1)
}

func TestLocalCNAMEIsFollowedUpstream(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, answerPublicly)
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	overlay := createZone(t, node, overlayZone("over.example"))
	for _, set := range []client.RecordSetSettings{
		recordSet("alias.home.example", "CNAME", 30, "Middle.home.example."),
		recordSet("middle.home.example", "CNAME", 30, "www.elsewhere.example."),
		recordSet("gone.home.example", "CNAME", 30, "gone.elsewhere.example."),
		recordSet("broken.home.example", "CNAME", 30, "broken.elsewhere.example."),
		recordSet("unasked.home.example", "CNAME", 30, "unasked.elsewhere.example."),
		recordSet("over.home.example", "CNAME", 30, "public.over.example."),
		recordSet("moved.home.example", "DNAME", 30, "new.elsewhere.example."),
	} {
		createRecordSet(t, node, zone.Id, set)
	}
	createRecordSet(t, node, overlay.Id, recordSet("alias.over.example", "CNAME", 30, "real.over.example."))

	movedAlias := strings.Join(show([]dnsmessage.Resource{
		rawRecord("moved.home.example.", typeDNAME, 30, labels("new", "elsewhere", "example")),
		cname("www.moved.home.example.", 30, "www.new.elsewhere.example."),
	}), ", ")
	const aliases = "alias.home.example. 30 CNAME Middle.home.example., Middle.home.example. 30 CNAME www.elsewhere.example."
	for _, test := range []struct {
		q         clientQuery
		code      dnsmessage.RCode
		answer    string
		authority string
		queries   int
	}{
		{clientQuery{name: "alias.home.example.", ad: true}, dnsmessage.RCodeSuccess, aliases + ", www.elsewhere.example. 60 A 192.0.2.200", "", 1},
		{clientQuery{name: "over.home.example."}, dnsmessage.RCodeSuccess, "over.home.example. 30 CNAME public.over.example., public.over.example. 60 A 192.0.2.200", "", 1},
		{clientQuery{name: "alias.over.example."}, dnsmessage.RCodeSuccess, "alias.over.example. 30 CNAME real.over.example., real.over.example. 60 A 192.0.2.200", "", 1},
		{clientQuery{name: "www.moved.home.example.", recordType: dnsmessage.TypeCNAME}, dnsmessage.RCodeSuccess, movedAlias, "", 0},
		{clientQuery{name: "www.moved.home.example."}, dnsmessage.RCodeSuccess, movedAlias + ", www.new.elsewhere.example. 60 A 192.0.2.200", "", 1},
		{clientQuery{name: "gone.home.example."}, dnsmessage.RCodeNameError, "gone.home.example. 30 CNAME gone.elsewhere.example.", publicSOA, 1},
		{clientQuery{name: "broken.home.example."}, dnsmessage.RCodeServerFailure, "broken.home.example. 30 CNAME broken.elsewhere.example.", "", 1},
		{clientQuery{name: "alias.home.example.", recordType: dnsmessage.TypeCNAME}, dnsmessage.RCodeSuccess, "alias.home.example. 30 CNAME Middle.home.example.", "", 0},
		{clientQuery{name: "unasked.home.example.", noRD: true}, dnsmessage.RCodeSuccess, "unasked.home.example. 30 CNAME unasked.elsewhere.example.", "", 0},
	} {
		before := len(upstream.queries())
		got := askNode(t, node, test.q)
		if got.RCode != test.code || strings.Join(show(got.Answers), ", ") != test.answer || strings.Join(show(got.Authorities), ", ") != test.authority {
			t.Errorf("%+v: %s, answer %q, authority %q", test.q, got.RCode, show(got.Answers), show(got.Authorities))
		}
		if !got.Authoritative || got.AuthenticData || !got.RecursionAvailable {
			t.Errorf("%+v: header %+v", test.q, got.Header)
		}
		if asked := len(upstream.queries()) - before; asked != test.queries {
			t.Errorf("%+v: the upstream was asked %d times, want %d", test.q, asked, test.queries)
		}
	}
}

// A resolver may take a name error to mean that nothing exists below the name (RFC 8020).
func TestPublicNameErrorDoesNotDenyLocalNamesBelowIt(t *testing.T) {
	t.Parallel()
	node, _ := startForwarding(t, answerPublicly)
	overlay := createZone(t, node, overlayZone("over.example"))
	createRecordSet(t, node, overlay.Id, recordSet("nas.gone.over.example", "A", 60, "192.0.2.1"))
	createRecordSet(t, node, overlay.Id, recordSet("alias.over.example", "CNAME", 60, "gone.over.example."))
	createRecordSet(t, node, overlay.Id, recordSet("nas.dangling.over.example", "A", 60, "192.0.2.1"))
	createZone(t, node, overlayZone("gone.apex.example"))
	createZone(t, node, client.ZoneSettings{Name: "tv.gone.above.example"})
	for name, want := range map[string]dnsmessage.RCode{
		"gone.over.example.":      dnsmessage.RCodeSuccess,
		"alias.over.example.":     dnsmessage.RCodeSuccess,
		"gone.apex.example.":      dnsmessage.RCodeSuccess,
		"gone.above.example.":     dnsmessage.RCodeSuccess,
		"gone.nothing.example.":   dnsmessage.RCodeNameError,
		"gone.x.over.example.":    dnsmessage.RCodeNameError,
		"gone.gone.over.example.": dnsmessage.RCodeNameError,
		// The error is about the name that the public CNAME leads to.
		"dangling.over.example.": dnsmessage.RCodeNameError,
	} {
		got := askNode(t, node, clientQuery{name: name, ad: true})
		if got.RCode != want || !slices.Equal(show(got.Authorities), []string{publicSOA}) {
			t.Errorf("%s answers %s, authority %q, want %s", name, got.RCode, show(got.Authorities), want)
		}
		if unchanged := want == dnsmessage.RCodeNameError; got.AuthenticData != unchanged {
			t.Errorf("%s: the AD flag is %v, want %v", name, got.AuthenticData, unchanged)
		}
	}
}
