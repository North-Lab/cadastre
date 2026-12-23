package wire

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"codeberg.org/miekg/dns"
)

// oneZone gives the same records to everyone who has the key.
type oneZone struct {
	key     Key
	records []Record
}

func (oneZone) Allows(netip.Addr) bool { return true }

func (z oneZone) Key(Name) (Key, Code) { return z.key, Success }

func (oneZone) LogRefusal(netip.Addr, Name, Code) {}

func (z oneZone) Transfer(Transfer) ([]Record, Code) { return z.records, Success }

// zoneOf has the values between its SOA records.
func zoneOf(t *testing.T, count int, value string) []Record {
	t.Helper()
	data, err := ParseData(TypeTXT, value)
	if err != nil {
		t.Fatal(err)
	}
	soa := Record{Name: "home.example.", Data: SOA{PrimaryServer: "home.example.", Mailbox: Mailbox{"nobody.invalid."}, Serial: 1}.Data()}
	records := []Record{soa}
	for range count {
		records = append(records, Record{Name: "big.home.example.", Data: data})
	}
	return append(records, soa)
}

// startTransfer serves a zone and asks for it. The caller reads the answer.
func startTransfer(t *testing.T, records []Record, keyName string) (connection net.Conn, stop func() error) {
	t.Helper()
	listener, err := Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	key := Key{Algorithm: HMACSHA512, Secret: []byte("secret")}
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() {
		served <- listener.Serve(ctx, Handlers{Transfers: oneZone{key, records}}, slog.New(slog.DiscardHandler))
	}()
	connection, err = net.Dial("tcp", listener.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	request := SignForTest(message(1, 0, raw("home", "example"), []byte{0, 252, 0, 1}), keyName, key)
	if _, err := connection.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(request))), request...)); err != nil {
		t.Fatal(err)
	}
	return connection, func() error { cancel(); return <-served }
}

func readReply(from io.Reader) (*dns.Msg, error) {
	m := &dns.Msg{Data: make([]byte, 2)}
	if _, err := io.ReadFull(from, m.Data); err != nil {
		return nil, err
	}
	m.Data = append(m.Data, make([]byte, binary.BigEndian.Uint16(m.Data))...)
	if _, err := io.ReadFull(from, m.Data[2:]); err != nil {
		return nil, err
	}
	return m, m.Unpack()
}

// manyRecords is far more than the buffers of both sides of a connection hold.
const manyRecords = 100_000

func TestTransferWaitsForASlowClient(t *testing.T) {
	t.Parallel()
	value := `"` + strings.Repeat("x", 250) + `"`
	connection, stop := startTransfer(t, zoneOf(t, manyRecords, value), "k.")
	// The library would give up after half a second.
	time.Sleep(time.Second)
	connection.SetDeadline(time.Now().Add(30 * time.Second))
	for got := 0; got < manyRecords+2; {
		m, err := readReply(connection)
		if err != nil {
			t.Fatalf("after %d records: %v", got, err)
		}
		got += len(m.Answer)
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
}

func TestStuckTransferDoesNotKeepTheServerFromStopping(t *testing.T) {
	t.Parallel()
	value := `"` + strings.Repeat("x", 250) + `"`
	connection, stop := startTransfer(t, zoneOf(t, manyRecords, value), "k.")
	if _, err := readReply(connection); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := stop(); err != nil {
		t.Error(err)
	}
	if passed := time.Since(start); passed > replyWriteTimeout/2 {
		t.Errorf("stopping took %s", passed)
	}
}

func TestRecordThatLeavesNoRoomForTheSignatureFailsBeforeAnythingIsSent(t *testing.T) {
	t.Parallel()
	const parts = 254
	fits := strings.TrimSpace(strings.Repeat(`"`+strings.Repeat("x", 255)+`" `, parts))
	longKey := strings.Repeat(strings.Repeat("k", 62)+".", 4)
	for last, want := range map[int]Code{80: Success, 160: ServerFailure} {
		connection, stop := startTransfer(t, zoneOf(t, 1, fits+` "`+strings.Repeat("x", last)+`"`), longKey)
		connection.SetDeadline(time.Now().Add(30 * time.Second))
		m, err := readReply(connection)
		if err != nil {
			t.Fatal(err)
		}
		if Code(m.Rcode) != want || signatureOf(m) == nil {
			t.Errorf("with %d more bytes: %s, signature %v; want %s", last, Code(m.Rcode), signatureOf(m), want)
		}
		if want == Success {
			if m, err := readReply(connection); err != nil || len(m.Answer) != 1 {
				t.Errorf("the message with the largest record: %v", err)
			}
		}
		if err := stop(); err != nil {
			t.Error(err)
		}
	}
}

// The library closes a connection once no new query has come for a while.
func TestReadThatTimesOutWaitsForTheLastReply(t *testing.T) {
	t.Parallel()
	server, client := net.Pipe()
	defer client.Close()
	c := &halfCloseConn{Conn: server, replied: make(chan struct{}, 1)}
	go client.Write([]byte{0, 1, 'q'})
	buffer := make([]byte, 16)
	for range 3 {
		if c.queries.complete > 0 {
			break
		}
		if _, err := c.Read(buffer); err != nil {
			t.Fatal(err)
		}
	}
	c.SetDeadline(time.Now())
	c.expectAnotherReply()
	ended := make(chan error, 1)
	go func() {
		_, err := c.Read(buffer)
		ended <- err
	}()
	go io.Copy(io.Discard, client)
	for range 2 {
		select {
		case err := <-ended:
			t.Fatalf("the read ended before the last reply: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		if _, err := c.Write([]byte("reply")); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-ended; !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the read ended with %v", err)
	}
}
