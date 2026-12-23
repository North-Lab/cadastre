package wire_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/special"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

const (
	keyName = wire.Name("tool.")
	// maxQueries is how many the library takes over one connection.
	maxQueries = 1024
)

var updateKey = wire.Key{Algorithm: wire.HMACSHA256, Secret: []byte("0123456789abcdef0123456789abcdef")}

// handlers are those of a node with zones of every kind and a filter. Only the
// upstreams and the changes that updates make are not real.
func handlers(t testing.TB) wire.Handlers {
	t.Helper()
	local := zones.NewStore()
	apply := func(change zones.Change) {
		t.Helper()
		if err := change.Check(); err != nil {
			t.Fatal(err)
		}
		if _, err := local.Apply(owners.Owner{}, change); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"home.example", "over.example", "2.0.192.in-addr.arpa"} {
		apply(zones.Change{Operation: zones.CreateZone, Zone: &zones.Zone{
			ID: name, Name: name, Overlay: name == "over.example", SOA: zones.SOA{PrimaryServer: name, Mailbox: `joe\.north.example`, TTL: 60, NegativeTTL: 60},
		}})
	}
	add := func(zone, name, recordType string, values ...string) {
		t.Helper()
		apply(zones.Change{Operation: zones.CreateRecordSet, RecordSet: &zones.RecordSet{
			ID: name + recordType, ZoneID: zone, Name: name, Type: recordType, TTL: 60, Values: values, ReverseRecords: recordType == "A" && name[0] != '*',
		}})
	}
	for _, e := range wire.StoredExamples() {
		if e.Type != wire.TypeCNAME {
			add("home.example", e.Type.String()+".home.example", e.Type.String(), e.Text)
		}
	}
	add("home.example", "home.example", "NS", "a.home.example.", "ns.example.net.")
	add("home.example", "*.wild.home.example", "A", "192.0.2.7")
	add("home.example", "alias.home.example", "CNAME", "a.home.example.")
	add("home.example", "loop.home.example", "CNAME", "LOOP2.home.example.")
	add("home.example", "loop2.home.example", "CNAME", "loop.home.example.")
	add("home.example", "out.home.example", "CNAME", "www.example.net.")
	add("home.example", "deeper.home.example", "DNAME", "a.deeper.home.example.")
	add("home.example", "ns.below.home.example", "A", "192.0.2.8")
	add("home.example", "below.home.example", "NS", "ns.below.home.example.")
	add("home.example", "large.home.example", "TXT", wire.FormatText(string(make([]byte, 3000))))
	add("over.example", "www.over.example", "A", "192.0.2.9")

	filter := filtering.NewStore(networks.NewStore())
	for _, change := range []filtering.Change{
		{Operation: filtering.CreatePolicy, Policy: &filtering.Policy{ID: "p", Name: "p", Block: []string{"bad.example"}, BlockedAnswer: filtering.ZeroAddress}},
		{Operation: filtering.CreateDefaultPolicy, DefaultPolicy: &filtering.DefaultPolicy{PolicyID: "p"}},
	} {
		if _, err := filter.Apply(owners.Owner{}, change); err != nil {
			t.Fatal(err)
		}
	}
	return wire.Handlers{Query: query.Handler(settings.NewStore(), local, filter, nil, fakeUpstreams{}), Updates: updater{}}
}

// fakeUpstreams are asked for every name that is not special, and give an answer
// that depends only on the name.
type fakeUpstreams struct{}

func (fakeUpstreams) Enabled() bool { return true }

func (fakeUpstreams) Answer(q wire.Query) wire.Response {
	if response, ok := special.Answer(q); ok {
		return response
	}
	alias := func(target wire.Name) wire.Response {
		return wire.Response{Answer: []wire.Record{{Name: q.Name, TTL: 60, Data: wire.Alias(target)}}}
	}
	switch q.Name[0] {
	case 'x':
		soa := wire.SOA{PrimaryServer: ".", NegativeTTL: 60}
		return wire.Response{Code: wire.NameError, Authority: []wire.Record{{Name: ".", TTL: 60, Data: soa.Data()}}}
	case 'y':
		return wire.Response{Code: wire.ServerFailure}
	case 'z':
		return alias("www.bad.example.")
	}
	return alias("www.example.net.")
}

// updater takes every update with a good signature, and changes nothing.
type updater struct{}

func (updater) Allows(netip.Addr) bool { return true }

func (updater) Key(name wire.Name) (wire.Key, wire.Code) {
	if name != keyName {
		return wire.Key{}, wire.BadKey
	}
	return updateKey, wire.Success
}

func (updater) Update(wire.Update) wire.Code { return wire.Success }

func (updater) LogRefusal(netip.Addr, wire.Name, wire.Code) {}

// overTCP sends what a client sends over one connection, ends that direction, and
// returns every answer. The client's clock is fake, so that waiting takes no time.
func overTCP(t *testing.T, handlers wire.Handlers, log *slog.Logger, stream []byte) (answers [][]byte, silent int) {
	synctest.Test(t, func(t *testing.T) {
		fromClient, toServer := net.Pipe()
		toClient, fromServer := net.Pipe()
		listener := &oneConnection{accepted: make(chan net.Conn, 1), closed: make(chan struct{})}
		listener.accepted <- serverSide{Conn: fromClient, out: fromServer}
		unanswered, served := make(chan struct{}, maxQueries), make(chan error, 1)
		go func() {
			served <- wire.ServeTCPForTest(listener, handlers, log, func() { unanswered <- struct{}{} })
		}()
		go func() {
			// The server may stop reading, after too many queries.
			toServer.Write(stream)
			toServer.Close()
		}()
		for {
			answer, err := readFrame(toClient)
			if err != nil {
				if err != io.EOF {
					t.Errorf("the answers end in the middle of one: %v", err)
				}
				break
			}
			answers = append(answers, answer)
		}
		close(listener.closed)
		if err := <-served; err != nil {
			t.Error(err)
		}
		silent = len(unanswered)
	})
	return answers, silent
}

// The library closes a connection after the last query that it takes, whatever else is
// still being answered.
func TestLastQueryOfAConnectionDoesNotCutOffTheOthers(t *testing.T) {
	t.Parallel()
	query := frame(wire.PackQuery(wire.Query{Name: "www.example.", Type: wire.TypeA}))
	var asked atomic.Int32
	slow := wire.Handlers{Query: func(wire.Query) wire.Response {
		if asked.Add(1) < maxQueries {
			time.Sleep(time.Second)
		}
		return wire.Response{}
	}}
	answers, _ := overTCP(t, slow, slog.New(slog.DiscardHandler), bytes.Repeat(query, maxQueries))
	if len(answers) != maxQueries {
		t.Errorf("%d queries got %d answers", maxQueries, len(answers))
	}
}

func readFrame(from io.Reader) ([]byte, error) {
	var length [2]byte
	if _, err := io.ReadFull(from, length[:]); err != nil {
		return nil, err
	}
	message := make([]byte, binary.BigEndian.Uint16(length[:]))
	if _, err := io.ReadFull(from, message); err != nil {
		return nil, io.ErrUnexpectedEOF
	}
	return message, nil
}

func frame(message []byte) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(message))), message...)
}

// serverSide is a connection whose two directions end apart from each other.
type serverSide struct {
	net.Conn
	out net.Conn
}

func (c serverSide) Write(p []byte) (int, error) { return c.out.Write(p) }

func (c serverSide) Close() error { c.out.Close(); return c.Conn.Close() }

func (c serverSide) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort("192.168.1.1:1053"))
}

type oneConnection struct {
	accepted chan net.Conn
	closed   chan struct{}
}

func (l *oneConnection) Accept() (net.Conn, error) {
	select {
	case connection := <-l.accepted:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *oneConnection) Close() error { return nil }

func (l *oneConnection) Addr() net.Addr { return &net.TCPAddr{} }
