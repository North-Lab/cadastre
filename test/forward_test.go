package test

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const (
	typeDNAME = dnsmessage.Type(39)
	typeRRSIG = dnsmessage.Type(46)
	typeNSEC  = dnsmessage.Type(47)
	typeNSEC3 = dnsmessage.Type(50)
)

// clientQuery is a question with the flags that matter when it is forwarded.
type clientQuery struct {
	name       string
	recordType dnsmessage.Type
	noRD       bool
	do, ad, cd bool
}

func (q clientQuery) pack(t *testing.T) []byte {
	t.Helper()
	if q.recordType == 0 {
		q.recordType = dnsmessage.TypeA
	}
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 4242, RecursionDesired: !q.noRD, AuthenticData: q.ad, CheckingDisabled: q.cd},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(q.name), Type: q.recordType, Class: dnsmessage.ClassINET}},
	}
	if q.do {
		var header dnsmessage.ResourceHeader
		header.Name = dnsmessage.MustNewName(".")
		if err := header.SetEDNS0(4096, dnsmessage.RCodeSuccess, true); err != nil {
			t.Fatal(err)
		}
		m.Additionals = []dnsmessage.Resource{{Header: header, Body: &dnsmessage.OPTResource{}}}
	}
	packet, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return packet
}

func (q clientQuery) ask(t *testing.T, node *harness.Node) dnsmessage.Message {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(exchange(t, "udp", node.DNSAddresses[0], q.pack(t))); err != nil {
		t.Fatal(err)
	}
	if !m.Response || m.ID != 4242 || m.RecursionDesired == q.noRD || m.CheckingDisabled != q.cd || m.Authoritative {
		t.Errorf("%+v: header %+v", q, m.Header)
	}
	return m
}

func requireAnswer(t *testing.T, got dnsmessage.Message, want ...string) {
	t.Helper()
	if got.RCode != dnsmessage.RCodeSuccess || !got.RecursionAvailable || !slices.Equal(show(got.Answers), want) {
		t.Errorf("answered %s, recursion available %v, %q, want %q", got.RCode, got.RecursionAvailable, show(got.Answers), want)
	}
}

func TestOtherNamesAreAskedUpstreamOnceAndLocalZonesNever(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Reply(addressRecord(q.Name(), 3600, 1))
	})
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, node, zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.9"))

	requireAnswer(t, clientQuery{name: "www.example."}.ask(t, node), "www.example. 3600 A 192.0.2.1")
	got := clientQuery{name: "WWW.Example."}.ask(t, node)
	if len(got.Answers) != 1 || got.Answers[0].Header.TTL > 3600 {
		t.Errorf("another spelling answers %+v", got)
	}
	upstream.requireQueries(t, "one name in two spellings", 1)

	var local dnsmessage.Message
	for name, code := range map[string]dnsmessage.RCode{"www.home.example.": dnsmessage.RCodeSuccess, "absent.home.example.": dnsmessage.RCodeNameError} {
		if err := local.Unpack(exchange(t, "udp", node.DNSAddresses[0], clientQuery{name: name}.pack(t))); err != nil {
			t.Fatal(err)
		}
		if local.RCode != code || !local.Authoritative || !local.RecursionAvailable {
			t.Errorf("%s answers %+v", name, local.Header)
		}
	}
	upstream.requireQueries(t, "names in a local zone", 1)
}

func TestCachedAnswerCountsDownAndIsThenAskedAgain(t *testing.T) {
	t.Parallel()
	const ttl = 2
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Reply(cname("www.example.", 300, "real.example."), addressRecord("real.example.", ttl, 1))
	})
	start := time.Now()
	seen := map[uint32]bool{}
	for len(upstream.queries()) < 2 {
		got := clientQuery{name: "www.example."}.ask(t, node)
		if len(got.Answers) != 2 {
			t.Fatalf("answered %+v", got)
		}
		if passed := 300 - got.Answers[0].Header.TTL; passed != ttl-got.Answers[1].Header.TTL {
			t.Fatalf("the TTLs do not count down together: %q", show(got.Answers))
		}
		seen[got.Answers[1].Header.TTL] = true
		if time.Since(start) > 30*time.Second {
			t.Fatal("the answer never expired")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if passed := time.Since(start); passed < ttl*time.Second {
		t.Errorf("the upstream was asked again after %s", passed)
	}
	if !seen[1] || seen[0] {
		t.Errorf("the TTLs seen are %v", seen)
	}
}

func TestNegativeAnswersAreCachedForTheTimeTheirSOASays(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		switch q.Name() {
		case "gone.example.":
			return q.Negative(dnsmessage.RCodeNameError, soaRecord("example.", 3600, 60))
		case "empty.example.":
			return q.Negative(dnsmessage.RCodeSuccess, soaRecord("example.", 50, 600))
		case "long.example.":
			return q.Negative(dnsmessage.RCodeNameError, soaRecord("example.", 1e6, 1e6))
		case "alias.example.":
			m := q.Negative(dnsmessage.RCodeNameError, soaRecord("example.", 3600, 60))
			m.Answers = []dnsmessage.Resource{cname("alias.example.", 30, "gone.example.")}
			return m
		case "elsewhere.example.":
			return q.Negative(dnsmessage.RCodeNameError, soaRecord("other.", 3600, 60))
		default:
			return q.Negative(dnsmessage.RCodeNameError)
		}
	})
	for _, test := range []struct {
		name string
		code dnsmessage.RCode
		soa  uint32
		// sameType and otherType are how often the upstream is asked in all,
		// after two questions of one type and one more of another.
		sameType, otherType int
	}{
		{"gone.example.", dnsmessage.RCodeNameError, 60, 1, 1},
		{"empty.example.", dnsmessage.RCodeSuccess, 50, 1, 2},
		{"long.example.", dnsmessage.RCodeNameError, 3 * 60 * 60, 1, 1},
		{"alias.example.", dnsmessage.RCodeNameError, 60, 1, 2},
		{"elsewhere.example.", dnsmessage.RCodeNameError, 0, 2, 3},
		{"nosoa.example.", dnsmessage.RCodeNameError, 0, 2, 3},
	} {
		before := len(upstream.queries())
		for i, recordType := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeA, dnsmessage.TypeAAAA} {
			got := clientQuery{name: test.name, recordType: recordType}.ask(t, node)
			if got.RCode != test.code || (len(got.Authorities) == 1) != (test.soa > 0) {
				t.Errorf("%s: %+v", test.name, got)
			} else if test.soa > 0 && (got.Authorities[0].Header.TTL > test.soa || got.Authorities[0].Header.TTL < test.soa-20) {
				t.Errorf("%s: the SOA's TTL is %d, want about %d", test.name, got.Authorities[0].Header.TTL, test.soa)
			}
			want := []int{1, test.sameType, test.otherType}[i]
			if asked := len(upstream.queries()) - before; asked != want {
				t.Errorf("%s: after question %d the upstream was asked %d times, want %d", test.name, i+1, asked, want)
			}
		}
	}
}

func TestUnrelatedRecordsAreLeftOutAndNeverCached(t *testing.T) {
	t.Parallel()
	planted := addressRecord("bank.example.", 3600, 66)
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		switch q.Name() {
		case "www.example.":
			m := q.Reply(planted, cname("www.example.", 60, "real.example."), addressRecord("real.example.", 60, 1),
				resource("real.example.", 60, &dnsmessage.TXTResource{TXT: []string{"x"}}))
			m.Authorities = []dnsmessage.Resource{resource("example.", 60, &dnsmessage.NSResource{NS: dnsmessage.MustNewName("bank.example.")}), soaRecord("example.", 60, 60)}
			m.Additionals = []dnsmessage.Resource{planted}
			return m
		case "gone.example.":
			m := q.Negative(dnsmessage.RCodeNameError, soaRecord("bank.example.", 60, 60), soaRecord("example.", 60, 60), planted)
			m.Answers = []dnsmessage.Resource{planted}
			return m
		default:
			return q.Reply(addressRecord(q.Name(), 60, 2))
		}
	})
	first := clientQuery{name: "www.example."}.ask(t, node)
	requireAnswer(t, first, "www.example. 60 CNAME real.example.", "real.example. 60 A 192.0.2.1")
	if len(first.Authorities)+len(first.Additionals) != 0 {
		t.Errorf("unrelated records are passed on: %+v", first)
	}
	gone := clientQuery{name: "gone.example."}.ask(t, node)
	if gone.RCode != dnsmessage.RCodeNameError || len(gone.Answers) != 0 || len(gone.Authorities) != 1 || gone.Authorities[0].Header.Name.String() != "example." {
		t.Errorf("a name that does not exist answers %+v", gone)
	}
	requireAnswer(t, clientQuery{name: "bank.example."}.ask(t, node), "bank.example. 60 A 192.0.2.2")
	requireAnswer(t, clientQuery{name: "real.example."}.ask(t, node), "real.example. 60 A 192.0.2.2")
	upstream.requireQueries(t, "four names", 4)
}

func TestCNAMELoopFromAnUpstreamIsAnsweredPromptly(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.Name() == "self.example." {
			return q.Reply(cname("self.example.", 60, "self.example."))
		}
		return q.Reply(cname("www.example.", 60, "a.example."), cname("a.example.", 60, "www.example."))
	})
	start := time.Now()
	requireAnswer(t, clientQuery{name: "www.example."}.ask(t, node), "www.example. 60 CNAME a.example.")
	requireAnswer(t, clientQuery{name: "self.example."}.ask(t, node))
	if passed := time.Since(start); passed > 5*time.Second {
		t.Errorf("the answers took %s", passed)
	}
	upstream.requireQueries(t, "two loops", 2)
}

func TestTruncatedUpstreamAnswerIsAskedAgainOverTCP(t *testing.T) {
	t.Parallel()
	const records = 200
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.Network == "udp" {
			m := q.Reply(addressRecord(q.Name(), 60, 0))
			m.Truncated = true
			return m
		}
		var all []dnsmessage.Resource
		for i := range records {
			all = append(all, addressRecord(q.Name(), 60, byte(i)))
		}
		return q.Reply(all...)
	})
	var got dnsmessage.Message
	if err := got.Unpack(exchange(t, "tcp", node.DNSAddresses[0], clientQuery{name: "big.example."}.pack(t))); err != nil {
		t.Fatal(err)
	}
	if got.RCode != dnsmessage.RCodeSuccess || got.Truncated || len(got.Answers) != records {
		t.Errorf("answered %+v with %d records", got.Header, len(got.Answers))
	}
	if asked := upstream.queries(); len(asked) != 2 || asked[0].Network != "udp" || asked[1].Network != "tcp" {
		t.Errorf("the upstream was asked %+v", asked)
	}
	if small := (clientQuery{name: "big.example."}).ask(t, node); !small.Truncated || len(small.Answers) != 0 {
		t.Errorf("over UDP without EDNS: %+v", small)
	}
}

func signature(covered dnsmessage.Type, signer string) string {
	return "\x00" + string(rune(covered)) + "\x0d\x02\x00\x00\x0e\x10\x68\x00\x00\x00\x67\x00\x00\x00\x12\x34" +
		labels(strings.Split(strings.TrimSuffix(signer, "."), ".")...) + strings.Repeat("s", 64)
}

func TestDNSSECPassesThroughToClientsThatAskForIt(t *testing.T) {
	t.Parallel()
	nsec := labels("z", "example") + "\x00\x01\x40"
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		var m *dnsmessage.Message
		if q.Name() == "gone.example." {
			m = q.Negative(dnsmessage.RCodeNameError, soaRecord("example.", 60, 60))
			if q.WantsDNSSEC() {
				m.Authorities = append(m.Authorities,
					rawRecord("example.", typeRRSIG, 60, signature(dnsmessage.TypeSOA, "example.")),
					rawRecord("f.example.", typeNSEC, 60, nsec),
					rawRecord("f.example.", typeRRSIG, 60, signature(typeNSEC, "example.")),
					rawRecord("f.other.", typeNSEC, 60, nsec),
					rawRecord("f.other.", typeRRSIG, 60, signature(typeNSEC, "other.")))
			}
		} else {
			// Some servers send signatures to everyone.
			m = q.Reply(addressRecord(q.Name(), 60, 1), rawRecord(q.Name(), typeRRSIG, 60, signature(dnsmessage.TypeA, "example.")))
		}
		m.AuthenticData = !q.CheckingDisabled
		return m
	})
	types := func(records []dnsmessage.Resource) []dnsmessage.Type {
		var types []dnsmessage.Type
		for _, r := range records {
			types = append(types, r.Header.Type)
		}
		return types
	}
	signed := []dnsmessage.Type{dnsmessage.TypeA, typeRRSIG}
	unsigned := signed[:1]
	for _, test := range []struct {
		q       clientQuery
		answers []dnsmessage.Type
		ad      bool
		queries int
	}{
		{clientQuery{name: "www.example."}, unsigned, false, 1},
		{clientQuery{name: "www.example.", ad: true}, unsigned, true, 1},
		{clientQuery{name: "www.example.", do: true}, signed, true, 2},
		{clientQuery{name: "www.example.", do: true, cd: true}, signed, false, 3},
		{clientQuery{name: "www.example.", cd: true}, unsigned, false, 4},
		{clientQuery{name: "www.example.", recordType: typeRRSIG}, []dnsmessage.Type{typeRRSIG}, false, 5},
	} {
		before := len(upstream.queries())
		for _, from := range []string{"upstream", "cache"} {
			got := test.q.ask(t, node)
			if !slices.Equal(types(got.Answers), test.answers) || got.AuthenticData != test.ad {
				t.Errorf("%+v from the %s: AD %v, %v", test.q, from, got.AuthenticData, types(got.Answers))
			}
			if hasDO := len(got.Additionals) == 1 && got.Additionals[0].Header.DNSSECAllowed(); hasDO != test.q.do {
				t.Errorf("%+v from the %s: additional records %+v", test.q, from, got.Additionals)
			}
		}
		asked := upstream.queries()
		if len(asked) != test.queries {
			t.Errorf("%+v: the upstream was asked %d times, want %d", test.q, len(asked), test.queries)
		}
		if len(asked) > before {
			if q := asked[len(asked)-1]; q.WantsDNSSEC() != test.q.do || q.CheckingDisabled != test.q.cd || !q.RecursionDesired {
				t.Errorf("%+v: the upstream was asked %+v", test.q, q)
			}
		}
	}
	for _, from := range []string{"upstream", "cache"} {
		got := clientQuery{name: "gone.example.", do: true}.ask(t, node)
		want := []dnsmessage.Type{dnsmessage.TypeSOA, typeRRSIG, typeNSEC, typeRRSIG}
		if got.RCode != dnsmessage.RCodeNameError || !got.AuthenticData || !slices.Equal(types(got.Authorities), want) {
			t.Errorf("a signed name error from the %s: %+v", from, got)
		}
	}
}

func TestSignedProofsAndChainsPassThrough(t *testing.T) {
	t.Parallel()
	signed := func(owner string, covered dnsmessage.Type) dnsmessage.Resource {
		return rawRecord(owner, typeRRSIG, 60, signature(covered, "example."))
	}
	const hash = "0p9mhaveqvm6t7vbl5lop2u3t2rp3tom.example."
	nsec3 := rawRecord(hash, typeNSEC3, 60, "\x01\x00\x00\x00\x00\x14"+strings.Repeat("h", 20)+"\x00\x01\x40")
	nsec := rawRecord("f.example.", typeNSEC, 60, labels("z", "example")+"\x00\x01\x40")
	soa := soaRecord("example.", 60, 60)
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		var m *dnsmessage.Message
		switch q.Name() {
		case "gone.example.":
			m = q.Negative(dnsmessage.RCodeNameError, soa, signed("example.", dnsmessage.TypeSOA), nsec3, signed(hash, typeNSEC3))
		case "empty.example.":
			m = q.Negative(dnsmessage.RCodeSuccess, soa, signed("example.", dnsmessage.TypeSOA), nsec3, signed(hash, typeNSEC3))
		case "wild.example.":
			m = q.Reply(addressRecord("wild.example.", 60, 1), signed("wild.example.", dnsmessage.TypeA))
			m.Authorities = []dnsmessage.Resource{nsec, signed("f.example.", typeNSEC)}
		default:
			m = q.Reply(cname("alias.example.", 60, "real.example."), signed("alias.example.", dnsmessage.TypeCNAME),
				addressRecord("real.example.", 60, 1), signed("real.example.", dnsmessage.TypeA))
		}
		m.AuthenticData = true
		return m
	})
	summary := func(records []dnsmessage.Resource) string {
		var all []string
		for _, r := range records {
			all = append(all, fmt.Sprintf("%s %d", r.Header.Name, r.Header.Type))
		}
		return strings.Join(all, ", ")
	}
	const denial = "example. 6, example. 46, " + hash + " 50, " + hash + " 46"
	for i, test := range []struct {
		name               string
		code               dnsmessage.RCode
		answers, authority string
	}{
		{"gone.example.", dnsmessage.RCodeNameError, "", denial},
		{"empty.example.", dnsmessage.RCodeSuccess, "", denial},
		{"wild.example.", dnsmessage.RCodeSuccess, "wild.example. 1, wild.example. 46", "f.example. 47, f.example. 46"},
		{"alias.example.", dnsmessage.RCodeSuccess, "alias.example. 5, alias.example. 46, real.example. 1, real.example. 46", ""},
	} {
		for _, from := range []string{"upstream", "cache"} {
			got := clientQuery{name: test.name, do: true}.ask(t, node)
			if got.RCode != test.code || !got.AuthenticData || summary(got.Answers) != test.answers || summary(got.Authorities) != test.authority {
				t.Errorf("%s from the %s: %s, AD %v, answers %s, authority %s", test.name, from, got.RCode, got.AuthenticData, summary(got.Answers), summary(got.Authorities))
			}
		}
		upstream.requireQueries(t, test.name, i+1)
	}
}

func TestDNAMEIsPassedOnWithTheCNAMEItMakes(t *testing.T) {
	t.Parallel()
	node, _ := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Reply(rawRecord("old.example.", typeDNAME, 60, labels("new", "example")), rawRecord("bank.example.", typeDNAME, 60, labels("new", "example")),
			cname("www.old.example.", 60, "www.new.example."), addressRecord("www.new.example.", 60, 1))
	})
	got := clientQuery{name: "www.old.example."}.ask(t, node)
	if len(got.Answers) != 3 || got.Answers[0].Header.Name.String() != "old.example." {
		t.Errorf("answered %+v", got.Answers)
	}
}

func TestNextUpstreamIsAskedWhenOneDoesNotAnswerTheQuestion(t *testing.T) {
	t.Parallel()
	bad := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		switch q.Name() {
		case "silent.example.":
			return nil
		case "referral.example.":
			return q.Negative(dnsmessage.RCodeSuccess, resource("example.", 60, &dnsmessage.NSResource{NS: dnsmessage.MustNewName("ns.example.")}))
		default:
			return q.Negative(dnsmessage.RCodeServerFailure)
		}
	})
	good := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Reply(addressRecord(q.Name(), 60, 1)) })
	node := harness.Start(t, harness.NewConfig(t))
	createUpstream(t, node, "2-good", good.address)
	first := createUpstream(t, node, "1-bad", bad.address)
	// The silent name is last, because it takes the upstream out of use until a check.
	for _, name := range []string{"referral.example.", "failing.example.", "silent.example."} {
		requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A 192.0.2.1")
	}
	bad.requireQueries(t, "three names", 3)

	if _, err := node.AdminClient().DeleteUpstreamWithResponse(t.Context(), first.Id); err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, clientQuery{name: "after.example."}.ask(t, node), "after.example. 60 A 192.0.2.1")
	bad.requireQueries(t, "after it was deleted", 3)
}

func TestClientIsToldInTimeWhenNoUpstreamAnswers(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, func(harness.UpstreamQuery) *dnsmessage.Message { return nil })
	start := time.Now()
	if got := (clientQuery{name: "www.example."}).ask(t, node); got.RCode != dnsmessage.RCodeServerFailure || !got.RecursionAvailable {
		t.Errorf("answered %+v", got)
	}
	if passed := time.Since(start); passed > 5*time.Second {
		t.Errorf("the answer took %s", passed)
	}
	upstream.requireQueries(t, "a lost answer", 2)
	node.Stop()
}

func TestQuestionWithoutRecursionIsAnsweredOnlyFromTheCache(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Reply(addressRecord(q.Name(), 3600, 1)) })
	if got := (clientQuery{name: "www.example.", noRD: true}).ask(t, node); got.RCode != dnsmessage.RCodeRefused {
		t.Errorf("a name that is not cached answers %+v", got)
	}
	upstream.requireQueries(t, "a question without recursion", 0)
	clientQuery{name: "www.example."}.ask(t, node)
	if got := (clientQuery{name: "www.example.", noRD: true}).ask(t, node); len(got.Answers) != 1 {
		t.Errorf("a cached name answers %+v", got)
	}
}

func TestClientsOutsideTheAllowedRangesAreRefused(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Reply(addressRecord(q.Name(), 3600, 1)) })
	api := node.AdminClient()
	createZone(t, node, client.ZoneSettings{Name: "home.example"})
	codes := func() []dnsmessage.RCode {
		var codes []dnsmessage.RCode
		for _, network := range []string{"udp", "tcp"} {
			for _, name := range []string{"home.example.", "www.example."} {
				var m dnsmessage.Message
				if err := m.Unpack(exchange(t, network, node.DNSAddresses[0], clientQuery{name: name, recordType: dnsmessage.TypeSOA}.pack(t))); err != nil {
					t.Fatal(err)
				}
				codes = append(codes, m.RCode)
			}
		}
		return codes
	}
	allowed := slices.Repeat([]dnsmessage.RCode{dnsmessage.RCodeSuccess}, 4)
	refused := slices.Repeat([]dnsmessage.RCode{dnsmessage.RCodeRefused}, 4)
	if got := codes(); !slices.Equal(got, allowed) {
		t.Errorf("by default the answers are %v", got)
	}

	response, err := api.ReplaceClientAccessWithResponse(t.Context(), client.ClientAccessSettings{AllowedRanges: []string{"127.0.0.2/32", "2001:db8::/32"}})
	if err != nil || response.JSON200 == nil {
		t.Fatalf("answered %s, %v", response.Body, err)
	}
	asked := len(upstream.queries())
	if got := codes(); !slices.Equal(got, refused) {
		t.Errorf("outside the ranges the answers are %v", got)
	}
	upstream.requireQueries(t, "after refused questions", asked)
	node.Restart()
	if got := codes(); !slices.Equal(got, refused) {
		t.Errorf("after a restart the answers are %v", got)
	}

	api = node.AdminClient()
	invalid, err := api.ReplaceClientAccessWithResponse(t.Context(), client.ClientAccessSettings{AllowedRanges: []string{"127.0.0.1/8"}})
	if err != nil || invalid.StatusCode() != http.StatusUnprocessableEntity || !strings.Contains(string(invalid.Body), "127.0.0.0/8") || !strings.Contains(string(invalid.Body), "body.allowed_ranges[0]") {
		t.Errorf("a range with a typo answered %s, %v", invalid.Body, err)
	}
	if reset, err := api.ResetClientAccessWithResponse(t.Context()); err != nil || reset.StatusCode() != http.StatusNoContent {
		t.Fatalf("a reset answered %s, %v", reset.Status(), err)
	}
	if got := codes(); !slices.Equal(got, allowed) {
		t.Errorf("after a reset the answers are %v", got)
	}
}

func TestWorkingUpstreamIsReachedPastSeveralSilentOnes(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	for i := range 4 {
		silent := startUpstream(t, func(harness.UpstreamQuery) *dnsmessage.Message { return nil })
		createUpstream(t, node, fmt.Sprintf("%d-silent", i), silent.address)
	}
	good := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Reply(addressRecord(q.Name(), 60, 1)) })
	createUpstream(t, node, "good", good.address)
	start := time.Now()
	requireAnswer(t, clientQuery{name: "www.example."}.ask(t, node), "www.example. 60 A 192.0.2.1")
	if passed := time.Since(start); passed > 5*time.Second {
		t.Errorf("the answer took %s", passed)
	}
}

func TestFailureIsNotAskedAgainAtOnce(t *testing.T) {
	t.Parallel()
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Negative(dnsmessage.RCodeServerFailure) })
	start := time.Now()
	for range 5 {
		if got := (clientQuery{name: "www.example."}).ask(t, node); got.RCode != dnsmessage.RCodeServerFailure {
			t.Errorf("answered %+v", got)
		}
	}
	if asked := len(upstream.queries()); asked > 1+int(time.Since(start)/time.Second) {
		t.Errorf("the upstream was asked %d times", asked)
	}
	for len(upstream.queries()) < 2 {
		if time.Since(start) > 30*time.Second {
			t.Fatal("the upstream is never asked again")
		}
		clientQuery{name: "www.example."}.ask(t, node)
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDNAMEOfTheNameItselfAnswersANY(t *testing.T) {
	t.Parallel()
	node, _ := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Reply(rawRecord("old.example.", typeDNAME, 60, labels("new", "example")))
	})
	for range 2 {
		if got := (clientQuery{name: "old.example.", recordType: dnsmessage.TypeALL}).ask(t, node); len(got.Answers) != 1 {
			t.Errorf("answered %+v", got)
		}
	}
}

func TestUpstreamAnswerLargerThanItMayBeIsAskedAgainOverTCP(t *testing.T) {
	t.Parallel()
	const records = 400
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		var all []dnsmessage.Resource
		for i := range records {
			all = append(all, addressRecord(q.Name(), 60, byte(i)))
		}
		return q.Reply(all...)
	})
	var got dnsmessage.Message
	if err := got.Unpack(exchange(t, "tcp", node.DNSAddresses[0], clientQuery{name: "big.example."}.pack(t))); err != nil {
		t.Fatal(err)
	}
	if len(got.Answers) != records {
		t.Errorf("answered %s with %d records", got.RCode, len(got.Answers))
	}
	upstream.requireQueries(t, "an answer that is cut off", 2)
}

func TestClientThatStopsSendingOverTCPStillGetsItsAnswers(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	node, _ := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		<-release
		return q.Reply(addressRecord(q.Name(), 60, 1))
	})
	connection, err := net.Dial("tcp", node.DNSAddresses[0])
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(30 * time.Second))
	const questions = 3
	for i := range questions {
		packet := clientQuery{name: fmt.Sprintf("host%d.example.", i)}.pack(t)
		if _, err := connection.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)); err != nil {
			t.Fatal(err)
		}
	}
	if err := connection.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	// Gives the node time to notice the end. The test passes without it, but
	// would then not always catch a node that hangs up.
	time.Sleep(200 * time.Millisecond)
	close(release)
	replies, err := io.ReadAll(connection)
	if err != nil {
		t.Fatal(err)
	}
	for i := range questions {
		if len(replies) < 2 || len(replies) < 2+int(binary.BigEndian.Uint16(replies)) {
			t.Fatalf("only %d answers came back", i)
		}
		replies = replies[2+int(binary.BigEndian.Uint16(replies)):]
	}
}

// The DNS library has no name for these types, or a wrong number for the name.
func TestTypesWithoutANamePassThroughUnchanged(t *testing.T) {
	t.Parallel()
	data := map[dnsmessage.Type]string{
		42:    "\x00\x01\x18\x03\xc0\x00\x02" + "\x00\x02\x20\x84\x20\x01\x0d\xb8",
		45:    "\x0a\x03\x02" + labels("gw", "Example") + "\x01\x02\x03",
		54:    "\x00\x01\x00\x04\xc0\x00\x02\x01",
		260:   "\x0a\x83" + labels("relay", "Example"),
		61440: "\x00\x03\x00\x0c" + labels("ns", "example"),
		64999: "\x00any.bytes\xff\xc0\x0c",
		65280: "",
	}
	node, upstream := startForwarding(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		recordType := q.Questions[0].Type
		return q.Reply(rawRecord(q.Name(), recordType, 300, data[recordType]))
	})
	for recordType, want := range data {
		before := len(upstream.queries())
		for _, from := range []string{"upstream", "cache"} {
			got := clientQuery{name: "www.example.", recordType: recordType}.ask(t, node)
			if got.RCode != dnsmessage.RCodeSuccess || len(got.Answers) != 1 {
				t.Errorf("type %d from the %s: %s with %d answers", recordType, from, got.RCode, len(got.Answers))
				continue
			}
			body, ok := got.Answers[0].Body.(*dnsmessage.UnknownResource)
			if !ok || body.Type != recordType || string(body.Data) != want {
				t.Errorf("type %d from the %s: %#v, want %q", recordType, from, got.Answers[0].Body, want)
			}
		}
		if asked := upstream.queries()[before:]; len(asked) != 1 || asked[0].Questions[0].Type != recordType {
			t.Errorf("type %d: the upstream was asked %+v", recordType, asked)
		}
	}
}
