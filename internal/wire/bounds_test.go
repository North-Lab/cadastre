package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// serveOverPipe returns the client's end of a connection without buffers. It is for a
// synctest bubble, in which waiting takes no time.
func serveOverPipe(t *testing.T, handlers Handlers) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	return serveConnection(t, client, server, handlers)
}

func serveConnection(t *testing.T, client, server net.Conn, handlers Handlers) net.Conn {
	t.Helper()
	listener := NewOneConnection(server)
	served := make(chan error, 1)
	go func() {
		served <- ServeTCPForTest(listener, handlers, slog.New(slog.DiscardHandler), func() {})
	}()
	t.Cleanup(func() {
		client.Close()
		listener.End()
		if err := <-served; err != nil {
			t.Error(err)
		}
		// The server does not wait for a connection that still waits for replies.
		time.Sleep(4 * replyTimeout)
	})
	return client
}

func queryWithID(id uint16) []byte {
	packet := message(1, 0, raw("www", "example"), []byte{0, 1, 0, 1})
	binary.BigEndian.PutUint16(packet, id)
	return packet
}

func framed(packet []byte) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)
}

func TestQueriesInProgressOnOneConnectionAreLimited(t *testing.T) {
	t.Parallel()
	const queries = 5 * maxUnanswered
	synctest.Test(t, func(t *testing.T) {
		var handled atomic.Int32
		release := make(chan struct{})
		connection := serveOverPipe(t, Handlers{Query: func(Query) Response {
			handled.Add(1)
			<-release
			return Response{}
		}})
		go func() {
			for id := range uint16(queries) {
				connection.Write(framed(queryWithID(id)))
			}
		}()
		synctest.Wait()
		if n := handled.Load(); n != maxUnanswered {
			t.Errorf("%d queries are in progress, want %d", n, maxUnanswered)
		}
		close(release)
		seen := map[uint16]bool{}
		for range queries {
			m, err := readReply(connection)
			if err != nil {
				t.Fatalf("after %d answers: %v", len(seen), err)
			}
			seen[m.ID] = true
		}
		if len(seen) != queries {
			t.Errorf("%d of %d queries were answered", len(seen), queries)
		}
	})
}

// A DNS update can take longer than any other answer, when the cluster has no leader.
func TestSlowAnswersKeepTheirPlaces(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		inProgress, most := 0, 0
		count := func(n int) {
			mu.Lock()
			defer mu.Unlock()
			inProgress += n
			most = max(most, inProgress)
		}
		connection := serveOverPipe(t, Handlers{Query: func(Query) Response {
			count(1)
			defer count(-1)
			time.Sleep(3 * replyTimeout)
			return Response{}
		}})
		const queries = 4 * maxUnanswered
		go func() {
			for id := range uint16(queries) {
				connection.Write(framed(queryWithID(id)))
			}
		}()
		for i := range queries {
			if _, err := readReply(connection); err != nil {
				t.Fatalf("after %d answers: %v", i, err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if most != maxUnanswered {
			t.Errorf("%d queries were in progress at once, want %d", most, maxUnanswered)
		}
	})
}

// sentAndEnded is a connection on which the client has sent all that it wanted to.
type sentAndEnded struct {
	net.Conn
	sent io.Reader
}

func (c sentAndEnded) Read(p []byte) (int, error) { return c.sent.Read(p) }

func TestSlowAnswerArrivesAfterTheClientHasEndedItsSide(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		near, far := net.Pipe()
		connection := serveConnection(t, near, sentAndEnded{far, bytes.NewReader(framed(queryWithID(7)))}, Handlers{Query: func(Query) Response {
			time.Sleep(3 * replyTimeout)
			return Response{}
		}})
		if m, err := readReply(connection); err != nil || m.ID != 7 {
			t.Errorf("the answer is %v, %v", m, err)
		}
	})
}

// Records and options take many times their size in the message once they are decoded.
func TestWaitingMessagesHoldLittleMemory(t *testing.T) {
	const size = 60_000
	www := append(raw("www", "example"), 0, 1, 0, 1)
	option := append([]byte{0, 0, 41, 4, 208, 0, 0, 0, 0, (size + 4) >> 8, (size + 4) & 0xFF, 0xFD, 0xE9, size >> 8, size & 0xFF}, make([]byte, size)...)
	withOption := append(message(1, 0, www), option...)
	withOption[11] = 1
	smallRecord := []byte{0, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, 1, 2, 3, 4}
	const count = size / 15
	broken := append(append(message(1, 0, www), bytes.Repeat(smallRecord, count)...), 'x')
	broken[6], broken[7] = count>>8, count&0xFF

	for name, packet := range map[string][]byte{"an EDNS option": withOption, "a mistake after many records": broken} {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			connection := serveOverPipe(t, Handlers{Query: func(Query) Response { <-release; return Response{} }})
			heap := func() int {
				var stats runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&stats)
				return int(stats.HeapAlloc)
			}
			frame := framed(packet)
			before := heap()
			for range maxUnanswered {
				connection.Write(frame)
			}
			// The replies to broken messages wait too, because nobody reads them.
			synctest.Wait()
			if perMessage := (heap() - before) / maxUnanswered; perMessage > 2*len(packet) {
				t.Errorf("%s: a message of %d bytes holds %d", name, len(packet), perMessage)
			}
			go io.Copy(io.Discard, connection)
			close(release)
			synctest.Wait()
		})
	}
}

// Without the limit on the time for a whole message, each byte would buy more of it.
func TestClientThatNeverFinishesAMessageIsCutOff(t *testing.T) {
	t.Parallel()
	for name, wait := range map[string]time.Duration{"slowly": time.Second, "never": time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			connection := serveOverPipe(t, Handlers{Query: func(Query) Response { return Response{} }})
			start := time.Now()
			go func() {
				for _, b := range append([]byte{0xFF, 0xFF}, make([]byte, 1000)...) {
					if _, err := connection.Write([]byte{b}); err != nil {
						return
					}
					select {
					case <-time.After(wait):
					case <-t.Context().Done():
						return
					}
				}
			}()
			if _, err := io.ReadFull(connection, make([]byte, 1)); err != io.EOF {
				t.Errorf("%s: reading gives %v, want the end", name, err)
			}
			if passed := time.Since(start); passed > tcpReadTimeout+replyTimeout {
				t.Errorf("%s: the connection was open for %s", name, passed)
			}
		})
	}
}

func TestOneConnectionCarriesAnyNumberOfQueries(t *testing.T) {
	t.Parallel()
	const queries, slowOnes = 5000, 100
	listener, err := Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	served := make(chan error, 1)
	var asked atomic.Int32
	go func() {
		served <- listener.Serve(ctx, Handlers{Query: func(Query) Response {
			if asked.Add(1)%(queries/slowOnes) == 0 {
				time.Sleep(10 * time.Millisecond)
			}
			return Response{}
		}}, slog.New(slog.DiscardHandler))
	}()
	connection := connect(t, listener.Addr())
	connection.SetDeadline(time.Now().Add(60 * time.Second))
	go func() {
		for id := range uint16(queries) {
			if _, err := connection.Write(framed(queryWithID(id))); err != nil {
				t.Errorf("query %d: %v", id, err)
				return
			}
		}
		connection.CloseWrite()
	}()
	answered := map[uint16]int{}
	for {
		m, err := readReply(connection)
		if err != nil {
			if err != io.EOF {
				t.Errorf("after %d answers: %v", len(answered), err)
			}
			break
		}
		answered[m.ID]++
	}
	for id := range uint16(queries) {
		if answered[id] != 1 {
			t.Fatalf("query %d has %d answers, and %d of %d queries have one", id, answered[id], len(answered), queries)
		}
	}
	stop()
	if err := <-served; err != nil {
		t.Error(err)
	}
}

func TestQueryWithoutAReplyDelaysTheEndOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ignored := queryWithID(1)
		ignored[2] |= 0x80
		near, far := net.Pipe()
		start := time.Now()
		connection := serveConnection(t, near, sentAndEnded{far, bytes.NewReader(append(framed(ignored), framed(queryWithID(2))...))},
			Handlers{Query: func(Query) Response { return Response{} }})
		if m, err := readReply(connection); err != nil || m.ID != 2 {
			t.Fatalf("the other query got %v, %v", m, err)
		}
		if _, err := connection.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("reading gives %v, want the end", err)
		}
		if passed := time.Since(start); passed != replyTimeout {
			t.Errorf("the connection ended after %s, want %s", passed, replyTimeout)
		}
	})
}

// The library reads until there is an error, and then closes the connection.
func TestFailedWriteEndsAConnectionWhileAnotherReplyIsDue(t *testing.T) {
	t.Parallel()
	for name, queries := range map[string]int{"after the client's last query": 2, "with every place taken": maxUnanswered + 1} {
		synctest.Test(t, func(t *testing.T) {
			client, far := net.Pipe()
			defer client.Close()
			var sent []byte
			for id := range queries {
				sent = append(sent, framed(queryWithID(uint16(id)))...)
			}
			connection := newHalfCloseConn(sentAndEnded{far, bytes.NewReader(sent)})
			for range queries {
				defer connection.serve()()
			}
			start, ended := time.Now(), make(chan time.Time, 1)
			go func() {
				for {
					if _, err := connection.Read(make([]byte, 512)); err != nil {
						connection.Close()
						ended <- time.Now()
						return
					}
				}
			}()
			if _, err := connection.Write([]byte{1}); err == nil {
				t.Fatal("a client that does not read got a reply")
			}
			synctest.Wait()
			select {
			case at := <-ended:
				if passed := at.Sub(start); passed != replyWriteTimeout {
					t.Errorf("%s: the connection ended after %s, want %s", name, passed, replyWriteTimeout)
				}
			default:
				t.Errorf("%s: the connection waits for the other replies", name)
				client.Close()
				for range queries {
					connection.settled++
				}
				connection.wake()
			}
		})
	}
}

// Messages that get no reply must not use up the places of those that do for good.
func TestMessagesWithoutAReplyDoNotBlockAConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		connection := serveOverPipe(t, Handlers{Query: func(Query) Response { return Response{} }})
		go func() {
			ignored := queryWithID(1)
			ignored[2] |= 0x80
			for range 3 * maxUnanswered {
				connection.Write(framed(ignored))
			}
			connection.Write(framed(queryWithID(2)))
		}()
		if m, err := readReply(connection); err != nil || m.ID != 2 {
			t.Errorf("the query after them got %v, %v", m, err)
		}
	})
}
