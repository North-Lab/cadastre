package test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sync/errgroup"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const digest = "60485 13 2 000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

// comparedZones are what both servers hold.
var comparedZones = map[string][]client.RecordSetSettings{
	"home.test": {
		recordSet("home.test", "NS", 3600, "ns1.home.test.", "ns.elsewhere.example."),
		recordSet("home.test", "MX", 300, "10 mail.home.test."),
		recordSet("home.test", "TXT", 300, `"v=spf1 -all"`),
		recordSet("ns1.home.test", "A", 60, "192.0.2.53"),
		recordSet("mail.home.test", "A", 60, "192.0.2.25"),
		recordSet("www.home.test", "A", 60, "192.0.2.1", "192.0.2.2"),
		recordSet("www.home.test", "AAAA", 61, "2001:db8::1"),
		recordSet("_sip._tcp.home.test", "SRV", 60, "0 5 5060 www.home.test."),
		recordSet("svc.home.test", "HTTPS", 60, "1 . alpn=h2,h3 port=8443"),

		recordSet("alias.home.test", "CNAME", 62, "www.home.test."),
		recordSet("chain1.home.test", "CNAME", 63, "chain2.home.test."),
		recordSet("chain2.home.test", "CNAME", 64, "chain3.home.test."),
		recordSet("chain3.home.test", "CNAME", 65, "www.home.test."),
		recordSet("dangling.home.test", "CNAME", 60, "absent.home.test."),
		recordSet("to-empty.home.test", "CNAME", 60, "ent.home.test."),
		recordSet("to-cut.home.test", "CNAME", 60, "www.cut.home.test."),
		recordSet("to-wild.home.test", "CNAME", 60, "any.wild.home.test."),
		recordSet("outside.home.test", "CNAME", 60, "www.elsewhere.example."),
		recordSet("to-lab.home.test", "CNAME", 60, "www.lab.test."),
		recordSet("loop1.home.test", "CNAME", 60, "loop2.home.test."),
		recordSet("loop2.home.test", "CNAME", 60, "loop1.home.test."),

		recordSet("*.wild.home.test", "A", 60, "192.0.2.3"),
		recordSet("*.wild.home.test", "TXT", 60, `"wild"`),
		recordSet("host.sub.wild.home.test", "A", 60, "192.0.2.4"),
		recordSet("*.alias-wild.home.test", "CNAME", 60, "www.home.test."),
		recordSet("*.dangling-wild.home.test", "CNAME", 60, "absent.home.test."),
		recordSet("a.ent.home.test", "A", 60, "192.0.2.5"),
		recordSet("a.b.c.ent.home.test", "A", 60, "192.0.2.6"),

		recordSet("cut.home.test", "NS", 60, "ns.cut.home.test.", "ns.elsewhere.example."),
		recordSet("cut.home.test", "DS", 60, digest),
		recordSet("ns.cut.home.test", "A", 60, "192.0.2.7"),
		recordSet("ns.cut.home.test", "AAAA", 60, "2001:db8::7"),
		recordSet("glueless.home.test", "NS", 60, "ns.elsewhere.example."),
		recordSet("sibling.home.test", "NS", 60, "ns1.home.test."),
		// Both servers hold the zone below this one too.
		recordSet("child.home.test", "NS", 60, "ns1.home.test."),
		recordSet("child.home.test", "DS", 60, digest),

		recordSet("dname.home.test", "DNAME", 60, "ent.home.test."),
		recordSet("dname.home.test", "TXT", 60, `"beside"`),
		recordSet("dname-out.home.test", "DNAME", 60, "elsewhere.example."),
		recordSet("dname-long.home.test", "DNAME", 60, strings.Repeat(strings.Repeat("a", 60)+".", 3)+"home.test."),

		recordSet("big.home.test", "TXT", 60, textValues(20, 200)...),
		recordSet("middle.home.test", "TXT", 60, textValues(5, 200)...),
		recordSet("alias-big.home.test", "CNAME", 60, "big.home.test."),
	},
	"child.home.test": {
		recordSet("child.home.test", "NS", 60, "ns1.home.test."),
		recordSet("www.child.home.test", "A", 60, "192.0.2.8"),
	},
	"lab.test": {
		recordSet("lab.test", "NS", 60, "ns1.home.test."),
		recordSet("www.lab.test", "A", 60, "192.0.2.9"),
	},
	"2.0.192.in-addr.arpa": {
		recordSet("2.0.192.in-addr.arpa", "NS", 60, "ns1.home.test."),
		recordSet("1.2.0.192.in-addr.arpa", "PTR", 60, "www.home.test."),
	},
}

// comparedNames are asked for with each of comparedTypes.
var comparedNames = []string{
	"home.test.", "WWW.Home.Test.", "absent.home.test.", "a.absent.home.test.", "ns1.home.test.", "_sip._tcp.home.test.", "_tcp.home.test.", "svc.home.test.",
	"alias.home.test.", "chain1.home.test.", "dangling.home.test.", "to-empty.home.test.", "to-cut.home.test.", "to-wild.home.test.", "outside.home.test.", "to-lab.home.test.",
	"loop1.home.test.", "below.alias.home.test.",
	"wild.home.test.", "any.wild.home.test.", "a.b.wild.home.test.", "*.wild.home.test.", "x.*.wild.home.test.", "sub.wild.home.test.", "host.sub.wild.home.test.", "other.sub.wild.home.test.",
	"x.alias-wild.home.test.", "x.dangling-wild.home.test.",
	"ent.home.test.", "a.ent.home.test.", "c.ent.home.test.", "b.c.ent.home.test.", "x.ent.home.test.",
	"cut.home.test.", "www.cut.home.test.", "ns.cut.home.test.", "glueless.home.test.", "a.b.glueless.home.test.", "sibling.home.test.",
	"child.home.test.", "www.child.home.test.", "absent.child.home.test.",
	"dname.home.test.", "a.dname.home.test.", "x.dname.home.test.", "b.c.dname.home.test.", "x.dname-out.home.test.",
	strings.Repeat("b", 60) + ".dname-long.home.test.", strings.Repeat("b", 60) + "." + strings.Repeat("b", 60) + ".dname-long.home.test.",
	"lab.test.", "www.lab.test.", "1.2.0.192.in-addr.arpa.", "2.2.0.192.in-addr.arpa.",
	"middle.home.test.", "big.home.test.", "alias-big.home.test.",
	"www.elsewhere.example.", "test.", ".",
}

// comparedTypes has common types, those with rules of their own, and a private one.
var comparedTypes = []dnsmessage.Type{
	dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsmessage.TypeNS, dnsmessage.TypeSOA, dnsmessage.TypeCNAME, dnsmessage.TypeMX, dnsmessage.TypeTXT, dnsmessage.TypeSRV,
	dnsmessage.TypePTR, typeDNAME, typeDS, typeRRSIG, typeNSEC, typeDNSKEY, typeHTTPS, dnsmessage.TypeALL, 64999,
}

const (
	typeDNSKEY dnsmessage.Type = 48
	typeHTTPS  dnsmessage.Type = 65
)

func textValues(count, size int) (values []string) {
	for i := range count {
		values = append(values, fmt.Sprintf(`"%0*d"`, size, i))
	}
	return values
}

// comparedMessage is one message for both servers.
type comparedMessage struct {
	what    string
	network string
	packet  []byte
	// name and recordType are empty for the unusual messages.
	name       string
	recordType dnsmessage.Type
	// limit is the size of the largest reply that the client takes.
	limit int
}

// reply is what a client gets, in a form in which only real differences remain: the
// order of records and the case of names have no meaning.
type reply struct {
	// none is set when the server ends the connection or says nothing.
	none                          bool
	id                            uint16
	code                          dnsmessage.RCode
	opcode                        int
	aa, tc, rd, ra, ad, cd        bool
	question                      string
	answer, authority, additional []string
	edns                          string
	size                          int
}

func readReply(t *testing.T, packet []byte) reply {
	t.Helper()
	if packet == nil {
		return reply{none: true}
	}
	var m dnsmessage.Message
	if err := m.Unpack(packet); err != nil {
		t.Errorf("a reply cannot be read: %v: %x", err, packet)
		return reply{none: true}
	}
	r := reply{
		id: m.ID, code: m.RCode, opcode: int(m.OpCode), aa: m.Authoritative, tc: m.Truncated, rd: m.RecursionDesired,
		ra: m.RecursionAvailable, ad: m.AuthenticData, cd: m.CheckingDisabled, size: len(packet),
	}
	if !m.Response {
		t.Errorf("a reply does not say that it is one: %x", packet)
	}
	for _, q := range m.Questions {
		r.question += strings.ToLower(q.Name.String()) + q.Type.String() + q.Class.String()
	}
	r.answer, r.authority = normalized(m.Answers), normalized(m.Authorities)
	var additionals []dnsmessage.Resource
	for _, a := range m.Additionals {
		opt, ok := a.Body.(*dnsmessage.OPTResource)
		if !ok {
			additionals = append(additionals, a)
			continue
		}
		r.code |= dnsmessage.RCode(a.Header.TTL>>24) << 4
		r.edns = fmt.Sprintf("version %d, DO %v, size %d", a.Header.TTL>>16&0xFF, a.Header.DNSSECAllowed(), a.Header.Class)
		for _, option := range opt.Options {
			r.edns += fmt.Sprintf(", option %d %x", option.Code, option.Data)
		}
	}
	r.additional = normalized(additionals)
	return r
}

// normalized returns sorted text, with names in lower case.
func normalized(records []dnsmessage.Resource) []string {
	if len(records) == 0 {
		return nil
	}
	shown := show(records)
	for i, r := range records {
		if r.Header.Type != dnsmessage.TypeTXT {
			shown[i] = strings.ToLower(shown[i])
		}
	}
	slices.Sort(shown)
	return shown
}

func (r reply) String() string {
	if r.none {
		return "nothing"
	}
	type fields reply
	return fmt.Sprintf("%+v", fields(r))
}

func (r reply) isSame(other reply) bool {
	r.size, other.size = 0, 0
	return reflect.DeepEqual(r, other)
}

func newMessage(id uint16, flags uint16, counts [4]uint16, rest ...string) []byte {
	b := binary.BigEndian.AppendUint16(nil, id)
	b = binary.BigEndian.AppendUint16(b, flags)
	for _, n := range counts {
		b = binary.BigEndian.AppendUint16(b, n)
	}
	return append(b, strings.Join(rest, "")...)
}

func rawQuestion(name string, recordType, class uint16) string {
	b := append([]byte{}, labels(strings.FieldsFunc(name, func(r rune) bool { return r == '.' })...)...)
	b = binary.BigEndian.AppendUint16(b, recordType)
	return string(binary.BigEndian.AppendUint16(b, class))
}

func rawOPT(size uint16, version, flags byte, options string) string {
	b := append([]byte{0, 0, 41}, byte(size>>8), byte(size), 0, version, flags, 0)
	return string(binary.BigEndian.AppendUint16(b, uint16(len(options)))) + options
}

func comparedQuestions() (messages []comparedMessage) {
	for _, name := range comparedNames {
		for _, recordType := range comparedTypes {
			for _, way := range []struct {
				name, network string
				size          uint16
				do            byte
				limit         int
			}{
				{"udp", "udp", 0, 0, 512}, {"udp, size 1232", "udp", 1232, 0, 1232}, {"udp, size 4096, DO", "udp", 4096, 0x80, 4096},
				{"tcp", "tcp", 0, 0, 65535}, {"tcp, EDNS", "tcp", 512, 0, 65535},
			} {
				messages = append(messages, comparedMessage{
					what: fmt.Sprintf("%s %s over %s", name, recordType, way.name), network: way.network,
					packet: comparedQuestion(name, recordType, way.size, way.do), name: name, recordType: recordType, limit: way.limit,
				})
			}
		}
	}
	return messages
}

func comparedQuestion(name string, recordType dnsmessage.Type, size uint16, do byte) []byte {
	q := rawQuestion(name, uint16(recordType), 1)
	if size == 0 {
		return newMessage(1, 0, [4]uint16{1}, q)
	}
	return newMessage(1, 0, [4]uint16{1, 0, 0, 1}, q, rawOPT(size, 0, do, ""))
}

// unusualMessages are those that no ordinary client sends, and how each is sent has no
// influence, so UDP and TCP both get them.
func unusualMessages() (messages []comparedMessage) {
	www := rawQuestion("www.home.test", 1, 1)
	one, withOPT := [4]uint16{1}, [4]uint16{1, 0, 0, 1}
	address := string(rawName("www.home.test")) + "\x00\x01\x00\x01\x00\x00\x00\x3c\x00\x04\xc0\x00\x02\x01"
	opt := func(options string) string { return rawOPT(1232, 0, 0, options) }
	all := map[string][]byte{
		"recursion desired":            newMessage(1, 0x0100, one, www),
		"recursion desired, no zone":   newMessage(1, 0x0100, one, rawQuestion("www.elsewhere.example", 1, 1)),
		"checking disabled":            newMessage(1, 0x0010, one, www),
		"authentic data":               newMessage(1, 0x0020, one, www),
		"the reserved flag":            newMessage(1, 0x0040, one, www),
		"authoritative and truncated":  newMessage(1, 0x0600, one, www),
		"a response code":              newMessage(1, 0x0003, one, www),
		"opcode IQUERY":                newMessage(1, 1<<11, one, www),
		"opcode STATUS":                newMessage(1, 2<<11, one, www),
		"opcode NOTIFY":                newMessage(1, 4<<11, one, rawQuestion("home.test", 6, 1)),
		"opcode UPDATE":                newMessage(1, 5<<11, one, rawQuestion("home.test", 6, 1)),
		"opcode DSO":                   newMessage(1, 6<<11, [4]uint16{}),
		"opcode 15":                    newMessage(1, 15<<11, one, www),
		"no question":                  newMessage(1, 0, [4]uint16{}),
		"no question, with EDNS":       newMessage(1, 0, [4]uint16{0, 0, 0, 1}, opt("")),
		"two questions":                newMessage(1, 0, [4]uint16{2}, www, www),
		"a missing question":           newMessage(1, 0, one),
		"half a question":              newMessage(1, 0, one, www[:8]),
		"a pointer to itself":          newMessage(1, 0, one, "\xc0\x0c\x00\x01\x00\x01"),
		"a compressed question":        newMessage(1, 0, one, "\x03www\xc0\x04\x00\x01\x00\x01"),
		"a label of an unknown kind":   newMessage(1, 0, one, "\x41www\x00\x00\x01\x00\x01"),
		"bytes after the message":      newMessage(1, 0, one, www, "xyz"),
		"an answer in the query":       newMessage(1, 0, [4]uint16{1, 1}, www, address),
		"an authority in the query":    newMessage(1, 0, [4]uint16{1, 0, 1}, www, address),
		"an additional record":         newMessage(1, 0, withOPT, www, address),
		"class CH":                     newMessage(1, 0, one, rawQuestion("www.home.test", 1, 3)),
		"class CH, version.bind":       newMessage(1, 0, one, rawQuestion("version.bind", 16, 3)),
		"class HS":                     newMessage(1, 0, one, rawQuestion("www.home.test", 1, 4)),
		"class NONE":                   newMessage(1, 0, one, rawQuestion("www.home.test", 1, 254)),
		"class ANY":                    newMessage(1, 0, one, rawQuestion("www.home.test", 1, 255)),
		"class 0":                      newMessage(1, 0, one, rawQuestion("www.home.test", 1, 0)),
		"EDNS version 1":               newMessage(1, 0, withOPT, www, rawOPT(1232, 1, 0, "")),
		"EDNS size 0":                  newMessage(1, 0, withOPT, www, rawOPT(0, 0, 0, "")),
		"two OPT records":              newMessage(1, 0, [4]uint16{1, 0, 0, 2}, www, opt(""), opt("")),
		"an OPT record as an answer":   newMessage(1, 0, [4]uint16{1, 1}, www, opt("")),
		"an OPT record with a name":    newMessage(1, 0, withOPT, www, "\x01x", opt("")),
		"an unknown EDNS option":       newMessage(1, 0, withOPT, www, opt("\xfd\xe9\x00\x02hi")),
		"an EDNS option cut off":       newMessage(1, 0, withOPT, www, opt("\xfd\xe9\x00\x09hi")),
		"unknown EDNS flags":           newMessage(1, 0, withOPT, www, rawOPT(1232, 0, 0x7F, "")),
		"a cookie":                     newMessage(1, 0, withOPT, www, opt("\x00\x0a\x00\x08abcdefgh")),
		"a cookie that is too short":   newMessage(1, 0, withOPT, www, opt("\x00\x0a\x00\x03abc")),
		"NSID":                         newMessage(1, 0, withOPT, www, opt("\x00\x03\x00\x00")),
		"a client subnet":              newMessage(1, 0, withOPT, www, opt("\x00\x08\x00\x07\x00\x01\x18\x00\xc0\x00\x02")),
		"a TCP keepalive":              newMessage(1, 0, withOPT, www, opt("\x00\x0b\x00\x00")),
		"padding":                      newMessage(1, 0, withOPT, www, opt("\x00\x0c\x00\x04\x00\x00\x00\x00")),
		"a name with odd bytes":        newMessage(1, 0, one, rawQuestion("\x00\xff *", 1, 1)),
		"the longest name":             newMessage(1, 0, one, rawQuestion(strings.Repeat(strings.Repeat("a", 59)+".", 4)+"home.test", 1, 1)),
		"a name of 256 bytes":          newMessage(1, 0, one, rawQuestion(strings.Repeat(strings.Repeat("a", 61)+".", 4)+"home.test", 1, 1)),
		"a transfer without a key":     newMessage(1, 0, one, rawQuestion("home.test", 252, 1)),
		"a transfer of no zone":        newMessage(1, 0, one, rawQuestion("elsewhere.example", 252, 1)),
		"IXFR without a key or serial": newMessage(1, 0, one, rawQuestion("home.test", 251, 1)),
	}
	for _, recordType := range []uint16{0, 10, 41, 128, 249, 250, 253, 254, 65535} {
		all[fmt.Sprintf("type %d", recordType)] = newMessage(1, 0, one, rawQuestion("www.home.test", recordType, 1))
	}
	for _, what := range slices.Sorted(maps.Keys(all)) {
		for _, network := range []string{"udp", "tcp"} {
			messages = append(messages, comparedMessage{what: what, network: network, packet: all[what], limit: 65535})
		}
	}
	return messages
}

// exchangeOrNothing returns nil if the server ends the connection or stays silent.
func exchangeOrNothing(network, address string, packet []byte) ([]byte, error) {
	connection, err := net.Dial(network, address)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(30 * time.Second))
	if network == "tcp" {
		if _, err := connection.Write(framed(packet)); err != nil {
			return nil, err
		}
		response, err := readFrame(connection)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, err
		}
		return response, nil
	}
	// The answer to a second message shows that the server has had the first one.
	const probeID = 9
	for _, p := range [][]byte{packet, newMessage(probeID, 0, [4]uint16{1}, rawQuestion("home.test", 6, 1))} {
		if _, err := connection.Write(p); err != nil {
			return nil, err
		}
	}
	response := make([]byte, 65535)
	n, err := connection.Read(response)
	if err != nil {
		return nil, err
	}
	if binary.BigEndian.Uint16(response) == probeID {
		// That answer can overtake the one to the first message.
		connection.SetDeadline(time.Now().Add(2 * time.Second))
		if n, err = connection.Read(response); err != nil {
			return nil, nil
		}
	}
	return response[:n], nil
}

// startCompared gives both servers the same zones.
func startCompared(t *testing.T) (node *harness.Node, reference string) {
	t.Helper()
	node = harness.Start(t, harness.NewConfig(t))
	files := map[string]string{}
	for name, sets := range comparedZones {
		zone := createZone(t, node, client.ZoneSettings{Name: name})
		for _, set := range sets {
			createRecordSet(t, node, zone.Id, set)
		}
		files[name] = zoneFile(t, node, zone.Id, sets)
	}
	return node, harness.StartReference(t, files)
}

func zoneFile(t *testing.T, node *harness.Node, id string, sets []client.RecordSetSettings) string {
	t.Helper()
	response, err := node.AdminClient().GetZoneWithResponse(t.Context(), id)
	if err != nil || response.JSON200 == nil {
		t.Fatalf("reading a zone: %v", err)
	}
	zone := *response.JSON200
	dot := func(name string) string { return strings.TrimSuffix(name, ".") + "." }
	var b strings.Builder
	soa := zone.Soa
	fmt.Fprintf(&b, "%s %d IN SOA %s %s %d %d %d %d %d\n", dot(zone.Name), *soa.Ttl, dot(*soa.PrimaryServer), dot(*soa.Mailbox),
		zone.Serial, *soa.Refresh, *soa.Retry, *soa.Expire, *soa.NegativeTtl)
	for _, set := range sets {
		for _, value := range set.Values {
			fmt.Fprintf(&b, "%s %d IN %s %s\n", dot(set.Name), set.Ttl, set.Type, value)
		}
	}
	return b.String()
}

func TestAnswersAreThoseOfAReferenceServer(t *testing.T) {
	t.Parallel()
	node, reference := startCompared(t)
	ask := func(address string) asker {
		return func(network string, packet []byte) reply {
			response, err := exchangeOrNothing(network, address, packet)
			if err != nil {
				t.Errorf("no exchange with %s: %v: %x", address, err, packet)
			}
			return readReply(t, response)
		}
	}
	askNode, askReference := ask(node.DNSAddresses[0]), ask(reference)

	var mu sync.Mutex
	used := map[string]bool{}
	var running errgroup.Group
	// A client can have 64 connections. Few of these wait for a server that stays silent.
	running.SetLimit(32)
	for _, m := range append(comparedQuestions(), unusualMessages()...) {
		running.Go(func() error {
			c := comparison{comparedMessage: m, askNode: askNode, askReference: askReference}
			c.ours, c.theirs = askNode(m.network, m.packet), askReference(m.network, m.packet)
			want := c.theirs
			var applied []string
			for _, d := range differences {
				if d.applies(c) {
					before := want
					d.change(c, &want)
					if !want.isSame(before) {
						applied = append(applied, d.what)
					}
				}
			}
			if !c.ours.isSame(want) {
				t.Errorf("%s (%s)\nCadastre  %s\nreference %s\nexpected  %s\nbecause of %q", m.what, m.network, c.ours, c.theirs, want, applied)
			}
			if c.ours.size > m.limit {
				t.Errorf("%s: the reply has %d bytes, and the client takes %d", m.what, c.ours.size, m.limit)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, what := range applied {
				used[what] = true
			}
			return nil
		})
	}
	running.Wait()
	for _, d := range differences {
		if !used[d.what] {
			t.Errorf("there is no such difference any more: %s", d.what)
		}
	}
}
