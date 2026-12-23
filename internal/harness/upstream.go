package harness

import (
	"encoding/binary"
	"io"
	"net"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// UpstreamQuery is what a fake upstream was asked, over udp, tcp, dot or doh.
type UpstreamQuery struct {
	dnsmessage.Message
	Network string
	// Connection counts the connections of a SecureUpstream from 1.
	Connection int
}

func (q UpstreamQuery) Name() string { return q.Questions[0].Name.String() }

// IsCheck reports whether a node asks only to find out if the upstream works.
func (q UpstreamQuery) IsCheck() bool {
	return q.Name() == "." && q.Questions[0].Type == dnsmessage.TypeNS
}

func (q UpstreamQuery) WantsDNSSEC() bool {
	return len(q.Additionals) == 1 && q.Additionals[0].Header.DNSSECAllowed()
}

// Reply answers a query as a resolver does.
func (q UpstreamQuery) Reply(answers ...dnsmessage.Resource) *dnsmessage.Message {
	return &dnsmessage.Message{
		Header:    dnsmessage.Header{ID: q.ID, Response: true, RecursionDesired: true, RecursionAvailable: true},
		Questions: q.Questions,
		Answers:   answers,
	}
}

func (q UpstreamQuery) Negative(code dnsmessage.RCode, authorities ...dnsmessage.Resource) *dnsmessage.Message {
	m := q.Reply()
	m.RCode, m.Authorities = code, authorities
	return m
}

// StartUpstream starts a DNS server on a local address, which it returns. It
// answers each query with what answer returns, or not at all if that is nil.
func StartUpstream(t testing.TB, answer func(UpstreamQuery) *dnsmessage.Message) string {
	t.Helper()
	tcp, udp := listenOnOnePort(t)
	t.Cleanup(func() { tcp.Close(); udp.Close() })
	respond := responder(t, answer)
	go serveUDP(udp, func(packet []byte) []byte { return respond("udp", 0, packet) })
	go serveTCP(tcp, func(packet []byte) []byte { return respond("tcp", 0, packet) })
	return tcp.Addr().String()
}

func responder(t testing.TB, answer func(UpstreamQuery) *dnsmessage.Message) func(network string, connection int, packet []byte) []byte {
	return func(network string, connection int, packet []byte) []byte {
		q := UpstreamQuery{Network: network, Connection: connection}
		if err := q.Unpack(packet); err != nil || len(q.Questions) != 1 {
			t.Errorf("the upstream was sent %x: %v", packet, err)
			return nil
		}
		m := answer(q)
		if m == nil {
			return nil
		}
		response, err := m.Pack()
		if err != nil {
			t.Error(err)
		}
		return response
	}
}

// listenOnOnePort tries again when something else has the UDP port of the same
// number as the free TCP port.
func listenOnOnePort(t testing.TB) (net.Listener, net.PacketConn) {
	t.Helper()
	var taken error
	for range 20 {
		tcp, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		udp, err := net.ListenPacket("udp", tcp.Addr().String())
		if err == nil {
			return tcp, udp
		}
		tcp.Close()
		taken = err
	}
	t.Fatal(taken)
	return nil, nil
}

func serveUDP(socket net.PacketConn, respond func(packet []byte) []byte) {
	buffer := make([]byte, 4096)
	for {
		n, from, err := socket.ReadFrom(buffer)
		if err != nil {
			return
		}
		query := append([]byte{}, buffer[:n]...)
		go func() {
			if response := respond(query); response != nil {
				socket.WriteTo(response, from)
			}
		}()
	}
}

func serveTCP(listener net.Listener, respond func(packet []byte) []byte) {
	for {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer connection.Close()
			var length [2]byte
			if _, err := io.ReadFull(connection, length[:]); err != nil {
				return
			}
			query := make([]byte, binary.BigEndian.Uint16(length[:]))
			if _, err := io.ReadFull(connection, query); err != nil {
				return
			}
			if response := respond(query); response != nil {
				connection.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(response))), response...))
			}
		}()
	}
}
