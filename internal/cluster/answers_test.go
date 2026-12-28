package cluster

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/forward"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

type bodies = []dnsmessage.ResourceBody

type storedAnswer struct {
	name       string
	recordType dnsmessage.Type
	want       bodies
}

var name = dnsmessage.MustNewName

// firstAnswers are for what every file in testdata has.
var firstAnswers = []storedAnswer{
	{"hp printer.home.example.", dnsmessage.TypeA, bodies{
		&dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}},
		&dnsmessage.AResource{A: [4]byte{192, 0, 2, 2}},
	}},
	{"www.home.example.", dnsmessage.TypeAAAA, bodies{
		&dnsmessage.AAAAResource{AAAA: [16]byte{0: 0x20, 1: 0x01, 2: 0x0d, 3: 0xb8, 15: 1}},
		&dnsmessage.AAAAResource{AAAA: [16]byte{10: 0xff, 11: 0xff, 12: 192, 14: 2, 15: 1}},
	}},
	{"any.home.example.", dnsmessage.TypeCNAME, bodies{
		&dnsmessage.CNAMEResource{CNAME: name("HP Printer.home.example.")},
	}},
	{"home.example.", dnsmessage.TypeMX, bodies{
		&dnsmessage.MXResource{Pref: 10, MX: name("Mail.home.example.")},
	}},
	{"text.home.example.", dnsmessage.TypeTXT, bodies{
		&dnsmessage.TXTResource{TXT: []string{"two words", "\"quoted\"; \xc3\xa9"}},
		&dnsmessage.TXTResource{TXT: []string{""}},
		&dnsmessage.TXTResource{TXT: []string{"bare"}},
	}},
	{"lab.home.example.", dnsmessage.TypeNS, bodies{
		&dnsmessage.NSResource{NS: name("ns.lab.home.example.")},
	}},
}

// laterAnswers are for what came later, which older snapshots lack.
var laterAnswers = []storedAnswer{
	{"_sip._tcp.home.example.", dnsmessage.TypeSRV, bodies{
		&dnsmessage.SRVResource{Weight: 5, Port: 5060, Target: name("Sip.home.example.")},
	}},
	{"types.home.example.", 257, bodies{
		&dnsmessage.UnknownResource{Type: 257, Data: []byte("\x00\x05issueca.example.net")},
	}},
	{"types.home.example.", dnsmessage.TypeHTTPS, bodies{
		&dnsmessage.HTTPSResource{SVCBResource: dnsmessage.SVCBResource{
			Priority: 1, Target: name("."),
			Params: []dnsmessage.SVCParam{{Key: 1, Value: []byte("\x02h2\x02h3")}, {Key: 3, Value: []byte{0x20, 0xfb}}},
		}},
	}},
	{"types.home.example.", 44, bodies{
		&dnsmessage.UnknownResource{Type: 44, Data: []byte("\x04\x01\x00\x11\x22\x33\x44\x55\x66\x77\x88\x99\xaa\xbb\xcc\xdd\xee\xff\x00\x11\x22\x33")},
	}},
	{"types.home.example.", 35, bodies{
		&dnsmessage.UnknownResource{Type: 35, Data: []byte("\x00\x64\x00\x0a\x01s\x07SIP+D2U\x00\x00")},
	}},
	{"7.2.0.192.in-addr.arpa.", dnsmessage.TypePTR, bodies{
		&dnsmessage.PTRResource{PTR: name("Reverse.owned.example.")},
	}},
	{"8.2.0.192.in-addr.arpa.", dnsmessage.TypePTR, bodies{
		&dnsmessage.PTRResource{PTR: name("hand.owned.example.")},
	}},
}

// checkStoredAnswers checks what the values in testdata mean in DNS, because the
// zones only show them as written. It decodes with another library than the
// server's, so that an upgrade of that one cannot change both sides.
func checkStoredAnswers(t *testing.T, from string, store zones.Reader, answers []storedAnswer) {
	t.Helper()
	listener, err := wire.Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	access, log := settings.NewStore(), slog.New(slog.DiscardHandler)
	served := make(chan error, 1)
	go func() {
		served <- listener.Serve(ctx, wire.Handlers{Query: query.Handler(access, store, filtering.NewStore(networks.NewStore(nil)), nil, forward.New(ctx, access, events.NewStream(), log))}, log)
	}()
	defer func() {
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()

	for _, test := range answers {
		response := ask(t, listener.Addr(), dnsmessage.Question{Name: name(test.name), Type: test.recordType, Class: dnsmessage.ClassINET})
		records := response.Answers
		if test.recordType == dnsmessage.TypeNS {
			records = response.Authorities
		}
		var got bodies
		for _, r := range records {
			got = append(got, r.Body)
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("from the %s, %s %s answers %#v, want %#v", from, test.name, test.recordType, got, test.want)
		}
	}
}

func ask(t *testing.T, address string, question dnsmessage.Question) dnsmessage.Message {
	t.Helper()
	packet, err := (&dnsmessage.Message{Questions: []dnsmessage.Question{question}}).Pack()
	if err != nil {
		t.Fatal(err)
	}
	connection, err := net.Dial("udp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := connection.Write(packet); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 512)
	size, err := connection.Read(buffer)
	if err != nil {
		t.Fatal(err)
	}
	var response dnsmessage.Message
	if err := response.Unpack(buffer[:size]); err != nil {
		t.Fatal(err)
	}
	return response
}
