package wire

import (
	"slices"
	"strings"
	"testing"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"

	"github.com/North-Lab/cadastre/internal/fuzztest"
)

// overTheWire returns the data as it arrives in a message.
func overTheWire(t *testing.T, data Data) Data {
	t.Helper()
	m := dns.Msg{Answer: []dns.RR{data.record("a.example.", 60)}}
	if err := m.Pack(); err != nil {
		t.Fatal(err)
	}
	got := dns.Msg{Data: m.Data}
	if err := got.Unpack(); err != nil {
		t.Fatal(err)
	}
	return fromRRs(got.Answer)[0].Data
}

func TestReceivedDataIsWrittenInZoneFileSyntax(t *testing.T) {
	t.Parallel()
	check := func(recordType Type, text, want string) {
		t.Helper()
		data, err := ParseData(recordType, text)
		if err != nil {
			t.Fatal(err)
		}
		written, err := overTheWire(t, data).Format()
		if err != nil {
			t.Errorf("%s %s: %v", recordType, text, err)
			return
		}
		if again, err := ParseData(recordType, written); err != nil || !again.Equal(data) {
			t.Errorf("%s %s is written as %s: %v", recordType, text, written, err)
		}
		if want != "" && written != want {
			t.Errorf("%s %s is written as %s, want %s", recordType, text, written, want)
		}
	}
	for recordType, help := range storedTypes {
		check(recordType, help.example, "")
	}
	for _, test := range []struct {
		recordType Type
		text, want string
	}{
		{TypeA, "192.0.2.1", "192.0.2.1"},
		{TypeAAAA, "2001:DB8:0::1", "2001:db8::1"},
		{TypeAAAA, "::ffff:192.0.2.1", ""},
		{TypeCNAME, "Www.example.", "Www.example."},
		{TypeCNAME, `HP\032Printer.example.`, `HP\032Printer.example.`},
		{TypeCNAME, `a\"b\;c\@\$\(\).example.`, ""},
		{TypeMX, "0 .", "0 ."},
		{TypeTXT, `"heritage=external-dns,owner=lab"`, `"heritage=external-dns,owner=lab"`},
		{TypeTXT, `"two words" "\"quoted\"; \\ \195\169" ""`, `"two words" "\"quoted\"; \\ \195\169" ""`},
		{TypeCAA, `0 issue "ca.example; a=\"b\" \\ \195"`, ""},
		{Type(dns.TypeURI), `10 1 "https://a.example/\"b\" \\"`, ""},
		{Type(dns.TypeHINFO), `"a b" "\"c\""`, ""},
		{Type(dns.TypeRP), `joe\.n\032orth.example. .`, ""},
		{Type(dns.TypeNAPTR), `100 10 "u" "E2U+sip" "!^.*$!sip:a\\1@example!" .`, ""},
		{Type(dns.TypeSVCB), `1 a\032b.example. alpn="h2,h3" port=1 ech=AQID ipv4hint=192.0.2.1 key900="a b"`, ""},
	} {
		check(test.recordType, test.text, test.want)
	}
}

func TestNameIsWrittenInZoneFileSyntax(t *testing.T) {
	t.Parallel()
	for name, want := range map[Name]string{
		"Www.example.":        "Www.example.",
		"*.example.":          "*.example.",
		"HP Printer.example.": `HP\032Printer.example.`,
		"\xe9.example.":       `\233.example.`,
		".":                   ".",
	} {
		got := name.ZoneFileText()
		if again, err := ParseName(got); got != want || err != nil || again != name {
			t.Errorf("%q is written as %s, want %s, and read as %q, %v", name, got, want, again, err)
		}
	}
}

func TestValuesThatMeanTheSameAreWrittenTheSame(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		data Data
		want string
	}{
		{overTheWire(t, must(ParseData(TypeMX, "10 Mail.Example."))), "10 mail.example."},
		{overTheWire(t, must(ParseData(TypeTXT, `"Two words"`))), `"Two words"`},
		{Data{rr: &dns.RFC3597{RFC3597: rdata.RFC3597{RRType: 64999, Data: "00ff"}}}, `\# 2 00ff`},
		{Data{rr: &dns.NSEC{NSEC: rdata.NSEC{NextDomain: "A.", TypeBitMap: []uint16{dns.TypeA}}}}, `\# 6 016100000140`},
	} {
		if got := test.data.Canonical(); got != test.want {
			t.Errorf("%s is written as %s, want %s", test.data.Type(), got, test.want)
		}
	}
}

func must(data Data, err error) Data {
	if err != nil {
		panic(err)
	}
	return data
}

// Any server can send any bytes, so writing them must not fail in a new way.
func FuzzCanonicalText(f *testing.F) {
	for recordType, help := range storedTypes {
		message := must(ParseData(recordType, help.example)).canonical
		f.Add(uint16(recordType), []byte(message[dns.MsgPrefixSize+dns.MsgHeaderSize+11:]))
	}
	f.Add(uint16(64999), []byte{0, 0xff})
	f.Fuzz(func(t *testing.T, recordType uint16, data []byte) {
		fuzztest.EndIfHung(t)
		if len(data) > 1000 {
			return
		}
		message := slices.Concat(make([]byte, dns.MsgPrefixSize), []byte{0, 1, 0x80, 0, 0, 0, 0, 1, 0, 0, 0, 0},
			[]byte{0, byte(recordType >> 8), byte(recordType), 0, 1, 0, 0, 0, 60, byte(len(data) >> 8), byte(len(data))}, data)
		m := &dns.Msg{Data: message}
		if checkNames(message[dns.MsgPrefixSize:]) != nil || m.Unpack() != nil {
			return
		}
		for _, r := range fromRRs(m.Answer) {
			text := r.Data.Canonical()
			if text == "" || strings.ContainsAny(text, "\r\n") {
				t.Errorf("%s %x is written as %q", r.Data.Type(), data, text)
			}
			if !r.Data.Type().IsStored() || strings.HasPrefix(text, `\#`) {
				continue
			}
			if again, err := ParseData(r.Data.Type(), text); err != nil {
				t.Errorf("%s %x is written as %q, which cannot be read: %v", r.Data.Type(), data, text, err)
			} else if again.Canonical() != text {
				t.Errorf("%s %x is written as %q, and that is read as %q", r.Data.Type(), data, text, again.Canonical())
			}
		}
	})
}
