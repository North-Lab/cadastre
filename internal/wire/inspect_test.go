package wire

import (
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"codeberg.org/miekg/dns"

	"github.com/North-Lab/cadastre/internal/fuzztest"
)

var raw = fuzztest.RawName

func message(questions, records uint16, parts ...[]byte) []byte {
	header := make([]byte, 12)
	binary.BigEndian.PutUint16(header[4:], questions)
	binary.BigEndian.PutUint16(header[10:], records)
	return append(header, slices.Concat(parts...)...)
}

func rawRecord(recordType uint16, data ...[]byte) []byte {
	body := slices.Concat(data...)
	record := binary.BigEndian.AppendUint16(raw("owner"), recordType)
	record = append(record, 0, 1, 0, 0, 0, 0)
	record = binary.BigEndian.AppendUint16(record, uint16(len(body)))
	return append(record, body...)
}

// placesOfNames has messages with a name in every place where one can be.
func placesOfNames() map[string]func(suspect []byte) []byte {
	question := []byte{0, 1, 0, 1}
	skip := func(n int) []byte { return make([]byte, n) }
	good := raw("ok")
	return map[string]func(suspect []byte) []byte{
		"question":       func(n []byte) []byte { return message(1, 0, n, question) },
		"owner":          func(n []byte) []byte { return message(0, 1, n, skip(10)) },
		"NS":             func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeNS, n)) },
		"CNAME":          func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeCNAME, n)) },
		"SOA server":     func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeSOA, n, good, skip(20))) },
		"TALINK":         func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeTALINK, good, n)) },
		"second RP name": func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeRP, good, n)) },
		"MX":             func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeMX, skip(2), n)) },
		"SRV":            func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeSRV, skip(6), n)) },
		"NAPTR": func(n []byte) []byte {
			return message(0, 1, rawRecord(dns.TypeNAPTR, skip(4), []byte{1, 'u', 0, 2, '.', '.'}, n))
		},
		"RRSIG":    func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeRRSIG, skip(18), n, skip(9))) },
		"HTTPS":    func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeHTTPS, skip(2), n)) },
		"IPSECKEY": func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeIPSECKEY, []byte{0, 3, 0}, n)) },
		"AMTRELAY": func(n []byte) []byte { return message(0, 1, rawRecord(dns.TypeAMTRELAY, []byte{0, 0x83}, n)) },
		"HIP": func(n []byte) []byte {
			return message(0, 1, rawRecord(dns.TypeHIP, []byte{1, 0, 0, 2}, skip(3), good, n))
		},
		"EDNS option": func(n []byte) []byte {
			return message(0, 1, rawRecord(dns.TypeOPT, []byte{0, 10, 0, 1, 9, 0, 18, 0, byte(len(n))}, n))
		},
		"DELEG": func(n []byte) []byte {
			return message(0, 1, rawRecord(dns.TypeDELEG, []byte{0, 1, 0, 4, 192, 0, 2, 9, 0, 3, 0, byte(len(good) + len(n))}, good, n))
		},
		"later record": func(n []byte) []byte {
			return message(1, 2, good, question, rawRecord(dns.TypeA, skip(4)), rawRecord(dns.TypeNS, n))
		},
	}
}

func TestDotInsideALabelIsFoundWhereverANameCanBe(t *testing.T) {
	t.Parallel()
	for name, build := range placesOfNames() {
		if err := checkNames(build(raw("www", "example", "com"))); err != nil {
			t.Errorf("%s: a good name: %v", name, err)
		}
		if err := checkNames(build(raw("www.example", "com"))); !errors.Is(err, errDotInLabel) {
			t.Errorf("%s: a dot inside a label: %v", name, err)
		}
	}
}

func messagesWithOtherDots() map[string][]byte {
	return map[string][]byte{
		"SOA mailbox": message(0, 1, rawRecord(dns.TypeSOA, raw("ns"), raw("joe.north", "example"), make([]byte, 20))),
		"TXT":         message(0, 1, rawRecord(dns.TypeTXT, []byte("\x03a.b"))),
		"length 46":   message(0, 1, rawRecord(dns.TypeCNAME, raw("1234567890123456789012345678901234567890123456", "example"))),
		"no data":     message(0, 1, rawRecord(dns.TypeMX)),
	}
}

func TestDotsThatAreNotInsideALabelOfANameAreAccepted(t *testing.T) {
	t.Parallel()
	for name, m := range messagesWithOtherDots() {
		if err := checkNames(m); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// placesOfMailboxes has records with a mailbox in every place where one can be.
func placesOfMailboxes() map[string]func(mailbox []byte) []byte {
	good := raw("ok")
	return map[string]func(mailbox []byte) []byte{
		"SOA":          func(m []byte) []byte { return rawRecord(dns.TypeSOA, good, m, make([]byte, 20)) },
		"RP":           func(m []byte) []byte { return rawRecord(dns.TypeRP, m, good) },
		"MG":           func(m []byte) []byte { return rawRecord(dns.TypeMG, m) },
		"MR":           func(m []byte) []byte { return rawRecord(dns.TypeMR, m) },
		"first MINFO":  func(m []byte) []byte { return rawRecord(dns.TypeMINFO, m, good) },
		"second MINFO": func(m []byte) []byte { return rawRecord(dns.TypeMINFO, good, m) },
	}
}

func TestMailboxesCanHaveADotInsideALabelButNoBackslash(t *testing.T) {
	t.Parallel()
	for name, build := range placesOfMailboxes() {
		if err := checkNames(message(0, 1, build(raw("joe.north", "example")))); err != nil {
			t.Errorf("%s: a dot inside a label: %v", name, err)
		}
		if err := checkNames(message(0, 1, build(raw(`joe\`, "north", "example")))); !errors.Is(err, errBackslashInMailbox) {
			t.Errorf("%s: a backslash: %v", name, err)
		}
	}
}

// What the node serves must pass the inspection of a message that it receives.
func TestEveryMailboxThatCanBeStoredPassesTheInspection(t *testing.T) {
	t.Parallel()
	const mailbox = `joe\.north.example.`
	found := 0
	for recordType, help := range storedTypes {
		data, err := ParseData(recordType, help.example)
		if err != nil {
			t.Fatal(err)
		}
		hasMailbox := false
		eachName(data.rr, func(text string, isMailbox bool) (string, error) {
			if isMailbox {
				hasMailbox = true
				return mailbox, nil
			}
			return text, nil
		})
		if !hasMailbox {
			continue
		}
		found++
		m := dns.Msg{Answer: []dns.RR{data.record("owner.", 60)}}
		if err := m.Pack(); err != nil {
			t.Fatal(err)
		}
		if err := checkNames(m.Data); err != nil {
			t.Errorf("%s: %v", recordType, err)
		}
	}
	if found == 0 {
		t.Error("no type has a mailbox")
	}
}

// pointerIntoMailbox has a CNAME that points to a mailbox with a dot inside a label.
func pointerIntoMailbox() []byte {
	mailboxInSOA := rawRecord(dns.TypeSOA, raw("ns"), raw("joe.north", "example"), make([]byte, 20))
	mailbox := 12 + 7 + 10 + 4
	pointer := []byte{3, 'w', 'w', 'w', 0xC0, byte(mailbox)}
	return message(0, 2, mailboxInSOA, rawRecord(dns.TypeCNAME, pointer))
}

func TestDotInsideALabelBehindAPointer(t *testing.T) {
	t.Parallel()
	if err := checkNames(pointerIntoMailbox()); !errors.Is(err, errDotInLabel) {
		t.Errorf("a CNAME that points into a mailbox: %v", err)
	}
}

func malformedMessages() map[string][]byte {
	return map[string][]byte{
		"short header":          make([]byte, 11),
		"missing question":      message(1, 0),
		"missing end of name":   message(1, 0, []byte{3, 'w', 'w', 'w'}),
		"label past the end":    message(1, 0, []byte{9, 'w'}),
		"pointer to itself":     message(1, 0, []byte{0xC0, 12, 0, 1, 0, 1}),
		"pointer forwards":      message(1, 0, []byte{0xC0, 14, 0, 0, 1, 0, 1}),
		"half a pointer":        message(1, 0, []byte{0xC0}),
		"reserved label type":   message(1, 0, []byte{0x40, 0, 0, 1, 0, 1}),
		"loop through a label":  message(1, 0, []byte{1, 'a', 0xC0, 12, 0, 1, 0, 1}),
		"data past the end":     message(0, 1, raw("owner"), []byte{0, 2, 0, 1, 0, 0, 0, 0, 0, 9, 0}),
		"name longer than data": message(0, 1, rawRecord(dns.TypeNS, []byte{3, 'w'}), raw("ww")),
	}
}

func TestMalformedNamesAreRefused(t *testing.T) {
	t.Parallel()
	for name, m := range malformedMessages() {
		if err := checkNames(m); !errors.Is(err, errMalformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func longestNameBehindAPointer() []byte {
	label := func(size int) string { return string(slices.Repeat([]byte{'a'}, size)) }
	suffix := raw(label(63), label(63), label(63))
	pointing := append(append([]byte{61}, label(61)...), 0xC0, 12)
	question := []byte{0, 1, 0, 1}
	return message(2, 0, suffix, question, pointing, question)
}

func TestLongestNameBehindAPointerIsAccepted(t *testing.T) {
	t.Parallel()
	if err := checkNames(longestNameBehindAPointer()); err != nil {
		t.Error(err)
	}
}
