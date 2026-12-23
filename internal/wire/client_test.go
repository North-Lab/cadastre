package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"codeberg.org/miekg/dns"

	"github.com/North-Lab/cadastre/internal/fuzztest"
)

// serveRaw answers each query on one port with the packets that respond gives.
func serveRaw(t *testing.T, respond func(query []byte) [][]byte) netip.AddrPort {
	t.Helper()
	listener, err := Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(listener.Close)
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, from, err := listener.udp.ReadFromUDPAddrPort(buffer)
			if err != nil {
				return
			}
			for _, packet := range respond(bytes.Clone(buffer[:n])) {
				listener.udp.WriteToUDPAddrPort(packet, from)
			}
		}
	}()
	return netip.MustParseAddrPort(listener.Addr())
}

// answerTo makes the response to a query with one question, with records that
// are already encoded.
func answerTo(query []byte, flags uint16, answers uint16, records ...[]byte) []byte {
	end := 12
	for query[end] != 0 {
		end += 1 + int(query[end])
	}
	response := bytes.Clone(query[:end+5])
	binary.BigEndian.PutUint16(response[2:], 0x8180|flags)
	binary.BigEndian.PutUint16(response[4:], 1)
	binary.BigEndian.PutUint16(response[6:], answers)
	binary.BigEndian.PutUint32(response[8:], 0)
	return append(response, bytes.Join(records, nil)...)
}

func record(owner []byte, recordType, class uint16, ttl uint32, data ...byte) []byte {
	r := binary.BigEndian.AppendUint16(bytes.Clone(owner), recordType)
	r = binary.BigEndian.AppendUint16(r, class)
	r = binary.BigEndian.AppendUint32(r, ttl)
	r = binary.BigEndian.AppendUint16(r, uint16(len(data)))
	return append(r, data...)
}

var toQuestion = []byte{0xC0, 12}

func exchangeSoon(t *testing.T, server netip.AddrPort, q Query) (Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	return plainClient{server}.Exchange(ctx, q)
}

func TestAnswersToOtherQuestionsAreIgnored(t *testing.T) {
	t.Parallel()
	bad := record(toQuestion, dns.TypeA, dns.ClassINET, 60, 192, 0, 2, 66)
	good := record(toQuestion, dns.TypeA, dns.ClassINET, 60, 192, 0, 2, 1)
	server := serveRaw(t, func(query []byte) [][]byte {
		change := func(edit func(p []byte)) []byte {
			p := answerTo(query, 0, 1, bad)
			edit(p)
			return p
		}
		return [][]byte{
			{1, 2, 3},
			change(func(p []byte) { p[1]++ }),
			change(func(p []byte) { p[2] &= 0x7F }),
			change(func(p []byte) { p[13]++ }),
			change(func(p []byte) { p[12+1+3+1+7+1+1]++ }),
			change(func(p []byte) { p[12+1+3+1+7+1+3]++ }),
			answerTo(query, 0, 1, good),
		}
	})
	got, err := exchangeSoon(t, server, Query{Name: "www.example.", Type: TypeA})
	if err != nil || len(got.Answer) != 1 || !strings.Contains(got.Answer[0].Data.rr.String(), "192.0.2.1") {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestAnswerThatCannotBeTrustedIsAnError(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]func(query []byte) []byte{
		"a dot inside a label": func(q []byte) []byte {
			return answerTo(q, 0, 1, record(raw("www.other", "example"), dns.TypeA, dns.ClassINET, 60, 192, 0, 2, 1))
		},
		"a missing record": func(q []byte) []byte { return answerTo(q, 0, 1) },
		"an address of 3 bytes": func(q []byte) []byte {
			return answerTo(q, 0, 1, record(toQuestion, dns.TypeA, dns.ClassINET, 60, 1, 2, 3))
		},
	} {
		server := serveRaw(t, func(query []byte) [][]byte { return [][]byte{answer(query)} })
		if got, err := exchangeSoon(t, server, Query{Name: "www.example.", Type: TypeA}); err == nil {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}

func TestRefusalWithoutTheQuestionIsTaken(t *testing.T) {
	t.Parallel()
	server := serveRaw(t, func(query []byte) [][]byte {
		return [][]byte{{query[0], query[1], 0x81, 0x81, 0, 0, 0, 0, 0, 0, 0, 0}}
	})
	if got, err := exchangeSoon(t, server, Query{Name: "www.example.", Type: TypeA}); err != nil || got.Code != dns.RcodeFormatError {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestExchangeEndsWithItsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	server := serveRaw(t, func([]byte) [][]byte { cancel(); return nil })
	if got, err := (plainClient{server}).Exchange(ctx, Query{Name: "www.example.", Type: TypeA}); err == nil {
		t.Errorf("got %+v", got)
	}
}

func TestReceivedDataIsComparedAndHasATarget(t *testing.T) {
	t.Parallel()
	receive := func(recordType uint16, data []byte) Data {
		server := serveRaw(t, func(query []byte) [][]byte {
			return [][]byte{answerTo(query, 0, 1, record(toQuestion, recordType, dns.ClassINET, 60, data...))}
		})
		got, err := exchangeSoon(t, server, Query{Name: "www.example.", Type: Type(recordType)})
		if err != nil || len(got.Answer) != 1 {
			t.Fatalf("got %+v, %v", got, err)
		}
		return got.Answer[0].Data
	}
	upper, lower, other := raw("Mail", "Example"), raw("mail", "example"), raw("other", "example")
	numbers := make([]byte, 20)
	for name, test := range map[string]struct {
		recordType        uint16
		a, same, distinct []byte
		target            Name
	}{
		"A":     {dns.TypeA, []byte{192, 0, 2, 1}, []byte{192, 0, 2, 1}, []byte{192, 0, 2, 2}, ""},
		"TXT":   {dns.TypeTXT, []byte{1, 'a'}, []byte{1, 'a'}, []byte{1, 'A'}, ""},
		"CNAME": {dns.TypeCNAME, upper, lower, other, "Mail.Example."},
		"DNAME": {dns.TypeDNAME, upper, lower, other, "Mail.Example."},
		"NS":    {dns.TypeNS, upper, lower, other, "Mail.Example."},
		"PTR":   {dns.TypePTR, upper, lower, other, ""},
		"MX":    {dns.TypeMX, append([]byte{0, 10}, upper...), append([]byte{0, 10}, lower...), append([]byte{0, 20}, lower...), "Mail.Example."},
		"SRV":   {dns.TypeSRV, append(make([]byte, 6), upper...), append(make([]byte, 6), lower...), append(make([]byte, 6), other...), ""},
		"SOA":   {dns.TypeSOA, slices.Concat(upper, upper, numbers), slices.Concat(lower, lower, numbers), slices.Concat(lower, other, numbers), ""},
		"RRSIG": {dns.TypeRRSIG, slices.Concat(numbers[:18], upper, numbers), slices.Concat(numbers[:18], lower, numbers), slices.Concat(numbers[:18], other, numbers), ""},
	} {
		a := receive(test.recordType, test.a)
		if a.Target() != test.target {
			t.Errorf("%s points to %q, want %q", name, a.Target(), test.target)
		}
		if !a.Equal(receive(test.recordType, test.same)) {
			t.Errorf("%s: two spellings of one value are not equal", name)
		}
		if a.Equal(receive(test.recordType, test.distinct)) {
			t.Errorf("%s: two values are equal", name)
		}
	}
	parsed, err := ParseData(TypeMX, "10 MAIL.example.")
	if err != nil || !parsed.Equal(receive(dns.TypeMX, append([]byte{0, 10}, lower...))) {
		t.Errorf("a parsed value is not equal to the same one received: %v", err)
	}
}

// A signature covers the exact bytes of a record's data.
func TestRecordDataPassesThroughUnchanged(t *testing.T) {
	t.Parallel()
	for description, test := range fuzztest.RecordData() {
		server := serveRaw(t, func(query []byte) [][]byte {
			return [][]byte{answerTo(query, 0, 1, record(toQuestion, test.Type, dns.ClassINET, 60, test.Data...))}
		})
		got, err := exchangeSoon(t, server, Query{Name: "www.example.", Type: Type(test.Type)})
		if err != nil || len(got.Answer) != 1 {
			t.Errorf("%s: got %+v, %v", description, got, err)
			continue
		}
		if got.Answer[0].Data.Type() != Type(test.Type) {
			t.Errorf("%s: type %d", description, got.Answer[0].Data.Type())
		}
		m := dns.Msg{Answer: toRRs(got.Answer)}
		if err := m.Pack(); err != nil {
			t.Errorf("%s: %v", description, err)
			continue
		}
		if !bytes.HasSuffix(m.Data, test.Data) {
			t.Errorf("%s:\n got %x\nwant %x", description, m.Data, test.Data)
		}
	}
}
