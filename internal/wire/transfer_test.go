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

// The library reads with a deadline, and closes a connection after it has passed.
func TestConnectionIsReadForAsLongAsATransferLasts(t *testing.T) {
	t.Parallel()
	server, client := net.Pipe()
	defer client.Close()
	c := &halfCloseConn{Conn: server, replied: make(chan struct{}, 1)}
	buffer := make([]byte, 16)
	end := c.startTransfer()
	c.SetDeadline(time.Now())
	go client.Write([]byte("query"))
	if n, err := c.Read(buffer); err != nil || string(buffer[:n]) != "query" {
		t.Errorf("during a transfer, reading gave %q, %v", buffer[:n], err)
	}
	end()
	c.SetDeadline(time.Now())
	if _, err := c.Read(buffer); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("after the transfer, reading gave %v", err)
	}
}

func TestTransfersAtOnceAreLimited(t *testing.T) {
	t.Parallel()
	key := Key{Algorithm: HMACSHA256, Secret: []byte("secret")}
	s := newServer(Handlers{Transfers: oneZone{key, zoneOf(t, 1, `"x"`)}}, slog.New(slog.DiscardHandler))
	for range maxTransfers {
		s.sending <- struct{}{}
	}
	request := SignForTest(message(1, 0, raw("home", "example"), []byte{0, 252, 0, 1}), "k.", key)
	for _, want := range []Code{ServerFailure, Success} {
		replies, err := s.respond(request)
		if err != nil {
			t.Fatal(err)
		}
		if reply, err := ReadReplies(request, replies, key); err != nil || reply.Code != want || !reply.IsSigned {
			t.Errorf("got %+v, %v, want %s", reply, err, want)
		}
		<-s.sending
	}
	if len(s.sending) != maxTransfers-2 {
		t.Errorf("%d transfers count as under way", len(s.sending))
	}
}

// changedKey finds that a key is not what it was when the signature was checked.
type changedKey struct {
	oneZone
	code Code
}

func (c changedKey) Transfer(Transfer) ([]Record, Code) { return nil, c.code }

func (c changedKey) Update(Update) Code { return c.code }

func TestReplyAboutAKeyThatChangedHasNoSignature(t *testing.T) {
	t.Parallel()
	key := Key{Algorithm: HMACSHA256, Secret: []byte("secret")}
	update := message(1, 0, raw("home", "example"), []byte{0, 6, 0, 1})
	update[2] = dns.OpcodeUpdate << 3
	for _, packet := range [][]byte{update, message(1, 0, raw("home", "example"), []byte{0, 252, 0, 1})} {
		for code, isSigned := range map[Code]bool{BadKey: false, BadSignature: false, BadTime: true, Refused: true} {
			handler := changedKey{oneZone{key: key}, code}
			request := SignForTest(packet, "k.", key)
			replies, err := Respond(Handlers{Updates: handler, Transfers: handler}, request)
			if err != nil {
				t.Fatal(err)
			}
			if reply, err := ReadReplies(request, replies, key); err != nil || reply.IsSigned != isSigned {
				t.Errorf("%s: %+v, %v, want signed %v", code, reply, err, isSigned)
			}
		}
	}
}

func TestSignedReplyThatDoesNotFitIsTruncated(t *testing.T) {
	t.Parallel()
	key := Key{Algorithm: HMACSHA256, Secret: []byte("secret")}
	request := SignForTest(message(1, 0, raw("home", "example"), []byte{0, 251, 0, 1}), "k.", key)
	records := zoneOf(t, 0, `"x"`)[:1]
	for limit, isCut := range map[int]bool{dns.MinMsgSize: false, 100: true} {
		m := &dns.Msg{Data: append(make([]byte, 2), request...)}
		if err := m.Unpack(); err != nil {
			t.Fatal(err)
		}
		s := newServer(Handlers{}, slog.New(slog.DiscardHandler))
		w, sent := newRecordingWriter()
		s.replySigned(w, m, Response{Answer: records}, signedRequest{key: key, signature: signatureOf(m), limit: limit})
		reply := sent.replies()[0]
		if got := reply[2]&2 != 0; got != isCut {
			t.Errorf("with a limit of %d, truncated is %v", limit, got)
		}
		if read, err := ReadReplies(request, [][]byte{reply}, key); err != nil || !read.IsSigned || (len(read.Answer) == 0) != isCut {
			t.Errorf("with a limit of %d: %+v, %v", limit, read, err)
		}
	}
}
