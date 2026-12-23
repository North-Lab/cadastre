package test

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const (
	digest32 = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	digest20 = "000102030405060708090a0b0c0d0e0f10111213"
)

// recordTypes has a value of each type that a record set can have, and its data
// in a DNS message, written out by hand from the RFC that defines the type.
var recordTypes = []struct {
	name   string
	number dnsmessage.Type
	value  string
	data   string
}{
	{"A", 1, "192.0.2.1", "\xc0\x00\x02\x01"},
	{"NS", 2, "a.example.", labels("a", "example")},
	{"MD", 3, "a.example.", labels("a", "example")},
	{"MF", 4, "a.example.", labels("a", "example")},
	{"CNAME", 5, "a.example.", labels("a", "example")},
	{"MB", 7, "a.example.", labels("a", "example")},
	{"MG", 8, `joe\.north.example.`, labels("joe.north", "example")},
	{"MR", 9, `joe\.north.example.`, labels("joe.north", "example")},
	{"PTR", 12, `HP\032Printer.example.`, labels("HP Printer", "example")},
	{"HINFO", 13, `"PC (big)" Linux`, "\x08PC (big)\x05Linux"},
	{"MINFO", 14, `joe\.north.example. b\.c.example.`, labels("joe.north", "example") + labels("b.c", "example")},
	{"MX", 15, "10 a.example.", "\x00\x0a" + labels("a", "example")},
	{"TXT", 16, `"a;b" "\"c\" \\ \195\169"`, "\x03a;b" + "\x08\"c\" \\ \xc3\xa9"},
	{"RP", 17, `joe\.north.example. a.example.`, labels("joe.north", "example") + labels("a", "example")},
	{"AFSDB", 18, "1 a.example.", "\x00\x01" + labels("a", "example")},
	{"X25", 19, "311061700956", "\x0c311061700956"},
	{"ISDN", 20, `"150862028003217" "004"`, "\x0f150862028003217\x03004"},
	{"RT", 21, "10 a.example.", "\x00\x0a" + labels("a", "example")},
	{"NSAP-PTR", 23, "a.example.", labels("a", "example")},
	{"KEY", 25, "256 3 13 AQID", "\x01\x00\x03\x0d\x01\x02\x03"},
	{"PX", 26, "10 a.example. b.example.", "\x00\x0a" + labels("a", "example") + labels("b", "example")},
	{"GPOS", 27, "-32.6882 116.8652 10.0", "\x08-32.6882\x08116.8652\x0410.0"},
	{"AAAA", 28, "2001:db8::1", "\x20\x01\x0d\xb8" + strings.Repeat("\x00", 11) + "\x01"},
	{"LOC", 29, "42 21 54 N 71 6 18 W -24m 30m", "\x00\x33\x16\x13" + "\x89\x17\x2d\xd0" + "\x70\xbe\x15\xf0" + "\x00\x98\x8d\x20"},
	{"EID", 31, "0102 03ff", "\x01\x02\x03\xff"},
	{"NIMLOC", 32, "0102 03ff", "\x01\x02\x03\xff"},
	{"SRV", 33, "0 5 5060 a.example.", "\x00\x00\x00\x05\x13\xc4" + labels("a", "example")},
	{"NAPTR", 35, `100 50 "s" "http+I2L+I2C+I2R" "" _http._tcp.example.`, "\x00\x64\x00\x32\x01s\x10http+I2L+I2C+I2R\x00" + labels("_http", "_tcp", "example")},
	{"KX", 36, "10 a.example.", "\x00\x0a" + labels("a", "example")},
	{"CERT", 37, "PGP 1 13 AQID", "\x00\x03\x00\x01\x0d\x01\x02\x03"},
	{"DNAME", 39, "a.example.", labels("a", "example")},
	{"DS", 43, "60485 13 2 " + digest32, "\xec\x45\x0d\x02" + unhex(digest32)},
	{"SSHFP", 44, "4 2 " + digest32, "\x04\x02" + unhex(digest32)},
	{"DNSKEY", 48, "257 3 13 AQID BAUG", "\x01\x01\x03\x0d\x01\x02\x03\x04\x05\x06"},
	{"DHCID", 49, "AAIB Y2/A", "\x00\x02\x01\x63\x6f\xc0"},
	{"TLSA", 52, "3 1 1 " + digest32, "\x03\x01\x01" + unhex(digest32)},
	{"SMIMEA", 53, "3 1 1 " + digest32, "\x03\x01\x01" + unhex(digest32)},
	{"HIP", 55, "2 200100107B1A74DF365639CC39F1D578 AQID a.example. b.example.", "\x10\x02\x00\x03" + unhex("200100107B1A74DF365639CC39F1D578") + "\x01\x02\x03" + labels("a", "example") + labels("b", "example")},
	{"NINFO", 56, `"ok"`, "\x02ok"},
	{"RKEY", 57, "0 3 13 AQID", "\x00\x00\x03\x0d\x01\x02\x03"},
	{"TALINK", 58, "a.example. b.example.", labels("a", "example") + labels("b", "example")},
	{"CDS", 59, "0 0 0 00", "\x00\x00\x00\x00\x00"},
	{"CDNSKEY", 60, "0 3 0 AA==", "\x00\x00\x03\x00\x00"},
	{"OPENPGPKEY", 61, "AQID BAUG", "\x01\x02\x03\x04\x05\x06"},
	{"CSYNC", 62, "66 3 NS A AAAA", "\x00\x00\x00\x42\x00\x03\x00\x04\x60\x00\x00\x08"},
	{"SVCB", 64, `1 a.example. port=853 alpn="dot,h2" mandatory=port`, "\x00\x01" + labels("a", "example") + "\x00\x00\x00\x02\x00\x03" + "\x00\x01\x00\x07\x03dot\x02h2" + "\x00\x03\x00\x02\x03\x55"},
	{"HTTPS", 65, "1 . ipv4hint=192.0.2.1 key667=hello alpn=h3", "\x00\x01\x00" + "\x00\x01\x00\x03\x02h3" + "\x00\x04\x00\x04\xc0\x00\x02\x01" + "\x02\x9b\x00\x05hello"},
	{"DSYNC", 66, "CDS NOTIFY 5359 a.example.", "\x00\x3b\x01\x14\xef" + labels("a", "example")},
	{"SPF", 99, `"v=spf1 -all"`, "\x0bv=spf1 -all"},
	{"UINFO", 100, `"Joe North"`, "\x09Joe North"},
	{"UID", 101, "1000", "\x00\x00\x03\xe8"},
	{"GID", 102, "1000", "\x00\x00\x03\xe8"},
	{"NID", 104, "10 0014:4fff:ff20:ee64", "\x00\x0a\x00\x14\x4f\xff\xff\x20\xee\x64"},
	{"L32", 105, "10 192.0.2.1", "\x00\x0a\xc0\x00\x02\x01"},
	{"L64", 106, "10 2001:0DB8:1140:1000", "\x00\x0a\x20\x01\x0d\xb8\x11\x40\x10\x00"},
	{"LP", 107, "10 a.example.", "\x00\x0a" + labels("a", "example")},
	{"EUI48", 108, "00-00-5e-00-53-2a", "\x00\x00\x5e\x00\x53\x2a"},
	{"EUI64", 109, "00-00-5e-ef-10-00-00-2a", "\x00\x00\x5e\xef\x10\x00\x00\x2a"},
	{"URI", 256, `10 1 "https://a.example/?q=\"x\""`, "\x00\x0a\x00\x01https://a.example/?q=\"x\""},
	{"CAA", 257, `0 issue "ca.example; policy=\"ev\""`, "\x00\x05issueca.example; policy=\"ev\""},
	{"URI", 256, `10 1 "` + strings.Repeat("a", 300) + `"`, "\x00\x0a\x00\x01" + strings.Repeat("a", 300)},
	{"CAA", 257, `0 issue "` + strings.Repeat("a", 300) + `"`, "\x00\x05issue" + strings.Repeat("a", 300)},
	{"AVC", 258, `"app-name:x"`, "\x0aapp-name:x"},
	{"RESINFO", 261, `"qnamemin" "exterr=15"`, "\x08qnamemin\x09exterr=15"},
	{"WALLET", 262, `"BTC" "x"`, "\x03BTC\x01x"},
	{"CLA", 263, `"x"`, "\x01x"},
	{"IPN", 264, "4294967297", "\x00\x00\x00\x01\x00\x00\x00\x01"},
	{"TA", 32768, "1 13 1 " + digest20, "\x00\x01\x0d\x01" + unhex(digest20)},
	{"DLV", 32769, "1 13 1 " + digest20, "\x00\x01\x0d\x01" + unhex(digest20)},
	{"DELEG", 65432, "server-name=b.example. server-ipv4=192.0.2.1", "\x00\x01\x00\x04\xc0\x00\x02\x01" + "\x00\x03\x00\x0b" + labels("b", "example")},
	{"DELEGPARAM", 65433, "server-ipv4=192.0.2.1", "\x00\x01\x00\x04\xc0\x00\x02\x01"},
}

func unhex(digits string) string {
	data, err := hex.DecodeString(digits)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// rawAnswers returns the data of each answer as the bytes on the wire.
func rawAnswers(t *testing.T, node *harness.Node, name string, recordType dnsmessage.Type) [][]byte {
	t.Helper()
	packet := exchange(t, "tcp", node.DNSAddresses[0], question{name: name, recordType: recordType}.pack(t))
	var parser dnsmessage.Parser
	if _, err := parser.Start(packet); err != nil {
		t.Fatal(err)
	}
	if err := parser.SkipAllQuestions(); err != nil {
		t.Fatal(err)
	}
	var answers [][]byte
	for {
		header, err := parser.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			return answers
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Type != recordType {
			t.Errorf("%s type %d answers with type %d", name, recordType, header.Type)
		}
		body, err := parser.UnknownResource()
		if err != nil {
			t.Fatal(err)
		}
		answers = append(answers, body.Data)
	}
}

func TestEveryTypeIsStoredAsWrittenAndServed(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.test"})
	var stored []client.RecordSet
	nameOf := func(row int) string { return fmt.Sprintf("row%d.home.test.", row) }
	for row, test := range recordTypes {
		response, err := node.AdminClient().CreateRecordSetWithResponse(t.Context(), zone.Id, recordSet(nameOf(row), test.name, 60, test.value))
		if err != nil {
			t.Fatal(err)
		}
		if response.JSON201 == nil {
			t.Errorf("%s %s: %s", test.name, test.value, response.Body)
			continue
		}
		stored = append(stored, *response.JSON201)
		if got := response.JSON201.Values; !reflect.DeepEqual(got, []string{test.value}) {
			t.Errorf("%s %s reads as %q", test.name, test.value, got)
		}
	}
	check := func(when string) {
		for row, test := range recordTypes {
			// The zone delegates what is below an NS, and refers the client.
			if test.name == "NS" {
				continue
			}
			got := rawAnswers(t, node, nameOf(row), test.number)
			if len(got) != 1 || !bytes.Equal(got[0], []byte(test.data)) {
				t.Errorf("%s, %s %s answers %x, want %x", when, test.name, test.value, got, test.data)
			}
		}
	}
	check("at first")
	node.Restart()
	check("after a restart")
	if got := listRecordSets(t, node, zone.Id); len(got) != len(stored) {
		t.Errorf("after a restart there are %d record sets, want %d", len(got), len(stored))
	}
}
