package test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const typeIXFR dnsmessage.Type = 251

func rawSOA(zone string, serial uint32) rawRR {
	data := binary.BigEndian.AppendUint32(append(rawName(zone), rawName("nobody.invalid")...), serial)
	return rawRR{zone, dnsmessage.TypeSOA, 1, 0, string(append(data, make([]byte, 16)...))}
}

// transferRequest asks for a zone. An IXFR has the SOA record that the client holds.
func transferRequest(zone string, recordType dnsmessage.Type, held ...rawRR) []byte {
	var b []byte
	for _, n := range []int{int(uint16(lastID.Add(1))), 0, 1, 0, len(held), 0} {
		b = binary.BigEndian.AppendUint16(b, uint16(n))
	}
	b = append(b, rawName(zone)...)
	b = binary.BigEndian.AppendUint16(b, uint16(recordType))
	b = binary.BigEndian.AppendUint16(b, 1)
	for _, r := range held {
		b = append(b, r.pack()...)
	}
	return b
}

func dialTCP(t *testing.T, node *harness.Node) *net.TCPConn {
	t.Helper()
	connection, err := net.Dial("tcp", node.DNSAddresses[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	connection.SetDeadline(time.Now().Add(30 * time.Second))
	return connection.(*net.TCPConn)
}

func writeFrame(t *testing.T, to io.Writer, packet []byte) {
	t.Helper()
	if _, err := to.Write(framed(packet)); err != nil {
		t.Fatal(err)
	}
}

// framed puts the length in front of a message, as DNS over TCP does.
func framed(packet []byte) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)
}

func readFrame(from io.Reader) ([]byte, error) {
	var length [2]byte
	if _, err := io.ReadFull(from, length[:]); err != nil {
		return nil, err
	}
	packet := make([]byte, binary.BigEndian.Uint16(length[:]))
	_, err := io.ReadFull(from, packet)
	return packet, err
}

// transferred is a zone as a client got it.
type transferred struct {
	serial   uint32
	messages int
	// records leaves out the SOA record at both ends.
	records []string
}

// readTransfer reads a whole transfer, and checks the signature of every message
// and that the same SOA record is at both ends.
func (s signer) readTransfer(t *testing.T, from io.Reader, request, requestMAC []byte) transferred {
	t.Helper()
	var got transferred
	var all []dnsmessage.Resource
	previous := requestMAC
	for soas := 0; soas < 2; got.messages++ {
		packet, err := readFrame(from)
		if err != nil {
			t.Fatalf("message %d of the transfer: %v", got.messages+1, err)
		}
		if !bytes.Equal(packet[:2], request[:2]) {
			t.Fatalf("message %d has another ID", got.messages+1)
		}
		answer, mac := s.checkSigned(t, packet, previous, got.messages > 0)
		if want := (updateAnswer{signed: true}); answer != want {
			t.Fatalf("message %d answered %+v, want %+v", got.messages+1, answer, want)
		}
		previous = mac
		var m dnsmessage.Message
		if err := m.Unpack(packet); err != nil {
			t.Fatal(err)
		}
		if !m.Authoritative || len(m.Authorities) != 0 {
			t.Errorf("message %d has the header %+v and %d authorities", got.messages+1, m.Header, len(m.Authorities))
		}
		for _, r := range m.Answers {
			if soas == 2 {
				t.Fatalf("a record follows the last SOA: %s", show([]dnsmessage.Resource{r}))
			}
			if r.Header.Type == dnsmessage.TypeSOA {
				soas++
			}
			all = append(all, r)
		}
	}
	shown := show(all)
	if shown[0] != shown[len(shown)-1] || all[0].Header.Type != dnsmessage.TypeSOA {
		t.Errorf("the transfer starts with %s and ends with %s", shown[0], shown[len(shown)-1])
	}
	got.serial = all[0].Body.(*dnsmessage.SOAResource).Serial
	got.records = shown[1 : len(shown)-1]
	return got
}

func (s signer) transfer(t *testing.T, node *harness.Node, unsigned []byte) transferred {
	t.Helper()
	request, mac := s.sign(unsigned)
	connection := dialTCP(t, node)
	writeFrame(t, connection, request)
	return s.readTransfer(t, connection, request, mac)
}

// startWithTransferKey starts a node with the zone home.example and a key that
// may transfer it.
func startWithTransferKey(t *testing.T) (*harness.Node, client.Zone, signer) {
	t.Helper()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	_, key := createUpdateKey(t, node, client.NewUpdateKey{Name: "external-dns", Zones: []string{"home.example"}, ZoneTransfers: new(true)})
	return node, zone, key
}

func requireRecords(t *testing.T, what string, got transferred, want ...string) {
	t.Helper()
	records := slices.Sorted(slices.Values(got.records))
	slices.Sort(want)
	if !slices.Equal(records, want) {
		t.Errorf("%s has %q, want %q", what, records, want)
	}
}

// createLargeZone adds names until the zone needs several messages.
func createLargeZone(t *testing.T, node *harness.Node, zoneID string) (want []string) {
	t.Helper()
	const names, valuesOfEach, size = 12, 30, 200
	for i := range names {
		name := fmt.Sprintf("n%d.home.example", i)
		var values []string
		for j := range valuesOfEach {
			value := fmt.Sprintf("%0*d", size, j)
			values = append(values, `"`+value+`"`)
			want = append(want, fmt.Sprintf("%s. 60 TXT [%q]", name, value))
		}
		createRecordSet(t, node, zoneID, recordSet(name, "TXT", 60, values...))
	}
	return want
}
