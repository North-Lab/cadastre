package test

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// These tests decode answers with another library than the server's, so that
// the two check each other.

type question struct {
	name       string
	recordType dnsmessage.Type
	// udpSize is what the client says it can take with EDNS. 0 is no EDNS.
	udpSize int
	class   dnsmessage.Class
}

func (q question) pack(t *testing.T) []byte {
	t.Helper()
	if q.class == 0 {
		q.class = dnsmessage.ClassINET
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 4242, RecursionDesired: true})
	b.StartQuestions()
	if err := b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(q.name), Type: q.recordType, Class: q.class}); err != nil {
		t.Fatal(err)
	}
	if q.udpSize > 0 {
		var header dnsmessage.ResourceHeader
		header.SetEDNS0(q.udpSize, dnsmessage.RCodeSuccess, false)
		b.StartAdditionals()
		if err := b.OPTResource(header, dnsmessage.OPTResource{}); err != nil {
			t.Fatal(err)
		}
	}
	packet, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return packet
}

func ask(t *testing.T, node *harness.Node, network string, q question) dnsmessage.Message {
	t.Helper()
	packet := exchange(t, network, node.DNSAddresses[0], q.pack(t))
	var m dnsmessage.Message
	if err := m.Unpack(packet); err != nil {
		t.Fatalf("%s %s over %s: %v\n%s", q.name, q.recordType, network, err, hex.Dump(packet))
	}
	if !m.Response || m.ID != 4242 || !m.RecursionDesired || m.RecursionAvailable {
		t.Errorf("%s %s over %s: header %+v", q.name, q.recordType, network, m.Header)
	}
	if len(m.Questions) != 1 || m.Questions[0].Name.String() != q.name || m.Questions[0].Type != q.recordType {
		t.Errorf("%s %s over %s: the response repeats the question as %+v", q.name, q.recordType, network, m.Questions)
	}
	return m
}

func exchange(t *testing.T, network, address string, packet []byte) []byte {
	t.Helper()
	return exchangeFrom(t, "", network, address, packet)
}

// exchangeFrom sends the packet from an address of this machine, or from any if it is empty.
func exchangeFrom(t *testing.T, source, network, address string, packet []byte) []byte {
	t.Helper()
	var dialer net.Dialer
	if from := net.ParseIP(source); from != nil {
		dialer.LocalAddr = &net.UDPAddr{IP: from}
		if network == "tcp" {
			dialer.LocalAddr = &net.TCPAddr{IP: from}
		}
	}
	connection, err := dialer.Dial(network, address)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(30 * time.Second))
	if network == "tcp" {
		packet = append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)
	}
	if _, err := connection.Write(packet); err != nil {
		t.Fatal(err)
	}
	response := make([]byte, 65535)
	size := len(response)
	if network == "tcp" {
		var length [2]byte
		if _, err := io.ReadFull(connection, length[:]); err != nil {
			t.Fatal(err)
		}
		size = int(binary.BigEndian.Uint16(length[:]))
		if _, err := io.ReadFull(connection, response[:size]); err != nil {
			t.Fatal(err)
		}
	} else if size, err = connection.Read(response); err != nil {
		t.Fatal(err)
	}
	return response[:size]
}

// show writes records as a zone file would, one string each.
func show(records []dnsmessage.Resource) []string {
	shown := []string{}
	for _, r := range records {
		var data string
		switch body := r.Body.(type) {
		case *dnsmessage.AResource:
			data = "A " + net.IP(body.A[:]).String()
		case *dnsmessage.AAAAResource:
			data = "AAAA " + net.IP(body.AAAA[:]).String()
		case *dnsmessage.CNAMEResource:
			data = "CNAME " + body.CNAME.String()
		case *dnsmessage.NSResource:
			data = "NS " + body.NS.String()
		case *dnsmessage.PTRResource:
			data = "PTR " + body.PTR.String()
		case *dnsmessage.MXResource:
			data = fmt.Sprintf("MX %d %s", body.Pref, body.MX)
		case *dnsmessage.TXTResource:
			data = fmt.Sprintf("TXT %q", body.TXT)
		case *dnsmessage.SOAResource:
			data = fmt.Sprintf("SOA %s %s %d %d %d %d %d", body.NS, body.MBox, body.Serial, body.Refresh, body.Retry, body.Expire, body.MinTTL)
		default:
			data = fmt.Sprintf("%#v", body)
		}
		shown = append(shown, fmt.Sprintf("%s %d %s", r.Header.Name, r.Header.TTL, data))
	}
	return shown
}

func createZone(t *testing.T, node *harness.Node, settings client.ZoneSettings) client.Zone {
	t.Helper()
	response, err := node.AdminClient().CreateZoneWithResponse(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON201 == nil {
		t.Fatalf("creating the zone %s answered %s: %s", settings.Name, response.Status(), response.Body)
	}
	return *response.JSON201
}

func recordSet(name, recordType string, ttl int32, values ...string) client.RecordSetSettings {
	return client.RecordSetSettings{Name: name, Type: recordType, Ttl: ttl, Values: values}
}

func createRecordSet(t *testing.T, node *harness.Node, zoneID string, settings client.RecordSetSettings) client.RecordSet {
	t.Helper()
	response, err := node.AdminClient().CreateRecordSetWithResponse(t.Context(), zoneID, settings)
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON201 == nil {
		t.Fatalf("creating %+v answered %s: %s", settings, response.Status(), response.Body)
	}
	return *response.JSON201
}

func TestEveryTypeIsAnsweredOverUDPAndTCP(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	primary, mailbox := "ns1.home.example.", "joe.home.example."
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example", Soa: &client.SOA{PrimaryServer: &primary, Mailbox: &mailbox}})
	for _, set := range []client.RecordSetSettings{
		recordSet("home.example.", "NS", 3600, "ns1.home.example.", "ns2.home.example."),
		recordSet("home.example", "MX", 300, "10 mail.home.example.", "0 ."),
		recordSet("www.home.example", "A", 60, "192.0.2.1", "192.0.2.2"),
		recordSet("www.home.example", "AAAA", 61, "2001:db8::1"),
		recordSet("alias.home.example", "CNAME", 62, "www.home.example."),
		recordSet("text.home.example", "TXT", 63, `"two words" "\"quoted\"; \195\169"`),
		recordSet("*.apps.home.example", "A", 64, "192.0.2.9"),
		recordSet("HP Printer.home.example", "A", 65, "192.0.2.7"),
		recordSet("printer.home.example", "CNAME", 66, `HP\032Printer.home.example.`),
	} {
		createRecordSet(t, node, zone.Id, set)
	}
	const soa = "SOA ns1.home.example. joe.home.example. 10 3600 1200 604800 300"
	negative := []string{"home.example. 300 " + soa}
	none := []string{}

	for _, network := range []string{"udp", "tcp"} {
		for _, test := range []struct {
			name       string
			recordType dnsmessage.Type
			code       dnsmessage.RCode
			answer     []string
			authority  []string
		}{
			{"home.example.", dnsmessage.TypeSOA, dnsmessage.RCodeSuccess, []string{"home.example. 3600 " + soa}, none},
			{"home.example.", dnsmessage.TypeNS, dnsmessage.RCodeSuccess, []string{"home.example. 3600 NS ns1.home.example.", "home.example. 3600 NS ns2.home.example."}, none},
			{"home.example.", dnsmessage.TypeMX, dnsmessage.RCodeSuccess, []string{"home.example. 300 MX 10 mail.home.example.", "home.example. 300 MX 0 ."}, none},
			{"www.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, []string{"www.home.example. 60 A 192.0.2.1", "www.home.example. 60 A 192.0.2.2"}, none},
			{"wWw.hOmE.example.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, []string{"wWw.hOmE.example. 61 AAAA 2001:db8::1"}, none},
			{"alias.home.example.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, []string{"alias.home.example. 62 CNAME www.home.example.", "www.home.example. 61 AAAA 2001:db8::1"}, none},
			{"alias.home.example.", dnsmessage.TypeMX, dnsmessage.RCodeSuccess, []string{"alias.home.example. 62 CNAME www.home.example."}, negative},
			{"text.home.example.", dnsmessage.TypeTXT, dnsmessage.RCodeSuccess, []string{`text.home.example. 63 TXT ["two words" "\"quoted\"; é"]`}, none},
			{"new.apps.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, []string{"new.apps.home.example. 64 A 192.0.2.9"}, none},
			{"hp printer.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, []string{"hp printer.home.example. 65 A 192.0.2.7"}, none},
			{"printer.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, []string{"printer.home.example. 66 CNAME HP Printer.home.example.", "HP Printer.home.example. 65 A 192.0.2.7"}, none},
			{"apps.home.example.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, none, negative},
			{"www.home.example.", dnsmessage.TypeTXT, dnsmessage.RCodeSuccess, none, negative},
			{"www.home.example.", dnsmessage.Type(64999), dnsmessage.RCodeSuccess, none, negative},
			{"absent.home.example.", dnsmessage.TypeA, dnsmessage.RCodeNameError, none, negative},
		} {
			got := ask(t, node, network, question{name: test.name, recordType: test.recordType})
			if got.RCode != test.code || !got.Authoritative || got.Truncated || len(got.Additionals) != 0 ||
				!slices.Equal(show(got.Answers), test.answer) || !slices.Equal(show(got.Authorities), test.authority) {
				t.Errorf("%s %s over %s: %+v\nanswer %q, want %q\nauthority %q, want %q", test.name, test.recordType, network,
					got.Header, show(got.Answers), test.answer, show(got.Authorities), test.authority)
			}
		}
	}
}

func TestQuestionsThatAreNotForALocalZoneAreRefused(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	createZone(t, node, client.ZoneSettings{Name: "home.example"})
	for _, q := range []question{
		{name: "www.elsewhere.example.", recordType: dnsmessage.TypeA},
		{name: ".", recordType: dnsmessage.TypeNS},
		{name: "home.example.", recordType: dnsmessage.TypeAXFR},
		{name: "home.example.", recordType: dnsmessage.TypeSOA, class: dnsmessage.ClassCHAOS},
	} {
		if got := ask(t, node, "tcp", q); got.RCode != dnsmessage.RCodeRefused || len(got.Answers)+len(got.Authorities) != 0 {
			t.Errorf("%+v answered %+v", q, got)
		}
	}
}

func TestLargeAnswerIsTruncatedToWhatTheClientTakesOverUDP(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	// Compressed, each address takes 16 bytes after a header and question of 34.
	for name, addresses := range map[string]int{"small": 25, "large": 100} {
		var values []string
		for i := range addresses {
			values = append(values, fmt.Sprintf("192.0.2.%d", i))
		}
		createRecordSet(t, node, zone.Id, recordSet(name+".home.example", "A", 60, values...))
	}
	for _, test := range []struct {
		network, name string
		udpSize       int
		truncated     bool
	}{
		{"udp", "small", 0, false},
		{"udp", "small", 100, false},
		{"udp", "large", 0, true},
		{"udp", "large", 100, true},
		{"udp", "large", 1232, true},
		{"udp", "large", 1639, true},
		{"udp", "large", 1650, false},
		{"udp", "large", 4096, false},
		{"tcp", "large", 0, false},
		{"tcp", "large", 512, false},
	} {
		got := ask(t, node, test.network, question{name: test.name + ".home.example.", recordType: dnsmessage.TypeA, udpSize: test.udpSize})
		want := map[string]int{"small": 25, "large": 100}[test.name]
		if test.truncated {
			want = 0
		}
		if got.Truncated != test.truncated || len(got.Answers) != want {
			t.Errorf("%+v: truncated %v with %d answers", test, got.Truncated, len(got.Answers))
		}
		if hasOPT := len(got.Additionals) == 1 && got.Additionals[0].Header.Type == dnsmessage.TypeOPT; hasOPT != (test.udpSize > 0) {
			t.Errorf("%+v: additional records %+v", test, got.Additionals)
		}
	}
}

func TestUnknownEDNSVersionIsRefusedWithBADVERS(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	packet := question{name: "home.example.", recordType: dnsmessage.TypeA, udpSize: 1232}.pack(t)
	const versionFromEnd = 5
	packet[len(packet)-versionFromEnd] = 1
	response := exchange(t, "udp", node.DNSAddresses[0], packet)
	opt := response[len(response)-11:]
	if code := int(opt[5])<<4 | int(response[3]&0xF); code != 16 || opt[6] != 0 {
		t.Errorf("code %d, version %d", code, opt[6])
	}
}

// labels encodes a name whose labels may contain dots.
func labels(labels ...string) string {
	var b strings.Builder
	for _, label := range labels {
		b.WriteByte(byte(len(label)))
		b.WriteString(label)
	}
	b.WriteByte(0)
	return b.String()
}

func TestNamesWithADotInsideALabelAreRejected(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, node, zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.1"))

	const (
		oneQuestion = "\x10\x92\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00"
		andRecord   = "\x10\x92\x01\x00\x00\x01\x00\x00\x00\x01\x00\x00"
		typeA       = "\x00\x01\x00\x01"
		typeSOA     = "\x00\x06\x00\x01\x00\x00\x00\x00"
		numbers     = "\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\x01"
	)
	good := labels("www", "home", "example")
	withSOA := func(server, mailbox string) string {
		data := server + mailbox + numbers
		return andRecord + good + typeA + labels("home", "example") + typeSOA + "\x00" + string(rune(len(data))) + data
	}
	for name, test := range map[string]struct {
		packet string
		code   byte
	}{
		"plain name":               {oneQuestion + good + typeA, 0},
		"dot in the question":      {oneQuestion + labels("www.home", "example") + typeA, 1},
		"dot in the whole name":    {oneQuestion + labels("www.home.example") + typeA, 1},
		"dot in the SOA's mailbox": {withSOA(labels("ns"), labels("joe.north", "example")), 0},
		"dot in the SOA's server":  {withSOA(labels("ns.home", "example"), labels("joe")), 1},
	} {
		for _, network := range []string{"udp", "tcp"} {
			response := exchange(t, network, node.DNSAddresses[0], []byte(test.packet))
			answers := binary.BigEndian.Uint16(response[6:])
			if string(response[:2]) != test.packet[:2] || response[3]&0xF != test.code || (answers == 1) != (test.code == 0) {
				t.Errorf("%s over %s:\n%s", name, network, hex.Dump(response))
			}
			if test.code != 0 && len(response) != 12 {
				t.Errorf("%s over %s: the response repeats the name:\n%s", name, network, hex.Dump(response))
			}
		}
	}
}

func TestReplyLeavesFromTheAddressThatWasAsked(t *testing.T) {
	t.Parallel()
	for _, wildcard := range []string{"0.0.0.0:0", "[::]:0"} {
		config := harness.NewConfig(t)
		config.Set("dns.listen", []string{wildcard})
		node := harness.Start(t, config)
		_, port, err := net.SplitHostPort(node.DNSAddresses[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, network := range []string{"udp", "tcp"} {
			// A connected UDP socket ignores replies from any other address.
			response := exchange(t, network, net.JoinHostPort("127.0.0.2", port), question{name: "a.example.", recordType: dnsmessage.TypeA}.pack(t))
			if response[3]&0xF != byte(dnsmessage.RCodeRefused) {
				t.Errorf("%s over %s:\n%s", wildcard, network, hex.Dump(response))
			}
		}
	}
}

func TestMessagesThatAreNotAQueryWithOneQuestion(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	const (
		typeA  = "\x00\x01\x00\x01"
		badA   = typeA + "\x00\x00\x00\x00\x00\x03\x01\x02\x03"
		noData = "\x00\x00\x00\x00\x00\x00"
	)
	name := labels("home", "example")
	for description, test := range map[string]struct {
		packet string
		code   dnsmessage.RCode
	}{
		"NOTIFY":                      {"\x10\x92\x20\x00\x00\x01" + noData + name + typeA, dnsmessage.RCodeNotImplemented},
		"no question":                 {"\x10\x92\x01\x00\x00\x00" + noData, dnsmessage.RCodeFormatError},
		"two questions":               {"\x10\x92\x01\x00\x00\x02" + noData + name + typeA + name + typeA, dnsmessage.RCodeFormatError},
		"missing record":              {"\x10\x92\x01\x00\x00\x01\x00\x00\x00\x00\x00\x01" + name + typeA, dnsmessage.RCodeFormatError},
		"address of only three bytes": {"\x10\x92\x01\x00\x00\x01\x00\x00\x00\x00\x00\x01" + name + typeA + name + badA, dnsmessage.RCodeFormatError},
	} {
		for _, network := range []string{"udp", "tcp"} {
			response := exchange(t, network, node.DNSAddresses[0], []byte(test.packet))
			if string(response[:2]) != test.packet[:2] || response[2]&0x80 == 0 || dnsmessage.RCode(response[3]&0xF) != test.code {
				t.Errorf("%s over %s, want %s:\n%s", description, network, test.code, hex.Dump(response))
			}
		}
	}
}

// RFC 6891, sections 6.1.1 and 7: a client could take the reply for one from a server
// that does not know EDNS.
func TestErrorRepliesToAMessageWithEDNSHaveEDNSToo(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	www := rawQuestion("www.home.test", 1, 1)
	opt := rawOPT(1232, 0, 0, "")
	for name, packet := range map[string][]byte{
		"NOTIFY":               newMessage(1, 4<<11, [4]uint16{1, 0, 0, 1}, www, opt),
		"no question":          newMessage(1, 0, [4]uint16{0, 0, 0, 1}, opt),
		"two questions":        newMessage(1, 0, [4]uint16{2, 0, 0, 1}, www, www, opt),
		"two OPT records":      newMessage(1, 0, [4]uint16{1, 0, 0, 2}, www, opt, opt),
		"an option cut off":    newMessage(1, 0, [4]uint16{1, 0, 0, 1}, www, rawOPT(1232, 0, 0, "\xfd\xe9\x00\x09hi")),
		"a name with a dot":    newMessage(1, 0, [4]uint16{1, 0, 0, 1}, labels("a.b", "test")+"\x00\x01\x00\x01", opt),
		"bytes after the OPT":  newMessage(1, 0, [4]uint16{1, 0, 0, 1}, www, opt, "xyz"),
		"a record cut off too": newMessage(1, 0, [4]uint16{1, 0, 0, 2}, www, opt, "\x00\x00"),
	} {
		for _, network := range []string{"udp", "tcp"} {
			got := readReply(t, exchange(t, network, node.DNSAddresses[0], packet))
			if got.code == 0 || got.edns != "version 0, DO false, size 1232" {
				t.Errorf("%s over %s: %s", name, network, got)
			}
		}
	}
}

func TestResponseGetsNoReply(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	connection, err := net.Dial("udp", node.DNSAddresses[0])
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	query := question{name: "home.example.", recordType: dnsmessage.TypeA}.pack(t)
	response := slices.Clone(query)
	response[0], response[2] = 0xFF, response[2]|0x80
	for _, packet := range [][]byte{response, query} {
		if _, err := connection.Write(packet); err != nil {
			t.Fatal(err)
		}
	}
	reply := make([]byte, 512)
	connection.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := connection.Read(reply); err != nil || reply[0] != query[0] {
		t.Fatalf("the query after it was answered with %v, %x", err, reply[:12])
	}
	connection.SetDeadline(time.Now().Add(200 * time.Millisecond))
	if n, err := connection.Read(reply); err == nil {
		t.Errorf("the response was answered:\n%s", hex.Dump(reply[:n]))
	}
}

// largeValues are TXT values that almost fill the largest message.
func largeValues() (values []string) {
	for i := range 229 {
		values = append(values, fmt.Sprintf(`"%0255d"`, i))
	}
	return values
}

func TestLargestRecordSetIsAcceptedAndResolves(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	// A record takes 18 bytes for its name, 10 for its other fields, and 1 more
	// than its text. The limit is 65535, less 12 for the header and 270 for the
	// largest question and OPT record. 229 full values leave 217 bytes.
	const fullValues, lastFits = 229, 188
	values := func(last int) []string {
		var values []string
		for i := range fullValues {
			values = append(values, fmt.Sprintf(`"%0255d"`, i))
		}
		return append(values, `"`+strings.Repeat("x", last)+`"`)
	}
	response, err := node.AdminClient().CreateRecordSetWithResponse(t.Context(), zone.Id, recordSet("big.home.example", "TXT", 60, values(lastFits+1)...))
	if err != nil {
		t.Fatal(err)
	}
	if body := string(response.Body); response.StatusCode() != 422 || !strings.Contains(body, `"body.values"`) || !strings.Contains(body, "do not fit") {
		t.Errorf("one byte too many answered %s: %.300s", response.Status(), body)
	}
	createRecordSet(t, node, zone.Id, recordSet("big.home.example", "TXT", 60, values(lastFits)...))
	if got := ask(t, node, "tcp", question{name: "big.home.example.", recordType: dnsmessage.TypeTXT}); got.RCode != dnsmessage.RCodeSuccess || len(got.Answers) != fullValues+1 {
		t.Errorf("%s with %d answers, want %d", got.RCode, len(got.Answers), fullValues+1)
	}
}
