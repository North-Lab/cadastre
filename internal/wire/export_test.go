package wire

import (
	"encoding/binary"
	"log/slog"
	"net"
	"slices"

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
	s := &server{handlers.Query, handlers.Updates, log}
	return serveForTest(s.overUDP(connection), silent)
}

// ServeTCPForTest is ServeUDPForTest for TCP.
func ServeTCPForTest(listener net.Listener, handlers Handlers, log *slog.Logger, silent func()) error {
	s := &server{handlers.Query, handlers.Updates, log}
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
