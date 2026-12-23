package harness

import (
	"encoding/binary"
	"io"
	"net"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// UpstreamQuery is what a fake upstream was asked, over udp or tcp.
type UpstreamQuery struct {
	dnsmessage.Message
	Network string
}

func (q UpstreamQuery) Name() string { return q.Questions[0].Name.String() }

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
func StartUpstream(t *testing.T, answer func(UpstreamQuery) *dnsmessage.Message) string {
	t.Helper()
	tcp, udp := listenOnOnePort(t)
	t.Cleanup(func() { tcp.Close(); udp.Close() })
	respond := func(network string, packet []byte) []byte {
		q := UpstreamQuery{Network: network}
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
	go serveUDP(udp, respond)
	go serveTCP(tcp, respond)
	return tcp.Addr().String()
}

// listenOnOnePort tries again when something else has the UDP port of the same
// number as the free TCP port.
func listenOnOnePort(t *testing.T) (net.Listener, net.PacketConn) {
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

func serveUDP(socket net.PacketConn, respond func(network string, packet []byte) []byte) {
	buffer := make([]byte, 4096)
	for {
		n, from, err := socket.ReadFrom(buffer)
		if err != nil {
			return
		}
		query := append([]byte{}, buffer[:n]...)
		go func() {
			if response := respond("udp", query); response != nil {
				socket.WriteTo(response, from)
			}
		}()
	}
}

func serveTCP(listener net.Listener, respond func(network string, packet []byte) []byte) {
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
			if response := respond("tcp", query); response != nil {
				connection.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(response))), response...))
			}
		}()
	}
}
