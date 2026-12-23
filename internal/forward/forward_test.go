package forward

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/wire"
)

// serveUDP answers each query with the packet that respond gives.
func serveUDP(t *testing.T, respond func(query dnsmessage.Message) dnsmessage.Message) netip.AddrPort {
	t.Helper()
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.Close() })
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, from, err := socket.ReadFrom(buffer)
			if err != nil {
				return
			}
			var query dnsmessage.Message
			if err := query.Unpack(buffer[:n]); err != nil {
				t.Error(err)
				continue
			}
			go func() {
				response := respond(query)
				response.ID, response.Response, response.Questions = query.ID, true, query.Questions
				packet, err := response.Pack()
				if err != nil {
					t.Error(err)
				}
				socket.WriteTo(packet, from)
			}()
		}
	}()
	return netip.MustParseAddrPort(socket.LocalAddr().String())
}

func answererOf(t *testing.T, log io.Writer, server netip.AddrPort) *Answerer {
	t.Helper()
	return New(t.Context(), func() []netip.AddrPort { return []netip.AddrPort{server} }, slog.New(slog.NewTextHandler(log, nil)))
}

func question(name string) wire.Query {
	return wire.Query{Name: wire.Name(name), Type: wire.TypeA, RecursionDesired: true}
}

func addressOf(name dnsmessage.Name) dnsmessage.Resource {
	return dnsmessage.Resource{
		Header: dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET, TTL: 3600},
		Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}},
	}
}

func TestQuestionsBeyondTheLimitFailAtOnce(t *testing.T) {
	t.Parallel()
	const limit = 2
	arrived, release := make(chan struct{}, limit), make(chan struct{})
	server := serveUDP(t, func(query dnsmessage.Message) dnsmessage.Message {
		if strings.HasPrefix(query.Questions[0].Name.String(), "slow") {
			arrived <- struct{}{}
			<-release
		}
		return dnsmessage.Message{Answers: []dnsmessage.Resource{addressOf(query.Questions[0].Name)}}
	})
	a := answererOf(t, io.Discard, server)
	a.waiting = make(chan struct{}, limit)
	if got := a.Answer(question("cached.example.")); len(got.Answer) != 1 {
		t.Fatalf("answered %+v", got)
	}

	answers := make(chan wire.Response, limit)
	for i := range limit {
		go func() { answers <- a.Answer(question(fmt.Sprintf("slow%d.example.", i))) }()
	}
	for range limit {
		<-arrived
	}
	start := time.Now()
	if got := a.Answer(question("more.example.")); got.Code != wire.ServerFailure {
		t.Errorf("a question beyond the limit answers %+v", got)
	}
	if got := a.Answer(question("cached.example.")); len(got.Answer) != 1 {
		t.Errorf("a cached name answers %+v", got)
	}
	if passed := time.Since(start); passed > attemptTimeout/2 {
		t.Errorf("the answers took %s", passed)
	}
	close(release)
	for range limit {
		if got := <-answers; len(got.Answer) != 1 {
			t.Errorf("a question that waited answers %+v", got)
		}
	}
	for i := range 2 * limit {
		if got := a.Answer(question(fmt.Sprintf("later%d.example.", i))); len(got.Answer) != 1 {
			t.Errorf("a later question answers %+v", got)
		}
	}
}

func TestOneProblemDoesNotHideAnotherInTheLog(t *testing.T) {
	t.Parallel()
	server := serveUDP(t, func(dnsmessage.Message) dnsmessage.Message {
		return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeServerFailure}}
	})
	var log bytes.Buffer
	a := answererOf(t, &log, server)
	for round := range 2 {
		slots := a.waiting
		a.waiting = make(chan struct{})
		a.Answer(question(fmt.Sprintf("full%d.example.", round)))
		a.waiting = slots
		a.Answer(question(fmt.Sprintf("failing%d.example.", round)))
	}
	for _, message := range []string{"too many questions", "no upstream answered"} {
		if logged := strings.Count(log.String(), message); logged != 1 {
			t.Errorf("%q was logged %d times, want once: %s", message, logged, log.String())
		}
	}
	if !strings.Contains(log.String(), server.String()) {
		t.Errorf("the log does not say which upstream failed: %s", log.String())
	}
}

// paddedUpstream sends as many unrelated records as fit with each answer: with
// an address for names that start with a, and with an SOA for all others.
func paddedUpstream(t *testing.T) netip.AddrPort {
	t.Helper()
	server := serveUDP(t, func(dnsmessage.Message) dnsmessage.Message {
		return dnsmessage.Message{Header: dnsmessage.Header{Truncated: true}}
	})
	listener, err := net.Listen("tcp", server.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	padding := make([]dnsmessage.Resource, 4000)
	for i := range padding {
		padding[i] = addressOf(dnsmessage.MustNewName("unrelated.example."))
	}
	soa := dnsmessage.Resource{
		Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("example."), Class: dnsmessage.ClassINET, TTL: 3600},
		Body:   &dnsmessage.SOAResource{NS: dnsmessage.MustNewName("ns.example."), MBox: dnsmessage.MustNewName("joe.example."), MinTTL: 3600},
	}
	respond := func(connection net.Conn) error {
		defer connection.Close()
		var length [2]byte
		if _, err := io.ReadFull(connection, length[:]); err != nil {
			return err
		}
		packet := make([]byte, binary.BigEndian.Uint16(length[:]))
		if _, err := io.ReadFull(connection, packet); err != nil {
			return err
		}
		var m dnsmessage.Message
		if err := m.Unpack(packet); err != nil {
			return err
		}
		m.Response, m.Additionals = true, nil
		if name := m.Questions[0].Name; name.Data[0] == 'a' {
			m.Answers = append([]dnsmessage.Resource{addressOf(name)}, padding...)
		} else {
			m.RCode, m.Authorities = dnsmessage.RCodeNameError, append([]dnsmessage.Resource{soa}, padding...)
		}
		packet, err := m.Pack()
		if err != nil {
			return err
		}
		_, err = connection.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...))
		return err
	}
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			if err := respond(connection); err != nil {
				t.Error(err)
			}
		}
	}()
	return server
}

// It is not parallel, because it measures the memory of the whole process.
func TestFloodedCacheTakesNoMoreMemoryThanItsLimit(t *testing.T) {
	const limit = 512 << 10
	a := answererOf(t, io.Discard, paddedUpstream(t))
	a.cache = newCache(limit)
	heap := func() int {
		var stats runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&stats)
		return int(stats.HeapAlloc)
	}
	a.Answer(question("a.example."))
	before := heap()
	for i := 0; a.cache.recent.Len() == i+1; i++ {
		kind := []string{"a", "n"}[i%2]
		if got := a.Answer(question(fmt.Sprintf("%s%d.example.", kind, i))); len(got.Answer)+len(got.Authority) != 1 {
			t.Fatalf("answered %s with %d and %d records", got.Code, len(got.Answer), len(got.Authority))
		}
	}
	taken := heap() - before
	t.Logf("%d entries take %d bytes of %d", a.cache.recent.Len(), taken, limit)
	if taken > limit*5/4 {
		t.Errorf("the full cache takes %d bytes, and its limit is %d", taken, limit)
	}
	runtime.KeepAlive(a)
}
