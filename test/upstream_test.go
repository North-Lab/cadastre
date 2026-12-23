package test

import (
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
	"github.com/North-Lab/cadastre/internal/wire"
)

// fakeUpstream is a DNS server on a local socket that answers as a test says.
type fakeUpstream struct {
	address string

	t      *testing.T
	answer func(upstreamQuery) *dnsmessage.Message
	mu     sync.Mutex
	asked  []upstreamQuery
}

type upstreamQuery struct {
	dnsmessage.Message
	network string
}

func (q upstreamQuery) name() string { return q.Questions[0].Name.String() }

func (q upstreamQuery) wantsDNSSEC() bool {
	return len(q.Additionals) == 1 && q.Additionals[0].Header.DNSSECAllowed()
}

// reply answers a query as a resolver does.
func (q upstreamQuery) reply(answers ...dnsmessage.Resource) *dnsmessage.Message {
	return &dnsmessage.Message{
		Header:    dnsmessage.Header{ID: q.ID, Response: true, RecursionDesired: true, RecursionAvailable: true},
		Questions: q.Questions,
		Answers:   answers,
	}
}

func (q upstreamQuery) negative(code dnsmessage.RCode, authorities ...dnsmessage.Resource) *dnsmessage.Message {
	m := q.reply()
	m.RCode, m.Authorities = code, authorities
	return m
}

// startUpstream answers each query with what answer returns, or not at all if
// that is nil.
func startUpstream(t *testing.T, answer func(upstreamQuery) *dnsmessage.Message) *fakeUpstream {
	t.Helper()
	// The listener only finds a port that is free for both UDP and TCP.
	probe, err := wire.Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	u := &fakeUpstream{address: probe.Addr(), t: t, answer: answer}
	probe.Close()
	tcp, err := net.Listen("tcp", u.address)
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenPacket("udp", u.address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tcp.Close(); udp.Close() })
	go u.serveUDP(udp)
	go u.serveTCP(tcp)
	return u
}

func (u *fakeUpstream) serveUDP(socket net.PacketConn) {
	buffer := make([]byte, 4096)
	for {
		n, from, err := socket.ReadFrom(buffer)
		if err != nil {
			return
		}
		query := append([]byte{}, buffer[:n]...)
		go func() {
			if response := u.respond("udp", query); response != nil {
				socket.WriteTo(response, from)
			}
		}()
	}
}

func (u *fakeUpstream) serveTCP(listener net.Listener) {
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
			if response := u.respond("tcp", query); response != nil {
				connection.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(response))), response...))
			}
		}()
	}
}

func (u *fakeUpstream) respond(network string, packet []byte) []byte {
	q := upstreamQuery{network: network}
	if err := q.Unpack(packet); err != nil || len(q.Questions) != 1 {
		u.t.Errorf("the upstream was sent %x: %v", packet, err)
		return nil
	}
	u.mu.Lock()
	u.asked = append(u.asked, q)
	u.mu.Unlock()
	answer := u.answer(q)
	if answer == nil {
		return nil
	}
	response, err := answer.Pack()
	if err != nil {
		u.t.Error(err)
	}
	return response
}

// queries returns what the upstream was asked so far.
func (u *fakeUpstream) queries() []upstreamQuery {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamQuery{}, u.asked...)
}

func (u *fakeUpstream) requireQueries(t *testing.T, after string, want int) {
	t.Helper()
	if got := u.queries(); len(got) != want {
		t.Errorf("%s: the upstream was asked %d times, want %d: %+v", after, len(got), want, got)
	}
}

func createUpstream(t *testing.T, node *harness.Node, name, address string) client.Upstream {
	t.Helper()
	response, err := node.AdminClient().CreateUpstreamWithResponse(t.Context(), client.UpstreamSettings{Name: name, Address: address})
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON201 == nil {
		t.Fatalf("creating the upstream %s answered %s: %s", name, response.Status(), response.Body)
	}
	return *response.JSON201
}

func startForwarding(t *testing.T, answer func(upstreamQuery) *dnsmessage.Message) (*harness.Node, *fakeUpstream) {
	t.Helper()
	upstream := startUpstream(t, answer)
	node := harness.Start(t, harness.NewConfig(t))
	createUpstream(t, node, "fake", upstream.address)
	return node, upstream
}

func resource(name string, ttl uint32, body dnsmessage.ResourceBody) dnsmessage.Resource {
	return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Class: dnsmessage.ClassINET, TTL: ttl}, Body: body}
}

func addressRecord(name string, ttl uint32, last byte) dnsmessage.Resource {
	return resource(name, ttl, &dnsmessage.AResource{A: [4]byte{192, 0, 2, last}})
}

func cname(name string, ttl uint32, target string) dnsmessage.Resource {
	return resource(name, ttl, &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(target)})
}

func soaRecord(name string, ttl, minimum uint32) dnsmessage.Resource {
	return resource(name, ttl, &dnsmessage.SOAResource{NS: dnsmessage.MustNewName("ns." + name), MBox: dnsmessage.MustNewName("joe." + name), Serial: 1, MinTTL: minimum})
}

func rawRecord(name string, recordType dnsmessage.Type, ttl uint32, data string) dnsmessage.Resource {
	r := resource(name, ttl, &dnsmessage.UnknownResource{Type: recordType, Data: []byte(data)})
	return r
}
