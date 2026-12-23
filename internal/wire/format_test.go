package wire

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"maps"
	"reflect"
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
		"Www.example.":                  "Www.example.",
		"*.example.":                    "*.example.",
		"HP Printer.example.":           `HP\032Printer.example.`,
		"\xe9.example.":                 `\233.example.`,
		"a\r\n\u0085\x7f\xffb.example.": `a\013\010\194\133\127\255b.example.`,
		".":                             ".",
	} {
		got := name.ZoneFileText()
		if again, err := ParseName(got); got != want || err != nil || again != name {
			t.Errorf("%q is written as %s, want %s, and read as %q, %v", name, got, want, again, err)
		}
	}
}

func TestNameIsLoggedInZoneFileSyntax(t *testing.T) {
	t.Parallel()
	for name, want := range map[Name]string{
		"www.example.":                  "www.example.",
		"a\r\n\u0085\x7f\xffb.example.": `a\013\010\194\133\127\255b.example.`,
	} {
		var line bytes.Buffer
		slog.New(slog.NewJSONHandler(&line, nil)).Info("", "name", name)
		var logged struct{ Name string }
		if err := json.Unmarshal(line.Bytes(), &logged); err != nil || logged.Name != want {
			t.Errorf("%q is logged as %s, want %s, %v", name, line.Bytes(), want, err)
		}
	}
}

func TestValuesThatMeanTheSameAreWrittenTheSame(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		data Data
		want string
	}{
		{overTheWire(t, Must(ParseData(TypeMX, "10 Mail.Example."))), "10 mail.example."},
		{overTheWire(t, Must(ParseData(TypeTXT, `"Two words"`))), `"Two words"`},
		{Data{rr: &dns.RFC3597{RFC3597: rdata.RFC3597{RRType: 64999, Data: "00ff"}}}, `\# 2 00ff`},
		{Data{rr: &dns.NSEC{NSEC: rdata.NSEC{NextDomain: "A.", TypeBitMap: []uint16{dns.TypeA}}}}, `\# 6 016100000140`},
	} {
		if got := test.data.Canonical(); got != test.want {
			t.Errorf("%s is written as %s, want %s", test.data.Type(), got, test.want)
		}
	}
}

func isPrintable(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r > '~' })
}

// receivedData returns the data of a record as a server sent it, or false if it is refused.
func receivedData(recordType uint16, data []byte) (Data, bool) {
	message := slices.Concat(make([]byte, dns.MsgPrefixSize), []byte{0, 1, 0x80, 0, 0, 0, 0, 1, 0, 0, 0, 0},
		[]byte{0, byte(recordType >> 8), byte(recordType), 0, 1, 0, 0, 0, 60, byte(len(data) >> 8), byte(len(data))}, data)
	m := &dns.Msg{Data: message}
	if checkNames(message[dns.MsgPrefixSize:]) != nil || m.Unpack() != nil {
		return Data{}, false
	}
	return fromRRs(m.Answer)[0].Data, true
}

func TestMalformedValuesAreWrittenAsDifferentPrintableLines(t *testing.T) {
	t.Parallel()
	const unordered = "\x00\x03\x00\x02\x00\x35\x00\x01\x00\x03\x02h2"
	service := func(name string) string { return "\x00\x01" + name + unordered }
	withALPN := func(ids string) string {
		return "\x00\x01\x00\x00\x03\x00\x02\x00\x35\x00\x01" + string([]byte{0, byte(len(ids))}) + ids
	}
	delegation := func(names string) string {
		return "\x00\x03" + string([]byte{0, byte(len(names))}) + names + "\x00\x01\x00\x04\xc0\x00\x02\x01"
	}
	option := func(code byte, data string) string { return string([]byte{0, code, 0, byte(len(data))}) + data }
	const subnetOfNoFamily = "\x00\x08\x00\x04\x00\x00\x00\x00"
	for _, test := range []struct {
		recordType uint16
		values     []string
	}{
		{dns.TypeOPT, []string{
			subnetOfNoFamily, option(8, "\x00\x00\x18\x00"), option(8, "\x00\x00\x00\x18"), subnetOfNoFamily + subnetOfNoFamily,
			subnetOfNoFamily + option(8, "\x00\x01\x00\x00"), subnetOfNoFamily + option(8, "\x00\x02\x00\x00"),
			subnetOfNoFamily + option(3, "\r"), option(3, "\r") + subnetOfNoFamily, subnetOfNoFamily + option(3, "\n"),
			subnetOfNoFamily + option(4, "\r"), subnetOfNoFamily + option(15, "\x00\x00\r"), subnetOfNoFamily + option(15, "\x00\x00\""),
			subnetOfNoFamily + option(18, "\x01\r\x00"), subnetOfNoFamily + option(18, "\x01,\x00"),
			subnetOfNoFamily + option(19, "\x01\x00\x01"), subnetOfNoFamily + option(19, "\x01\x00\x02"),
			subnetOfNoFamily + option(99, "\r"), subnetOfNoFamily + option(100, "\r"),
		}},
		{dns.TypeHTTPS, []string{
			service("\x01\r\x00"), service("\x01\n\x00"), service("\x01\x00\x00"), service("\x01\t\x00"), service("\x01\x7f\x00"),
			service("\x01\x85\x00"), service("\x02\xc2\x85\x00"), service("\x04\\013\x00"), service("\x01 \x00"), service("\x00"),
			withALPN(""), withALPN("\x00"), withALPN("\x00\x00"),
		}},
		{dns.TypeSVCB, []string{service("\x03a\nb\x00"), service("\x03a\rb\x00"), service("\x01a\x01b\x00")}},
		{dns.TypeDELEG, []string{
			delegation("\x01a\x02,b\x00"), delegation("\x01a\x00\x01b\x00"), delegation("\x01\r\x00"), delegation("\x01\n\x00"),
		}},
	} {
		written := map[string]string{}
		for _, value := range test.values {
			data, ok := receivedData(test.recordType, []byte(value))
			if !ok {
				t.Errorf("%s %q is refused", Type(test.recordType), value)
				continue
			}
			text := data.Canonical()
			if !strings.HasPrefix(text, `\# (malformed `) || !isPrintable(text) {
				t.Errorf("%s %q is written as %q", data.Type(), value, text)
			}
			if other, taken := written[text]; taken {
				t.Errorf("%s %q and %q are both written as %q", data.Type(), other, value, text)
			}
			written[text] = value
		}
	}
}

func TestMailboxWithANULByteIsNotWrittenAsOneWithADot(t *testing.T) {
	t.Parallel()
	written := map[string]string{}
	for _, mailbox := range []string{"\x01a\x01b\x00", "\x03a.b\x00", "\x03a\x00b\x00"} {
		data, ok := receivedData(dns.TypeSOA, []byte("\x00"+mailbox+strings.Repeat("\x00", 20)))
		if !ok {
			t.Fatalf("%q is refused", mailbox)
		}
		soa, _ := data.SOA()
		text := soa.Mailbox.ZoneFileText()
		if other, taken := written[text]; taken {
			t.Errorf("%q and %q are both written as %s", other, mailbox, text)
		}
		written[text] = mailbox
	}
}

func TestNamesWithControlCharactersAreWrittenAsPrintableLines(t *testing.T) {
	t.Parallel()
	const label = "a\x00\t\r\n\x1b\x7f\x85\xffb"
	const name, written = label + ".example.", `a\000\009\013\010\027\127\133\255b.example.`
	onTheWire := raw(label, "example")
	delegation := slices.Concat([]byte{0, 3, 0, byte(len(onTheWire))}, onTheWire)
	// An empty record of these types has no names to replace.
	received := map[uint16][]byte{
		dns.TypeHIP:        slices.Concat([]byte{1, 0, 0, 2}, make([]byte, 3), onTheWire, onTheWire),
		dns.TypeDELEG:      delegation,
		dns.TypeDELEGPARAM: delegation,
	}
	for _, recordType := range slices.Sorted(maps.Keys(dns.TypeToRR)) {
		rr := dns.TypeToRR[recordType]()
		if help, ok := storedTypes[Type(recordType)]; ok {
			rr = Must(ParseData(Type(recordType), help.example)).rr
		} else if value, ok := received[recordType]; ok {
			data, ok := receivedData(recordType, value)
			if !ok {
				t.Errorf("%s %x is refused", Type(recordType), value)
				continue
			}
			rr = data.rr
		}
		canHaveName, hasName := false, false
		eachField(reflect.ValueOf(rr), func(_ reflect.Value, tag string) {
			canHaveName = canHaveName || slices.Contains([]string{"name", "cname", "mname", "infos"}, tag)
		})
		eachName(rr, func(string, bool) (string, error) { hasName = true; return name, nil })
		if !hasName {
			if canHaveName {
				t.Errorf("%s has no name in this test, so it needs an example", Type(recordType))
			}
			continue
		}
		if text := (Data{rr: rr}).Canonical(); !isPrintable(text) {
			t.Errorf("%s is written as %q", Type(recordType), text)
		}
		if text := malformedText(rr); !isPrintable(text) || !strings.Contains(text, written) {
			t.Errorf("a malformed %s is written as %q", Type(recordType), text)
		}
	}
}

func TestEveryOptionThatIsReadIsWrittenAsAPrintableLine(t *testing.T) {
	t.Parallel()
	for _, code := range append(slices.Collect(maps.Keys(dns.CodeToRR)), 99) {
		wasRead := false
		for size := range 24 {
			for _, fill := range []byte{0, 1, '\r', 0xff} {
				option := slices.Concat([]byte{byte(code >> 8), byte(code), 0, byte(size)}, bytes.Repeat([]byte{fill}, size))
				data, ok := receivedData(dns.TypeOPT, option)
				if !ok {
					continue
				}
				wasRead = true
				if text := data.Canonical(); !isPrintable(text) {
					t.Errorf("the option %x is written as %q", option, text)
				}
			}
		}
		if !wasRead {
			t.Errorf("the option %d is never read in this test, so it needs an example", code)
		}
	}
}

// Any server can send any bytes, so writing them must not fail in a new way.
func FuzzCanonicalText(f *testing.F) {
	for recordType, help := range storedTypes {
		message := Must(ParseData(recordType, help.example)).canonical
		f.Add(uint16(recordType), []byte(message[dns.MsgPrefixSize+dns.MsgHeaderSize+11:]))
	}
	f.Add(uint16(64999), []byte{0, 0xff})
	f.Fuzz(func(t *testing.T, recordType uint16, data []byte) {
		fuzztest.EndIfHung(t)
		if len(data) > 1000 {
			return
		}
		value, ok := receivedData(recordType, data)
		if !ok {
			return
		}
		text := value.Canonical()
		if text == "" || !isPrintable(text) {
			t.Errorf("%s %x is written as %q", value.Type(), data, text)
		}
		if !value.Type().IsStored() || strings.HasPrefix(text, `\#`) {
			return
		}
		if again, err := ParseData(value.Type(), text); err != nil {
			t.Errorf("%s %x is written as %q, which cannot be read: %v", value.Type(), data, text, err)
		} else if again.Canonical() != text {
			t.Errorf("%s %x is written as %q, and that is read as %q", value.Type(), data, text, again.Canonical())
		}
	})
}
