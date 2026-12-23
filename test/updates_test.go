package test

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func keyOwner(name string) *client.Owner { return &client.Owner{Kind: "update-key", Name: name} }

// startWithKey starts a node with the zone home.example and a key for it.
func startWithKey(t *testing.T) (*harness.Node, client.Zone, signer) {
	t.Helper()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	_, key := createUpdateKey(t, node, client.NewUpdateKey{Name: "external-dns", Zones: []string{"home.example"}})
	return node, zone, key
}

// recordSetLine is "NAME TTL TYPE VALUE,VALUE".
func recordSetLine(set client.RecordSet) string {
	return fmt.Sprintf("%s %d %s %s", set.Name, set.Ttl, set.Type, strings.Join(set.Values, ","))
}

// zoneContent describes each record set in one line.
func zoneContent(t *testing.T, node *harness.Node, zoneID string) []string {
	t.Helper()
	content := []string{}
	for _, set := range listRecordSets(t, node, zoneID) {
		content = append(content, recordSetLine(set))
	}
	slices.Sort(content)
	return content
}

func requireContent(t *testing.T, what string, node *harness.Node, zoneID string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := zoneContent(t, node, zoneID); !slices.Equal(got, want) {
		t.Errorf("%s: the zone has %q, want %q", what, got, want)
	}
}

func TestSignedUpdateChangesTheZoneAndItsKeyOwnsTheRecordSet(t *testing.T) {
	t.Parallel()
	for _, network := range []string{"udp", "tcp"} {
		for _, algorithm := range []string{"hmac-sha256", "hmac-sha384", "hmac-sha512"} {
			t.Run(network+" "+algorithm, func(t *testing.T) {
				t.Parallel()
				node := harness.Start(t, harness.NewConfig(t))
				zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
				_, key := createUpdateKey(t, node, client.NewUpdateKey{
					Name: "External.DNS", Algorithm: new(client.NewUpdateKeyAlgorithm(algorithm)), Zones: []string{"home.example"},
				})
				before := serial(t, node, zone.Id)
				key.name = "external.dns."
				got := key.send(t, node, network, updateOf("home.example", addA("www.home.example", 1), addA("www.home.example", 2)))
				if want := (updateAnswer{code: codeSuccess, signed: true}); got != want {
					t.Fatalf("the update answered %+v, want %+v", got, want)
				}
				if got := resolve(t, node, "www.home.example."); len(got) != 2 {
					t.Errorf("www resolves to %q", got)
				}
				sets := listRecordSets(t, node, zone.Id)
				if len(sets) != 1 || sets[0].Ttl != 300 || !slices.Equal(sets[0].Values, []string{"192.0.2.1", "192.0.2.2"}) {
					t.Fatalf("the record sets are %s", describe(sets))
				}
				requireOwner(t, "the record set", sets[0].Owner, keyOwner("external.dns"))
				if after := serial(t, node, zone.Id); after != before+1 {
					t.Errorf("the serial went from %d to %d", before, after)
				}
			})
		}
	}
}

func TestUpdateWithoutAGoodSignatureIsRefused(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	with := func(change func(*signer)) signer {
		changed := key
		change(&changed)
		return changed
	}
	hour := time.Hour
	for name, test := range map[string]struct {
		signer signer
		want   updateAnswer
	}{
		"unknown key":            {with(func(s *signer) { s.name = "other" }), updateAnswer{code: codeNotAuth, signatureCode: codeBadKey}},
		"wrong secret":           {with(func(s *signer) { s.secret = []byte("another secret of some length") }), updateAnswer{code: codeNotAuth, signatureCode: codeBadSig}},
		"wrong secret, old time": {with(func(s *signer) { s.secret, s.at = []byte("another"), time.Now().Add(-hour) }), updateAnswer{code: codeNotAuth, signatureCode: codeBadSig}},
		"another algorithm":      {with(func(s *signer) { s.algorithm = "hmac-sha512" }), updateAnswer{code: codeNotAuth, signatureCode: codeBadKey}},
		"SHA-1":                  {with(func(s *signer) { s.algorithm = "hmac-sha1" }), updateAnswer{code: codeNotAuth, signatureCode: codeBadKey}},
		"MD5": {with(func(s *signer) { s.sentAlgorithm = "hmac-md5.sig-alg.reg.int" }),
			updateAnswer{code: codeNotAuth, signatureCode: codeBadKey}},
		"cut signature":      {with(func(s *signer) { s.macSize = 16 }), updateAnswer{code: codeNotAuth, signatureCode: codeBadTrunc, signed: true}},
		"too much cut":       {with(func(s *signer) { s.macSize = 15 }), updateAnswer{code: codeFormErr, signatureCode: noSignatureCode}},
		"old signature":      {with(func(s *signer) { s.at = time.Now().Add(-hour) }), updateAnswer{code: codeNotAuth, signatureCode: codeBadTime, signed: true}},
		"signature to come":  {with(func(s *signer) { s.at = time.Now().Add(hour) }), updateAnswer{code: codeNotAuth, signatureCode: codeBadTime, signed: true}},
		"clock almost right": {with(func(s *signer) { s.at = time.Now().Add(-4 * time.Minute) }), updateAnswer{signed: true}},
	} {
		got := test.signer.send(t, node, "udp", updateOf("home.example", addA("www.home.example", 1)))
		if hasTime := !got.serverTime.IsZero(); hasTime != (got.signatureCode == codeBadTime) || hasTime && time.Since(got.serverTime).Abs() > time.Minute {
			t.Errorf("%s: the server says that its time is %s", name, got.serverTime)
		}
		got.serverTime = time.Time{}
		if got != test.want {
			t.Errorf("%s: the update answered %+v, want %+v", name, got, test.want)
		}
		if test.want.code != codeSuccess {
			continue
		}
		key.update(t, node, "cleaning up", updateOf("home.example", deleteName("www.home.example")), codeSuccess)
	}
	requireContent(t, "after refused updates", node, zone.Id)

	unsigned := updateOf("home.example", addA("www.home.example", 1)).pack()
	for _, network := range []string{"udp", "tcp"} {
		got := key.exchange(t, node, network, unsigned, nil)
		if want := (updateAnswer{code: codeRefused, signatureCode: noSignatureCode}); got != want {
			t.Errorf("an unsigned update over %s answered %+v, want %+v", network, got, want)
		}
	}

	signed, mac := key.sign(unsigned)
	changed := slices.Clone(signed)
	changed[len(unsigned)-1]++ // The last byte of the address.
	if got := key.exchange(t, node, "udp", changed, mac); got.signatureCode != codeBadSig {
		t.Errorf("a changed update answered %+v", got)
	}
	// A record after the signature is not covered by it.
	followed := append(slices.Clone(signed), addA("x.home.example", 9).pack()...)
	followed[11]++
	if got := key.exchange(t, node, "udp", followed, mac); got.code != codeFormErr {
		t.Errorf("a record after the signature answered %+v", got)
	}
	requireContent(t, "after refused messages", node, zone.Id)
	if log := node.StopAndReadLog(); strings.Count(log, "a DNS update was refused for its signature or form") != 1 || !strings.Contains(log, `"client":"127.0.0.1"`) {
		t.Errorf("the log does not say once that updates were refused: %s", log)
	}
}

func TestRefusedMessagesAreLoggedWithPrintableNames(t *testing.T) {
	t.Parallel()
	node, _, key := startWithTransferKey(t)
	const zone = "a\r\x7f.example"
	unknown := key
	unknown.name = "b\r\x7f"
	for _, by := range []signer{key, unknown} {
		by.send(t, node, "tcp", updateOf(zone, addA("www."+zone, 1)))
		request, mac := by.sign(transferRequest(zone, dnsmessage.TypeAXFR))
		by.exchange(t, node, "tcp", request, mac)
	}
	for _, kind := range []string{"a DNS update", "a zone transfer"} {
		node.RequireLogged(`"msg":"` + kind + ` was refused","client":"127.0.0.1","key":"external-dns.","zone":"a\\013\\127.example."`)
		node.RequireLogged(`"msg":"` + kind + ` was refused for its signature or form","client":"127.0.0.1","key":"b\\013\\127."`)
	}
}

func TestReplayedUpdateIsRefusedAlsoAfterARestart(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	packet, mac := key.sign(updateOf("home.example", addA("www.home.example", 1)).pack())
	refusedPacket, refusedMAC := key.sign(updateOf("home.example", addA("x.home.example", 1)).after(nameExists("later.home.example")).pack())
	send := func(what string, packet, mac []byte, code, signatureCode int) {
		t.Helper()
		got := key.exchange(t, node, "tcp", packet, mac)
		if got.code != code || got.signatureCode != signatureCode || !got.signed {
			t.Errorf("%s answered %+v", what, got)
		}
	}
	send("the first message", packet, mac, codeSuccess, 0)
	send("an update whose prerequisite fails", refusedPacket, refusedMAC, codeNXDomain, 0)
	key.update(t, node, "deleting", updateOf("home.example", deleteName("www.home.example"), addA("later.home.example", 1)), codeSuccess)
	for _, when := range []string{"at once", "after a restart"} {
		send("a replay "+when, packet, mac, codeNotAuth, codeBadTime)
		send("a replay of a refused update "+when, refusedPacket, refusedMAC, codeNotAuth, codeBadTime)
		requireContent(t, "after a replay "+when, node, zone.Id, "later.home.example. 300 A 192.0.2.1")
		node.Restart()
	}
}

func TestUpdateOutsideTheKeysLimitsIsRefusedAsAWhole(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	home := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	lab := createZone(t, node, client.ZoneSettings{Name: "lab.example"})
	_, key := createUpdateKey(t, node, client.NewUpdateKey{
		Name: "apps", Zones: []string{"Home.Example."},
		Names: &[]string{"*.apps.home.example", "Printer.home.example"}, Types: &[]string{"A", "TXT"},
	})
	key.update(t, node, "inside the limits", updateOf("home.example",
		addA("web.APPS.home.example", 1), addTXT("a.b.apps.home.example", "deep"), addA("printer.home.example", 2)), codeSuccess)
	content := zoneContent(t, node, home.Id)
	if len(content) != 3 {
		t.Fatalf("the zone has %q", content)
	}
	before := serial(t, node, home.Id)

	good := addA("good.apps.home.example", 9)
	for name, update := range map[string]rawUpdate{
		"another zone":                      updateOf("lab.example", addA("www.lab.example", 1)),
		"another name":                      updateOf("home.example", good, addA("www.home.example", 1)),
		"the name above a pattern":          updateOf("home.example", good, addA("apps.home.example", 1)),
		"a name below an exact name":        updateOf("home.example", good, addA("x.printer.home.example", 1)),
		"a name that only ends alike":       updateOf("home.example", good, addA("webapps.home.example", 1)),
		"another type":                      updateOf("home.example", good, addCNAME("x.apps.home.example", "www.home.example")),
		"deleting another name":             updateOf("home.example", good, deleteName("www.home.example")),
		"deleting a set of another type":    updateOf("home.example", good, deleteSet("web.apps.home.example", dnsmessage.TypeMX)),
		"deleting a value of another name":  updateOf("home.example", good, deleteA("www.home.example", 1)),
		"what is outside comes before good": updateOf("home.example", addA("www.home.example", 1), good),
	} {
		key.update(t, node, name, update, codeRefused)
	}
	requireContent(t, "after refused updates", node, home.Id, content...)
	requireContent(t, "after refused updates", node, lab.Id)
	if after := serial(t, node, home.Id); after != before {
		t.Errorf("refused updates changed the serial from %d to %d", before, after)
	}

	// A delete of a whole name includes its record sets of every type.
	createRecordSet(t, node, home.Id, recordSet("web.apps.home.example", "MX", 60, "10 mail.home.example."))
	key.update(t, node, "deleting a name with another type", updateOf("home.example", deleteName("web.apps.home.example")), codeRefused)
	requireContent(t, "after that", node, home.Id, append(content, "web.apps.home.example 60 MX 10 mail.home.example.")...)
	key.update(t, node, "a prerequisite outside the limits",
		updateOf("home.example", good).after(nameIsAbsent("www.home.example")), codeSuccess)
}

func TestPrerequisitesDecideWhetherAnUpdateIsMade(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	createRecordSet(t, node, zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.1", "192.0.2.2"))
	createRecordSet(t, node, zone.Id, recordSet("a.empty.home.example", "A", 60, "192.0.2.3"))
	createRecordSet(t, node, zone.Id, recordSet("*.wild.home.example", "A", 60, "192.0.2.4"))
	const www = "WWW.home.example"
	typeA, typeTXT := dnsmessage.TypeA, dnsmessage.TypeTXT
	for name, test := range map[string]struct {
		prerequisites []rawRR
		code          int
	}{
		"name exists":                  {[]rawRR{nameExists(www)}, codeSuccess},
		"name should exist":            {[]rawRR{nameExists("x.home.example")}, codeNXDomain},
		"zone exists":                  {[]rawRR{nameExists("home.example")}, codeSuccess},
		"empty name should exist":      {[]rawRR{nameExists("empty.home.example")}, codeNXDomain},
		"wildcard does not count":      {[]rawRR{nameExists("x.wild.home.example")}, codeNXDomain},
		"name is absent":               {[]rawRR{nameIsAbsent("x.home.example")}, codeSuccess},
		"name should be absent":        {[]rawRR{nameIsAbsent(www)}, codeYXDomain},
		"set exists":                   {[]rawRR{deleteSet(www, typeA)}, codeSuccess},
		"set should exist":             {[]rawRR{deleteSet(www, typeTXT)}, codeNXRRSet},
		"set of an unknown type":       {[]rawRR{deleteSet(www, 65280)}, codeNXRRSet},
		"SOA exists":                   {[]rawRR{deleteSet("home.example", dnsmessage.TypeSOA)}, codeSuccess},
		"set is absent":                {[]rawRR{setIsAbsent(www, typeTXT)}, codeSuccess},
		"set should be absent":         {[]rawRR{setIsAbsent(www, typeA)}, codeYXRRSet},
		"set holds the values":         {[]rawRR{holdsA(www, 2), holdsA(www, 1), holdsA(www, 2)}, codeSuccess},
		"set holds one more":           {[]rawRR{holdsA(www, 1)}, codeNXRRSet},
		"set holds one less":           {[]rawRR{holdsA(www, 1), holdsA(www, 2), holdsA(www, 3)}, codeNXRRSet},
		"set should hold":              {[]rawRR{holdsA("x.home.example", 1)}, codeNXRRSet},
		"the second fails":             {[]rawRR{nameExists(www), nameIsAbsent(www)}, codeYXDomain},
		"outside the zone":             {[]rawRR{nameExists("www.lab.example")}, codeNotZone},
		"with a TTL":                   {[]rawRR{{www, typeA, classANY, 1, ""}}, codeFormErr},
		"exists with data":             {[]rawRR{{www, typeA, classANY, 0, ipv4(1)}}, codeFormErr},
		"absent with data":             {[]rawRR{{www, typeA, classNONE, 0, ipv4(1)}}, codeFormErr},
		"value without data":           {[]rawRR{{www, typeA, 1, 0, ""}}, codeFormErr},
		"of another class":             {[]rawRR{{www, typeA, 3, 0, ipv4(1)}}, codeFormErr},
		"with a type only for queries": {[]rawRR{{www, 252, classANY, 0, ""}}, codeFormErr},
	} {
		content := zoneContent(t, node, zone.Id)
		key.update(t, node, name, updateOf("home.example", addA("made.home.example", 7)).after(test.prerequisites...), test.code)
		if test.code == codeSuccess {
			key.update(t, node, "cleaning up", updateOf("home.example", deleteName("made.home.example")).after(nameExists("made.home.example")), codeSuccess)
		}
		requireContent(t, name, node, zone.Id, content...)
	}
}

func TestStepsOfAnUpdateFollowRFC2136(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	const www, apex = "www.home.example", "home.example"
	ns := func(class uint16, target string) rawRR {
		return rawRR{apex, dnsmessage.TypeNS, class, 0, string(rawName(target))}
	}
	soa := string(rawName("ns.home.example")) + string(rawName("nobody.invalid")) + strings.Repeat("\x00\x00\x00\x05", 5)
	ids := func() map[string]string {
		byPlace := map[string]string{}
		for _, set := range listRecordSets(t, node, zone.Id) {
			byPlace[set.Name+" "+set.Type] = set.Id
		}
		return byPlace
	}
	// Each update sees what those before it left.
	for _, test := range []struct {
		name    string
		steps   []rawRR
		changes bool
		want    []string
	}{
		{"add two values", []rawRR{addA(www, 1), addA(www, 2)}, true, []string{"www.home.example. 300 A 192.0.2.1,192.0.2.2"}},
		{"add a value again", []rawRR{addA(www, 2)}, false, []string{"www.home.example. 300 A 192.0.2.1,192.0.2.2"}},
		{"add a value again with another TTL", []rawRR{{www, dnsmessage.TypeA, 1, 60, ipv4(2)}}, true, []string{"www.home.example. 60 A 192.0.2.1,192.0.2.2"}},
		{"and with the first one", []rawRR{addA(www, 1)}, true, []string{"www.home.example. 300 A 192.0.2.1,192.0.2.2"}},
		{"replace a set with the same in another order", []rawRR{deleteSet(www, dnsmessage.TypeA), addA(www, 2), addA(www, 1)}, false,
			[]string{"www.home.example. 300 A 192.0.2.1,192.0.2.2"}},
		{"delete a value that is not there", []rawRR{deleteA(www, 9)}, false, []string{"www.home.example. 300 A 192.0.2.1,192.0.2.2"}},
		{"delete what does not exist", []rawRR{deleteName("x.home.example"), deleteSet(www, dnsmessage.TypeTXT)}, false,
			[]string{"www.home.example. 300 A 192.0.2.1,192.0.2.2"}},
		{"delete a value", []rawRR{deleteA("WWW.home.example", 1)}, true, []string{"www.home.example. 300 A 192.0.2.2"}},
		{"a CNAME beside another set is ignored", []rawRR{addCNAME(www, "x.home.example")}, false, []string{"www.home.example. 300 A 192.0.2.2"}},
		{"replace a set", []rawRR{deleteSet(www, dnsmessage.TypeA), addA(www, 3)}, true, []string{"www.home.example. 300 A 192.0.2.3"}},
		{"replace a set with the same", []rawRR{deleteSet(www, dnsmessage.TypeA), addA(www, 3)}, false, []string{"www.home.example. 300 A 192.0.2.3"}},
		{"add and delete", []rawRR{addTXT(www, "x"), deleteSet(www, dnsmessage.TypeTXT)}, false, []string{"www.home.example. 300 A 192.0.2.3"}},
		{"delete the last value", []rawRR{deleteA(www, 3)}, true, nil},
		{"add a CNAME", []rawRR{addCNAME(www, "a.home.example")}, true, []string{"www.home.example. 300 CNAME a.home.example."}},
		{"another CNAME replaces it", []rawRR{addCNAME(www, "b.home.example")}, true, []string{"www.home.example. 300 CNAME b.home.example."}},
		{"replace a set with the same in another spelling", []rawRR{deleteSet(www, dnsmessage.TypeCNAME), addCNAME("WWW.home.example", "B.home.example")}, false,
			[]string{"www.home.example. 300 CNAME b.home.example."}},
		{"a set beside a CNAME is ignored", []rawRR{addA(www, 1)}, false, []string{"www.home.example. 300 CNAME b.home.example."}},
		{"replace a CNAME", []rawRR{deleteName(www), addA(www, 1), addTXT(www, `a "b" \; é`)}, true,
			[]string{"www.home.example. 300 A 192.0.2.1", `www.home.example. 300 TXT "a \"b\" \\; \195\169"`}},
		{"delete a name", []rawRR{deleteName(www)}, true, nil},
		{"the zone's NS records", []rawRR{ns(1, "ns1.home.example"), ns(1, "ns2.home.example")}, true,
			[]string{"home.example. 0 NS ns1.home.example.,ns2.home.example."}},
		{"the zone's NS records stay", []rawRR{deleteName(apex), deleteSet(apex, dnsmessage.TypeNS), deleteSet(apex, dnsmessage.TypeSOA)}, false,
			[]string{"home.example. 0 NS ns1.home.example.,ns2.home.example."}},
		{"the zone's last NS record stays", []rawRR{ns(classNONE, "ns1.home.example"), ns(classNONE, "ns2.home.example")}, true,
			[]string{"home.example. 0 NS ns2.home.example."}},
		{"deleting the SOA is ignored", []rawRR{{apex, dnsmessage.TypeSOA, classNONE, 0, soa}}, false, []string{"home.example. 0 NS ns2.home.example."}},
		{"nothing", nil, false, []string{"home.example. 0 NS ns2.home.example."}},
	} {
		before, idsBefore := serial(t, node, zone.Id), ids()
		key.update(t, node, test.name, updateOf(apex, test.steps...), codeSuccess)
		requireContent(t, test.name, node, zone.Id, test.want...)
		for place, id := range ids() {
			if was, existed := idsBefore[place]; existed && id != was {
				t.Errorf("%s: the ID of %s went from %s to %s", test.name, place, was, id)
			}
		}
		want := before
		if test.changes {
			want++
		}
		if got := serial(t, node, zone.Id); got != want {
			t.Errorf("%s: the serial went from %d to %d", test.name, before, got)
		}
	}
	before := listRecordSets(t, node, zone.Id)
	node.Restart()
	if after := listRecordSets(t, node, zone.Id); !reflect.DeepEqual(after, before) {
		t.Errorf("after a restart, the record sets are %s, want %s", describe(after), describe(before))
	}
}

func TestUpdateThatCannotBeMadeChangesNothing(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	key.update(t, node, "the start", updateOf("home.example", addA("www.home.example", 1), addTXT("www.home.example", "x")), codeSuccess)
	createRecordSet(t, node, zone.Id, recordSet("moved.home.example", "DNAME", 60, "lab.example."))
	const www, typeA = "www.home.example", dnsmessage.TypeA
	content, before := zoneContent(t, node, zone.Id), serial(t, node, zone.Id)
	soa := string(rawName("ns.home.example")) + string(rawName("nobody.invalid")) + strings.Repeat("\x00\x00\x00\x05", 5)
	for name, test := range map[string]struct {
		update rawUpdate
		code   int
	}{
		"unknown zone":           {updateOf("lab.example", addA("www.lab.example", 1)), codeNotAuth},
		"a name inside the zone": {updateOf("www.home.example", addA(www, 1)), codeNotAuth},
		"zone of another class":  {rawUpdate{zone: "home.example", zoneClass: 3}, codeNotAuth},
		"zone of another type":   {rawUpdate{zone: "home.example", zoneType: typeA}, codeFormErr},
		"outside the zone":       {updateOf("home.example", deleteName(www), addA("www.lab.example", 1)), codeNotZone},
		"add of an unknown type": {updateOf("home.example", deleteName(www), rawRR{www, 65280, 1, 60, "x"}), codeRefused},
		"below a DNAME":          {updateOf("home.example", deleteName(www), addA("x.moved.home.example", 1)), codeRefused},
		"add of an SOA":          {updateOf("home.example", deleteName(www), rawRR{"home.example", dnsmessage.TypeSOA, 1, 60, soa}), codeRefused},

		"add without data":      {updateOf("home.example", deleteName(www), rawRR{www, typeA, 1, 60, ""}), codeFormErr},
		"delete set with data":  {updateOf("home.example", deleteName(www), rawRR{www, typeA, classANY, 0, ipv4(1)}), codeFormErr},
		"delete set with a TTL": {updateOf("home.example", deleteName(www), rawRR{www, typeA, classANY, 1, ""}), codeFormErr},

		"another class":           {updateOf("home.example", deleteName(www), rawRR{www, typeA, 3, 0, ipv4(1)}), codeFormErr},
		"a type only for queries": {updateOf("home.example", deleteName(www), rawRR{www, 252, classANY, 0, ""}), codeFormErr},
	} {
		key.update(t, node, name, test.update, test.code)
		requireContent(t, name, node, zone.Id, content...)
	}
	// The DNS library cannot read these, so their answers have no signature.
	for _, ofEveryType := range []rawRR{{www, 255, 1, 60, ipv4(1)}, {www, 255, classNONE, 0, ipv4(1)}} {
		if got := key.send(t, node, "tcp", updateOf("home.example", deleteName(www), ofEveryType)); got.code != codeFormErr {
			t.Errorf("a record of every type answered %+v", got)
		}
	}
	requireContent(t, "after that", node, zone.Id, content...)
	if after := serial(t, node, zone.Id); after != before {
		t.Errorf("the serial went from %d to %d", before, after)
	}
	if got := resolve(t, node, "www.home.example."); !slices.Equal(got, []string{"www.home.example. 300 A 192.0.2.1"}) {
		t.Errorf("www resolves to %q", got)
	}
}

func TestUpdateThatMakesARecordSetTooLargeForAMessageChangesNothing(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	values := func(from int) rawUpdate {
		var steps []rawRR
		for i := range 150 {
			steps = append(steps, addTXT("large.home.example", fmt.Sprintf("%0250d", from+i)))
		}
		return updateOf("home.example", steps...)
	}
	key.update(t, node, "the first half", values(0), codeSuccess)
	content := zoneContent(t, node, zone.Id)
	key.update(t, node, "the second half", values(150), codeRefused)
	requireContent(t, "after a refused update", node, zone.Id, content...)
}

func TestUpdateFollowsTheOwnershipRules(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	_, other := createUpdateKey(t, node, client.NewUpdateKey{Name: "dhcp", Zones: []string{"home.example"}, Secret: testSecret(2)})
	manual := createRecordSet(t, node, zone.Id, recordSet("manual.home.example", "A", 60, "192.0.2.1"))
	key.update(t, node, "a new name", updateOf("home.example", addA("app.home.example", 1)), codeSuccess)
	content := zoneContent(t, node, zone.Id)

	for name, update := range map[string]rawUpdate{
		"adding a value":         updateOf("home.example", addA("x.home.example", 1), addA("manual.home.example", 2)),
		"adding the same value":  updateOf("home.example", addA("x.home.example", 1), addA("manual.home.example", 1)),
		"deleting a value":       updateOf("home.example", addA("x.home.example", 1), deleteA("manual.home.example", 1)),
		"deleting the set":       updateOf("home.example", addA("x.home.example", 1), deleteSet("manual.home.example", dnsmessage.TypeA)),
		"deleting the name":      updateOf("home.example", addA("x.home.example", 1), deleteName("manual.home.example")),
		"after a change it made": updateOf("home.example", deleteName("app.home.example"), deleteName("manual.home.example")),
	} {
		key.update(t, node, name+" of another owner", update, codeRefused)
		requireContent(t, name, node, zone.Id, content...)
	}
	other.update(t, node, "another key's record set", updateOf("home.example", deleteName("app.home.example")), codeRefused)
	key.update(t, node, "a type beside another owner's", updateOf("home.example", addTXT("manual.home.example", "x")), codeSuccess)

	var app client.RecordSet
	for _, set := range listRecordSets(t, node, zone.Id) {
		if set.Name == "app.home.example." {
			app = set
		}
	}
	requireOwner(t, "the key's record set", app.Owner, keyOwner("external-dns"))
	api, ctx := node.AdminClient(), t.Context()
	requireStatus(t, "deleting the key's record set", 409, `belongs to the update key "external-dns"`)(api.DeleteRecordSetWithResponse(ctx, zone.Id, app.Id))
	requireStatus(t, "taking it over", 200, "emergency-admin")(api.TakeOverRecordSetWithResponse(ctx, zone.Id, app.Id))
	key.update(t, node, "after the takeover", updateOf("home.example", addA("app.home.example", 2)), codeRefused)
	requireStatus(t, "deleting another owner's", 204, "")(api.DeleteRecordSetWithResponse(ctx, zone.Id, manual.Id))
	if log := node.StopAndReadLog(); !strings.Contains(log, "belongs to the emergency admin") || !strings.Contains(log, `"key":"external-dns."`) {
		t.Errorf("the log does not say whose the record set is: %s", log)
	}
}

func TestClientAccessAppliesToUpdates(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	response, err := node.AdminClient().ReplaceClientAccessWithResponse(t.Context(), client.ClientAccessSettings{AllowedRanges: []string{"192.0.2.0/24"}})
	if err != nil || response.JSON200 == nil {
		t.Fatalf("setting client access: %v", err)
	}
	if got := key.send(t, node, "udp", updateOf("home.example", addA("www.home.example", 1))); got.code != codeRefused {
		t.Errorf("the update answered %+v", got)
	}
	requireContent(t, "after a refused client", node, zone.Id)
}
