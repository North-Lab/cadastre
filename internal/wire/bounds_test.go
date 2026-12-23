package wire

import (
	"encoding/binary"
	"io"
	"log/slog"
	"net"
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
		time.Sleep(2 * replyTimeout)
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
