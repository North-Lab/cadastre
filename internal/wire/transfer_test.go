package wire

import (
	"bytes"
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
	"testing/synctest"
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

var transferKey = Key{Algorithm: HMACSHA512, Secret: []byte("secret")}

// serveZone answers every ordinary query with REFUSED.
func serveZone(t *testing.T, records []Record, log *slog.Logger) (address string, stop func() error) {
	t.Helper()
	listener, err := Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	handlers := Handlers{
		Query:     func(Query) Response { return Response{Code: Refused} },
		Transfers: oneZone{transferKey, records},
	}
	go func() { served <- listener.Serve(ctx, handlers, log) }()
	return listener.Addr(), func() error { cancel(); return <-served }
}

func connect(t *testing.T, address string) *net.TCPConn {
	t.Helper()
	connection, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	return connection.(*net.TCPConn)
}

func send(t *testing.T, to io.Writer, packet []byte) {
	t.Helper()
	if _, err := to.Write(framed(packet)); err != nil {
		t.Fatal(err)
	}
}

func transferRequest(id uint16, keyName string) []byte {
	packet := message(1, 0, raw("home", "example"), []byte{0, 252, 0, 1})
	binary.BigEndian.PutUint16(packet, id)
	return SignForTest(packet, keyName, transferKey)
}

// startTransfer serves a zone and asks for it. The caller reads the answer.
func startTransfer(t *testing.T, records []Record, keyName string) (connection net.Conn, stop func() error) {
	t.Helper()
	address, stop := serveZone(t, records, slog.New(slog.DiscardHandler))
	connection = connect(t, address)
	send(t, connection, transferRequest(1, keyName))
	return connection, stop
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

// Without the limit on each write, these clients would keep their places for good.
func TestClientsThatStopReadingGiveTheirPlacesBack(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	value := `"` + strings.Repeat("x", 250) + `"`
	address, stop := serveZone(t, zoneOf(t, manyRecords, value), slog.New(slog.NewTextHandler(&log, nil)))
	var stuck []*net.TCPConn
	for i := range maxTransfers {
		connection := connect(t, address)
		if i > 0 { // Reading the rest from the first one would take too long.
			connection.SetReadBuffer(4 << 10)
		}
		send(t, connection, transferRequest(1, "k."))
		stuck = append(stuck, connection)
	}
	for _, connection := range stuck {
		if m, err := readReply(connection); err != nil || Code(m.Rcode) != Success {
			t.Fatalf("a transfer started with %+v, %v", m, err)
		}
	}
	ask := func() Code {
		t.Helper()
		connection := connect(t, address)
		defer connection.Close()
		connection.SetDeadline(time.Now().Add(10 * time.Second))
		send(t, connection, transferRequest(1, "k."))
		m, err := readReply(connection)
		if err != nil {
			t.Fatal(err)
		}
		return Code(m.Rcode)
	}
	if code := ask(); code != ServerFailure {
		t.Errorf("with every place taken, a transfer answered %s", code)
	}
	for deadline := time.Now().Add(3 * replyWriteTimeout); ask() != Success; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("clients that stopped reading keep their places")
		}
	}
	stuck[0].SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.Copy(io.Discard, stuck[0]); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the connection of a client that stopped reading is still open")
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
	if n := strings.Count(log.String(), "a zone transfer broke off"); n != 1 {
		t.Errorf("the log says %d times that a transfer broke off: %s", n, log.String())
	}
}

// The transfers may start in either order (RFC 7766, section 7), because the server
// handles the requests of one connection at the same time. It may not mix them, or let a
// query wait for a whole one. Nothing here depends on how fast either side is: the pipe
// has no buffer, and synctest waits until the server can only go on when the client reads.
func TestTransfersOnOneConnectionTakeTurnsAndLetAQueryThrough(t *testing.T) {
	t.Parallel()
	const count, queryID = 1000, 3
	records := zoneOf(t, count, `"`+strings.Repeat("x", 250)+`"`)
	synctest.Test(t, func(t *testing.T) {
		connection := serveOverPipe(t, Handlers{
			Query:     func(Query) Response { return Response{Code: Refused} },
			Transfers: oneZone{transferKey, records},
		})
		requests := map[uint16][]byte{1: transferRequest(1, "k."), 2: transferRequest(2, "k.")}
		send(t, connection, requests[1])
		send(t, connection, requests[2])
		synctest.Wait()

		replies, received := map[uint16][][]byte{}, map[uint16]int{}
		var order []uint16
		for len(order) < 3 || received[1] < count+2 || received[2] < count+2 {
			m, err := readReply(connection)
			if err != nil {
				t.Fatalf("after %v, with %v records: %v", order, received, err)
			}
			if len(order) == 0 {
				query := message(1, 0, raw("home", "example"), []byte{0, 1, 0, 1})
				binary.BigEndian.PutUint16(query, queryID)
				send(t, connection, query)
				synctest.Wait()
			}
			if len(replies[m.ID]) == 0 {
				order = append(order, m.ID)
			} else if other := 3 - m.ID; received[other] > 0 && received[other] < count+2 {
				t.Fatalf("transfer %d goes on after %d records of transfer %d", m.ID, received[other], other)
			}
			replies[m.ID] = append(replies[m.ID], m.Data[dns.MsgPrefixSize:])
			received[m.ID] += len(m.Answer)
			// One message was on its way already when the query came.
			if n := len(replies[1]) + len(replies[2]); n > 2 && len(replies[queryID]) == 0 {
				t.Fatalf("the query waits for %d messages of the transfers", n)
			}
		}
		for id, request := range requests {
			if reply, err := ReadReplies(request, replies[id], transferKey); err != nil || reply.Code != Success || !reply.IsSigned || len(reply.Answer) != count+2 {
				t.Errorf("transfer %d has %d records, signed %v, %s, %v", id, len(reply.Answer), reply.IsSigned, reply.Code, err)
			}
		}
	})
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
	c := newHalfCloseConn(server)
	buffer := make([]byte, 2)
	end := c.startTransfer()
	c.SetDeadline(time.Now())
	go client.Write([]byte{0, 12})
	if n, err := c.Read(buffer); err != nil || !bytes.Equal(buffer[:n], []byte{0, 12}) {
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

func TestFailedTransferIsLoggedWithPrintableNames(t *testing.T) {
	t.Parallel()
	tooLarge := zoneOf(t, 1, strings.Repeat(`"`+strings.Repeat("x", 255)+`" `, 255)+`"`+strings.Repeat("x", 200)+`"`)
	var log bytes.Buffer
	s := newServer(Handlers{Transfers: oneZone{transferKey, tooLarge}}, slog.New(slog.NewJSONHandler(&log, nil)))
	request := SignForTest(message(1, 0, raw("zone\r\x7f"), []byte{0, 252, 0, 1}), "key\r\x7f.", transferKey)
	respond := func() {
		t.Helper()
		if _, err := s.respond(request); err != nil {
			t.Fatal(err)
		}
	}
	respond()
	for range maxTransfers {
		s.sending <- struct{}{}
	}
	respond()
	for _, want := range []string{
		`"msg":"a zone transfer failed","zone":"zone\\013\\127.","key":"key\\013\\127."`,
		`"msg":"too many zone transfers are under way","client":"127.0.0.1","key":"key\\013\\127."`,
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log does not have %s: %s", want, log.String())
		}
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
		s.replySigned(signedRequest{w: w, m: m, key: key, signature: signatureOf(m), limit: limit}, Response{Answer: records})
		reply := sent.replies()[0]
		if got := reply[2]&2 != 0; got != isCut {
			t.Errorf("with a limit of %d, truncated is %v", limit, got)
		}
		if read, err := ReadReplies(request, [][]byte{reply}, key); err != nil || !read.IsSigned || (len(read.Answer) == 0) != isCut {
			t.Errorf("with a limit of %d: %+v, %v", limit, read, err)
		}
	}
}
