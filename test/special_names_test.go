package test

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const typeDS = dnsmessage.Type(43)

// askAnyone allows an answer to be authoritative, which clientQuery.ask does not.
func askAnyone(t *testing.T, node *harness.Node, name string, recordType dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(exchange(t, "udp", node.DNSAddresses[0], clientQuery{name: name, recordType: recordType}.pack(t))); err != nil {
		t.Fatal(err)
	}
	return m
}

func emptyZoneSOA(name string) string {
	return name + " 10800 SOA " + name + " nobody.invalid. 1 3600 1200 604800 10800"
}

const (
	unspecifiedReverse = "0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa."
	loopbackReverse    = "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa."
)

func TestSpecialNamesAreAnsweredWithoutAnUpstream(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, answerWith(1))
	alone := harness.Start(t, harness.NewConfig(t))
	const noSuchName, success = dnsmessage.RCodeNameError, dnsmessage.RCodeSuccess
	const a, aaaa, ptr, ns, soa, txt = dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsmessage.TypePTR, dnsmessage.TypeNS, dnsmessage.TypeSOA, dnsmessage.TypeTXT
	for _, test := range []struct {
		name       string
		recordType dnsmessage.Type
		code       dnsmessage.RCode
		answers    []string
		soaOf      string
	}{
		{"5.1.168.192.in-addr.arpa.", ptr, noSuchName, nil, "168.192.in-addr.arpa."},
		{"168.192.in-addr.arpa.", ptr, success, nil, "168.192.in-addr.arpa."},
		{"168.192.in-addr.arpa.", typeDS, success, nil, "168.192.in-addr.arpa."},
		{"168.192.IN-ADDR.arpa.", ns, success, []string{"168.192.IN-ADDR.arpa. 10800 NS 168.192.in-addr.arpa."}, ""},
		{"168.192.in-addr.arpa.", soa, success, []string{emptyZoneSOA("168.192.in-addr.arpa.")}, ""},
		{"168.192.in-addr.arpa.", dnsmessage.TypeALL, success, []string{emptyZoneSOA("168.192.in-addr.arpa."), "168.192.in-addr.arpa. 10800 NS 168.192.in-addr.arpa."}, ""},
		{"1.0.0.10.in-addr.arpa.", ptr, noSuchName, nil, "10.in-addr.arpa."},
		{"1.0.20.172.in-addr.arpa.", ptr, noSuchName, nil, "20.172.in-addr.arpa."},
		{"100.100.100.100.in-addr.arpa.", ptr, noSuchName, nil, "100.100.in-addr.arpa."},
		{"1.0.0.127.in-addr.arpa.", ptr, noSuchName, nil, "127.in-addr.arpa."},
		{"9.2.0.192.in-addr.arpa.", ptr, noSuchName, nil, "2.0.192.in-addr.arpa."},
		{"1.0.0.d.f.ip6.arpa.", ptr, noSuchName, nil, "d.f.ip6.arpa."},
		{"1.0.8.e.f.ip6.arpa.", ptr, noSuchName, nil, "8.e.f.ip6.arpa."},
		{"1.8.b.d.0.1.0.0.2.ip6.arpa.", ptr, noSuchName, nil, "8.b.d.0.1.0.0.2.ip6.arpa."},
		{unspecifiedReverse, ptr, success, nil, unspecifiedReverse},
		{loopbackReverse, ptr, success, nil, loopbackReverse},
		{"home.arpa.", a, success, nil, "home.arpa."},
		{"nas.home.arpa.", a, noSuchName, nil, "home.arpa."},
		{"nas.home.arpa.", typeDS, noSuchName, nil, "home.arpa."},
		{"default.service.arpa.", soa, noSuchName, nil, "service.arpa."},
		{"_dns.resolver.arpa.", dnsmessage.Type(64), success, nil, "resolver.arpa."},
		{"localhost.", a, success, []string{"localhost. 10800 A 127.0.0.1"}, ""},
		{"app.LocalHost.", aaaa, success, []string{"app.LocalHost. 10800 AAAA ::1"}, ""},
		{"app.localhost.", txt, success, nil, "localhost."},
		{"localhost.", ns, success, nil, "localhost."},
		{"invalid.", a, noSuchName, nil, "invalid."},
		{"www.invalid.", a, noSuchName, nil, "invalid."},
		{"www.test.", a, noSuchName, nil, "test."},
		{"printer.local.", a, noSuchName, nil, "local."},
		{"1.9.3.3.3.3.eth-addr.arpa.", ptr, noSuchName, nil, "9.3.3.3.3.eth-addr.arpa."},
		{"site.onion.", a, noSuchName, nil, "onion."},
		{"nas.internal.", a, noSuchName, nil, "internal."},
	} {
		var authority []string
		if test.soaOf != "" {
			authority = []string{emptyZoneSOA(test.soaOf)}
		}
		for where, n := range map[string]*harness.Node{"with an upstream": node, "without one": alone} {
			got := askAnyone(t, n, test.name, test.recordType)
			if got.RCode != test.code || !got.Authoritative || !slices.Equal(show(got.Answers), test.answers) || !slices.Equal(show(got.Authorities), authority) {
				t.Errorf("%s, %s %s answers %s, authoritative %v, %q, %q, want %s, %q, %q", where, test.name, test.recordType,
					got.RCode, got.Authoritative, show(got.Answers), show(got.Authorities), test.code, test.answers, authority)
			}
		}
	}
	upstream.requireQueries(t, "special names", 0)
}

func TestNamesAboveAndBesideSpecialOnesAreForwarded(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, answerWith(1))
	names := []string{
		"arpa.", "in-addr.arpa.", "192.in-addr.arpa.", "1.169.192.in-addr.arpa.", "172.in-addr.arpa.", "1.15.172.in-addr.arpa.", "1.32.172.in-addr.arpa.",
		"1.63.100.in-addr.arpa.", "1.128.100.in-addr.arpa.", "110.in-addr.arpa.", "1.c.f.ip6.arpa.", "f.ip6.arpa.", "1.c.e.f.ip6.arpa.",
		"2" + loopbackReverse[1:], unspecifiedReverse[2:],
		"notlocalhost.", "localhost.example.", "internal.example.", "myhome.arpa.",
		"www.example.com.", "www.alt.", "ipv4only.arpa.", "170.0.0.192.in-addr.arpa.",
	}
	for _, name := range names {
		requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A 192.0.2.1")
	}
	upstream.requireQueries(t, "names that are not special", len(names))
}

func TestOnlyTheDSRecordOfHomeArpaIsForwarded(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Negative(dnsmessage.RCodeSuccess, soaRecord("arpa.", 60, 60))
	})
	want := show([]dnsmessage.Resource{soaRecord("arpa.", 60, 60)})
	for _, name := range []string{"home.arpa.", "service.arpa."} {
		got := clientQuery{name: name, recordType: typeDS, do: true}.ask(t, node)
		if got.RCode != dnsmessage.RCodeSuccess || !slices.Equal(show(got.Authorities), want) {
			t.Errorf("DS of %s answered %s, %q", name, got.RCode, show(got.Authorities))
		}
	}
	upstream.requireQueries(t, "two DS questions", 2)
}

func TestZonesAndForwardingRulesWinOverSpecialNames(t *testing.T) {
	t.Parallel()
	node, general := startForwarding(t, answerWith(1))
	router := startUpstream(t, answerWith(2))
	forRouter := createUpstreamForRules(t, node, "router", router)
	for _, domain := range []string{"168.192.in-addr.arpa", "lan.internal", "dev.localhost", "service.arpa", "ip6.arpa"} {
		createRule(t, node, domain, forRouter)
	}
	zone := createZone(t, node, client.ZoneSettings{Name: "home.arpa"})
	createRecordSet(t, node, zone.Id, recordSet("nas.home.arpa", "A", 60, "192.0.2.9"))
	createRecordSet(t, node, zone.Id, recordSet("me.home.arpa", "CNAME", 60, "app.localhost."))
	createZone(t, node, client.ZoneSettings{Name: "lab.test"})
	overlay := true
	reverse := createZone(t, node, client.ZoneSettings{Name: "10.in-addr.arpa", Overlay: &overlay})
	createRecordSet(t, node, reverse.Id, recordSet("9.0.0.10.in-addr.arpa", "PTR", 60, "nas.home.arpa."))

	for _, name := range []string{"5.1.168.192.in-addr.arpa.", "168.192.in-addr.arpa.", "nas.lan.internal.", "x.dev.localhost.", "1.0.0.d.f.ip6.arpa."} {
		requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A 192.0.2.2")
	}
	// The fake answers with an A record, which is no answer to this question.
	requireAnswer(t, clientQuery{name: "service.arpa.", recordType: typeDS}.ask(t, node))
	router.requireQueries(t, "names of its rules", 6)
	ds := askAnyone(t, node, "home.arpa.", typeDS)
	if ds.RCode != dnsmessage.RCodeSuccess || !ds.Authoritative || len(ds.Answers) != 0 || len(ds.Authorities) != 1 {
		t.Errorf("DS of home.arpa. answers %s, authoritative %v, %q, %q, want no data", ds.RCode, ds.Authoritative, show(ds.Answers), show(ds.Authorities))
	}
	requireAnswer(t, askAnyone(t, node, "nas.home.arpa.", dnsmessage.TypeA), "nas.home.arpa. 60 A 192.0.2.9")
	requireAnswer(t, askAnyone(t, node, "me.home.arpa.", dnsmessage.TypeA), "me.home.arpa. 60 CNAME app.localhost.", "app.localhost. 10800 A 127.0.0.1")

	requireAnswer(t, askAnyone(t, node, "9.0.0.10.in-addr.arpa.", dnsmessage.TypePTR), "9.0.0.10.in-addr.arpa. 60 PTR nas.home.arpa.")

	// "Does not exist" would deny the names below too (RFC 8020).
	for name, code := range map[string]dnsmessage.RCode{
		"internal.": dnsmessage.RCodeSuccess, "test.": dnsmessage.RCodeSuccess,
		"other.internal.": dnsmessage.RCodeNameError, "other.test.": dnsmessage.RCodeNameError, "1.0.0.10.in-addr.arpa.": dnsmessage.RCodeNameError,
	} {
		got := askAnyone(t, node, name, dnsmessage.TypeA)
		if got.RCode != code || len(got.Answers) != 0 || len(got.Authorities) != 1 || !strings.Contains(show(got.Authorities)[0], " SOA ") {
			t.Errorf("%s answers %s, %q, %q, want %s", name, got.RCode, show(got.Answers), show(got.Authorities), code)
		}
	}
	general.requireQueries(t, "special names", 0)
}

// The node answers a special name without holding a zone, so there is nothing to
// transfer until someone creates one.
func TestSpecialNameIsTransferredOnlyFromAZone(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	const name = "10.in-addr.arpa"
	_, key := createUpdateKey(t, node, client.NewUpdateKey{Name: "reverse", Zones: []string{name}, ZoneTransfers: new(true)})
	request, mac := key.sign(transferRequest(name, dnsmessage.TypeAXFR))
	if got := key.exchange(t, node, "tcp", request, mac); got != (updateAnswer{code: codeNotAuth, signed: true}) {
		t.Errorf("a transfer without a zone answered %+v", got)
	}

	zone := createZone(t, node, client.ZoneSettings{Name: name})
	createRecordSet(t, node, zone.Id, recordSet("9.0.0.10.in-addr.arpa", "PTR", 60, "nas.home.arpa."))
	requireRecords(t, "the zone", key.transfer(t, node, transferRequest(name, dnsmessage.TypeAXFR)), "9.0.0.10.in-addr.arpa. 60 PTR nas.home.arpa.")
}
