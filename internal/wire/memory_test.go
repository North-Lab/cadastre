package wire

import (
	"bytes"
	"fmt"
	"net/netip"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"codeberg.org/miekg/dns"

	"github.com/North-Lab/cadastre/internal/fuzztest"
)

type repeatedRecord struct {
	recordType uint16
	data       []byte
	count      int
}

func recordsThatTakeMuchMemory() map[string]repeatedRecord {
	parameters := func() []byte {
		b := []byte{0, 1, 0}
		for key := range 5000 {
			b = append(b, byte((key+1000)>>8), byte(key+1000), 0, 0)
		}
		return b
	}()
	bitmap := append(raw("example"), 0, 32)
	bitmap = append(bitmap, bytes.Repeat([]byte{0xFF}, 32)...)
	return map[string]repeatedRecord{
		"address":             {dns.TypeA, []byte{192, 0, 2, 1}, 1000},
		"empty TXT strings":   {dns.TypeTXT, make([]byte, 60000), 1},
		"short TXT strings":   {dns.TypeTXT, bytes.Repeat([]byte{2, 1, 2}, 20000), 1},
		"escaped TXT strings": {dns.TypeTXT, bytes.Repeat(append([]byte{255}, bytes.Repeat([]byte{1}, 255)...), 200), 1},
		"NSEC with all types": {dns.TypeNSEC, bitmap, 500},
		"HTTPS parameters":    {dns.TypeHTTPS, parameters, 1},
		"CAA with escapes":    {dns.TypeCAA, append([]byte{0, 5, 'i', 's', 's', 'u', 'e'}, bytes.Repeat([]byte{1}, 3000)...), 10},
		"unknown type":        {64999, make([]byte, 60000), 1},
		"signature":           {dns.TypeRRSIG, append(append(make([]byte, 18), raw("example")...), make([]byte, 256)...), 200},
	}
}

func (r repeatedRecord) message() []byte {
	packet := message(1, 0, raw("www", "example"), []byte{byte(r.recordType >> 8), byte(r.recordType), 0, 1})
	packet[7] = byte(r.count)
	packet[6] = byte(r.count >> 8)
	for range r.count {
		packet = append(packet, record(toQuestion, r.recordType, dns.ClassINET, 60, r.data...)...)
	}
	return packet
}

func TestMemoryInCountsWhatEveryKindOfElementHolds(t *testing.T) {
	t.Parallel()
	type part struct{ text string }
	text := func(i int) string { return strings.Repeat("x", 1000+i) }
	var structs []part
	var pointers []*part
	var addresses []netip.Addr
	for i := range 20 {
		structs = append(structs, part{text(i)})
		pointers = append(pointers, &part{text(i)})
		addresses = append(addresses, netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}))
	}
	for name, value := range map[string]any{"structs": structs, "pointers": pointers, "addresses": addresses} {
		counted, held := memoryIn(reflect.ValueOf(value)), fuzztest.Held(value)
		if counted < held*4/5 || counted > held*5/4 {
			t.Errorf("%s: %d bytes counted, and %d held", name, counted, held)
		}
	}
}

// It is not parallel, because it measures the memory of the whole process.
func TestMemorySizeIsNotFarBelowWhatRecordsTake(t *testing.T) {
	for name, test := range recordsThatTakeMuchMemory() {
		packet := test.message()
		const copies = 20
		held := make([][]Record, copies)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		for i := range held {
			m := &dns.Msg{Data: append(make([]byte, 2), packet...)}
			if err := m.Unpack(); err != nil || len(m.Answer) != test.count {
				t.Fatalf("%s: %v", name, err)
			}
			held[i] = fromRRs(m.Answer)
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		counted := 0
		for _, records := range held {
			for _, r := range records {
				counted += r.MemorySize()
			}
		}
		taken := int(after.HeapAlloc) - int(before.HeapAlloc)
		ratio := fmt.Sprintf("%.2f", float64(taken)/float64(counted))
		t.Logf("%s: %d bytes counted, %d taken, ratio %s", name, counted, taken, ratio)
		if taken > counted*5/4 {
			t.Errorf("%s: the count is too low", name)
		}
		runtime.KeepAlive(held)
	}
}
