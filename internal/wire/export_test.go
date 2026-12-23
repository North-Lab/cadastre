package wire

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"codeberg.org/miekg/dns"
)

const (
	UDPQuerySize = udpQuerySize
	exampleID    = 0x1234
)

// UDP returns the socket, for a server that ServeUDPForTest starts.
func (l *Listener) UDP() *net.UDPConn { return l.udp }

// ServeUDPForTest starts a server, and returns when it ends. It calls silent for each
// message that the server means not to answer.
func ServeUDPForTest(connection *net.UDPConn, handlers Handlers, log *slog.Logger, silent func()) error {
	s := newServer(handlers, log)
	return serveForTest(s.overUDP(connection), silent)
}

// ServeTCPForTest is ServeUDPForTest for TCP.
func ServeTCPForTest(listener net.Listener, handlers Handlers, log *slog.Logger, silent func()) error {
	s := newServer(handlers, log)
	return serveForTest(s.overTCP(listener), silent)
}

func serveForTest(library *dns.Server, silent func()) error {
	accept := library.MsgAcceptFunc
	library.MsgAcceptFunc = func(m *dns.Msg) dns.MsgAcceptAction {
		action := accept(m)
		if action == dns.MsgIgnore {
			silent()
		}
		return action
	}
	library.MsgInvalidFunc = func(*dns.Msg, error) { silent() }
	return library.ListenAndServe()
}

// OneConnection is a listener that accepts one connection, and no more until it ends.
type OneConnection struct {
	accepted chan net.Conn
	closed   chan struct{}
}

func NewOneConnection(connection net.Conn) *OneConnection {
	l := &OneConnection{accepted: make(chan net.Conn, 1), closed: make(chan struct{})}
	l.accepted <- connection
	return l
}

func (l *OneConnection) Accept() (net.Conn, error) {
	select {
	case connection := <-l.accepted:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// End makes a server that is not shutting down stop.
func (l *OneConnection) End() { close(l.closed) }

func (l *OneConnection) Close() error { return nil }

func (l *OneConnection) Addr() net.Addr { return &net.TCPAddr{} }

// Message is what tests need to know of a message.
type Message struct {
	Response
	UDPSize   int
	DNSSEC    bool
	Truncated bool
}

// ReadMessage decodes any message, and refuses what a node would refuse.
func ReadMessage(message []byte) (Message, error) {
	if err := checkNames(message); err != nil {
		return Message{}, err
	}
	m := &dns.Msg{Data: append(make([]byte, dns.MsgPrefixSize), message...)}
	if err := m.Unpack(); err != nil {
		return Message{}, err
	}
	return Message{received(m), int(m.UDPSize), m.Security, m.Truncated}, nil
}

// Example is a value of a record set, which can be a wrong one.
type Example struct {
	Type Type
	Text string
}

// StoredExamples has one good value of each type that can be stored.
func StoredExamples() (examples []Example) {
	for _, t := range StoredTypes() {
		examples = append(examples, Example{t, storedTypes[t].example})
	}
	return examples
}

// ValuesOfTests has the values of other tests, good and wrong ones.
func ValuesOfTests() []Example {
	examples := StoredExamples()
	for _, v := range refusedValues {
		examples = append(examples, Example{v.recordType, v.text})
	}
	for _, v := range comparedValues {
		examples = append(examples, Example{v.recordType, v.a}, Example{v.recordType, v.b})
	}
	return examples
}

func StoredTypes() (types []Type) {
	for t := range storedTypes {
		types = append(types, t)
	}
	slices.Sort(types)
	return types
}

// MessagesOfTests has the packets of other tests. Some are too large for UDP.
func MessagesOfTests() (messages [][]byte) {
	add := func(m []byte) { messages = append(messages, m) }
	for _, name := range [][]byte{raw("www", "example", "com"), raw("www.example", "com")} {
		for _, build := range placesOfNames() {
			add(build(name))
		}
	}
	for _, mailbox := range [][]byte{raw("joe.north", "example"), raw(`joe\`, "north", "example")} {
		for _, build := range placesOfMailboxes() {
			add(message(0, 1, build(mailbox)))
		}
	}
	for _, m := range messagesWithOtherDots() {
		add(m)
	}
	for _, m := range malformedMessages() {
		add(m)
	}
	for _, r := range recordsThatTakeMuchMemory() {
		add(r.message())
	}
	add(pointerIntoMailbox())
	add(longestNameBehindAPointer())
	return messages
}

func PackQuery(q Query) []byte {
	m, err := newQuery(q)
	if err != nil {
		panic(err)
	}
	packet := m.Data[dns.MsgPrefixSize:]
	binary.BigEndian.PutUint16(packet, exampleID)
	return packet
}

// PackUpdate makes an update that adds an address, signed if there is a key.
func PackUpdate(zone, keyName Name, key *Key) []byte {
	m := dns.NewMsg(string(zone), dns.TypeSOA)
	m.ID = exampleID
	m.Opcode = dns.OpcodeUpdate
	m.Ns = toRRs([]Record{{Name: "new." + zone, TTL: 60, Data: Alias(zone)}})
	if key != nil {
		m.Pseudo = []dns.RR{dns.NewTSIG(string(keyName), string(key.Algorithm)+".", responseFudge)}
	}
	err := m.Pack()
	if err == nil && key != nil {
		err = dns.TSIGSign(m, signer{*key}, &dns.TSIGOption{})
	}
	if err != nil {
		panic(err)
	}
	return m.Data[dns.MsgPrefixSize:]
}

// These are for tests in wire_test, which can use the packages that import this one.

// SignForTest adds a TSIG record to a message without the help of the library.
func SignForTest(packet []byte, keyName string, key Key) []byte {
	const fudge = 300
	name := func(n string) []byte { return raw(strings.Split(strings.TrimSuffix(n, "."), ".")...) }
	at := uint64(time.Now().Unix())
	var signedAt []byte
	signedAt = binary.BigEndian.AppendUint16(signedAt, uint16(at>>32))
	signedAt = binary.BigEndian.AppendUint32(signedAt, uint32(at))
	signedAt = binary.BigEndian.AppendUint16(signedAt, fudge)
	algorithm := name(string(key.Algorithm))

	mac := hmac.New(hashes[key.Algorithm], key.Secret)
	mac.Write(packet)
	mac.Write(name(strings.ToLower(keyName)))
	mac.Write([]byte{0, dns.ClassANY, 0, 0, 0, 0})
	mac.Write(algorithm)
	mac.Write(signedAt)
	mac.Write([]byte{0, 0, 0, 0})
	sum := mac.Sum(nil)

	data := append(bytes.Clone(algorithm), signedAt...)
	data = binary.BigEndian.AppendUint16(data, uint16(len(sum)))
	data = append(append(data, sum...), packet[0], packet[1], 0, 0, 0, 0)
	signed := append(bytes.Clone(packet), name(keyName)...)
	signed = append(signed, 0, byte(dns.TypeTSIG), 0, dns.ClassANY, 0, 0, 0, 0)
	signed = binary.BigEndian.AppendUint16(signed, uint16(len(data)))
	signed = append(signed, data...)
	binary.BigEndian.PutUint16(signed[10:], binary.BigEndian.Uint16(signed[10:])+1)
	return signed
}

// recorder is a connection on which a client only reads.
type recorder struct {
	net.Conn
	written bytes.Buffer
}

func (r *recorder) Write(p []byte) (int, error) { return r.written.Write(p) }

func (r *recorder) SetWriteDeadline(time.Time) error { return nil }

func (r *recorder) Close() error { return nil }

func (r *recorder) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

type recordingWriter struct {
	dns.ResponseWriter
	conn *halfCloseConn
}

func (w recordingWriter) Conn() net.Conn { return w.conn }

func (w recordingWriter) RemoteAddr() net.Addr { return w.conn.RemoteAddr() }

func (w recordingWriter) Write(p []byte) (int, error) { return w.conn.Write(p) }

func (w recordingWriter) Close() error { return w.conn.Close() }

func newRecordingWriter() (recordingWriter, *recorder) {
	sent := &recorder{}
	return recordingWriter{conn: newHalfCloseConn(sent)}, sent
}

func (r *recorder) replies() [][]byte {
	var replies [][]byte
	for stream := r.written.Bytes(); len(stream) > 0; {
		size := 2 + int(binary.BigEndian.Uint16(stream))
		replies = append(replies, stream[2:size])
		stream = stream[size:]
	}
	return replies
}

// Respond returns the replies to one message over TCP, from the same steps as the
// server's, which is all in one goroutine. The error is about something that no
// message may cause, such as a panic. A message that the server does not accept
// has no replies.
func Respond(handlers Handlers, packet []byte) ([][]byte, error) {
	var log bytes.Buffer
	replies, err := newServer(handlers, slog.New(slog.NewTextHandler(&log, nil))).respond(packet)
	if log.Len() > 0 {
		return nil, fmt.Errorf("the server logged %s", log.String())
	}
	return replies, err
}

func (s *server) respond(packet []byte) ([][]byte, error) {
	m := &dns.Msg{Data: append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)}
	m.Options = dns.MsgOptionUnpackQuestion
	if m.Unpack() != nil || s.accept(m) != dns.MsgAccept {
		return nil, nil
	}
	m.Options = dns.MsgOptionUnpack
	w, sent := newRecordingWriter()
	s.ServeDNS(context.Background(), w, m)
	replies := sent.replies()
	if len(replies) == 0 {
		return nil, errors.New("the message has no reply")
	}
	return replies, nil
}

// Reply is what a client reads from the replies to one message.
type Reply struct {
	Code Code
	// IsSigned is whether the request and every reply have a signature. Those of
	// the replies are good.
	IsSigned bool
	Answer   []Record
}

// ReadReplies decodes the replies to a request, and checks what it can
// without knowing the question.
func ReadReplies(request []byte, replies [][]byte, key Key) (Reply, error) {
	result := Reply{}
	asked := &dns.Msg{Data: append(make([]byte, 2), request...)}
	var options dns.TSIGOption
	// The rest of a broken message can hide the signature that was put after it.
	if err := asked.Unpack(); err == nil && signatureOf(asked) != nil {
		options.RequestMAC = signatureOf(asked).MAC
		result.IsSigned = true
	}
	for i, reply := range replies {
		m := &dns.Msg{Data: append(make([]byte, 2), reply...)}
		if err := m.Unpack(); err != nil {
			return Reply{}, fmt.Errorf("reply %d: %w", i, err)
		}
		if m.ID != asked.ID || !m.Response || m.Opcode != asked.Opcode {
			return Reply{}, fmt.Errorf("reply %d has the header %+v", i, m.MsgHeader)
		}
		if t := signatureOf(m); t == nil || t.MACSize == 0 {
			result.IsSigned = false
		} else if options.RequestMAC == "" {
			return Reply{}, fmt.Errorf("reply %d has a signature, and the request does not", i)
		} else if err := dns.TSIGVerify(m, signer{key}, &options); err != nil {
			return Reply{}, fmt.Errorf("reply %d, with the MAC %s: %w", i, hex.EncodeToString([]byte(t.MAC)), err)
		}
		options.TimersOnly = true
		result.Code = Code(m.Rcode)
		result.Answer = append(result.Answer, fromRRs(m.Answer)...)
	}
	return result, nil
}
