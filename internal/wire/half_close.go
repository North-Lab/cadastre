package wire

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	// replyTimeout is longer than any answer takes, and than any wait between two
	// messages of a zone transfer.
	replyTimeout = 5 * time.Second
	// replyWriteTimeout is for a client that does not read what it asked for.
	replyWriteTimeout = 4 * time.Second
)

// halfCloseListener accepts connections on which answers may still be due when
// the client sends no more, or has closed its side. The library then closes the
// connection, even if a handler is still waiting for an upstream or is in the
// middle of a zone transfer. It does the same after the last query that it takes
// over one connection.
type halfCloseListener struct{ net.Listener }

func (l halfCloseListener) Accept() (net.Conn, error) {
	connection, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &halfCloseConn{Conn: connection, replied: make(chan struct{}, 1)}, nil
}

type halfCloseConn struct {
	net.Conn
	queries frameCounter
	replied chan struct{}
	// waiting is done once, so that a query without a reply delays the end once.
	waiting sync.Once

	// writing makes each reply's deadline its own.
	writing sync.Mutex
	// transferring lets a client have one zone transfer at a time.
	transferring sync.Mutex

	mu        sync.Mutex
	replies   int
	transfers int
	broken    bool
}

// SetDeadline leaves writes alone. The library calls it before it waits for the
// next query, when the reply to an earlier one can still be on its way.
func (c *halfCloseConn) SetDeadline(at time.Time) error { return c.Conn.SetReadDeadline(at) }

// SetWriteDeadline does nothing, because Write sets the deadline. The library's
// is too short for a zone transfer over a slow network.
func (c *halfCloseConn) SetWriteDeadline(time.Time) error { return nil }

// startTransfer waits for the client's earlier zone transfers. Until the caller
// ends this one, the connection stays open even if no query comes.
func (c *halfCloseConn) startTransfer() (end func()) {
	count := func(n int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.transfers += n
	}
	count(1)
	c.transferring.Lock()
	return func() {
		c.transferring.Unlock()
		count(-1)
	}
}

func (c *halfCloseConn) isTransferring() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.transfers > 0
}

// Read holds back the end of the stream until every query has its reply. While
// there is a zone transfer it goes on reading, because closing a connection with
// a query that nobody read would also throw away the rest of the zone.
func (c *halfCloseConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	for n == 0 && errors.Is(err, os.ErrDeadlineExceeded) && c.isTransferring() {
		c.Conn.SetReadDeadline(time.Now().Add(tcpIdleTimeout))
		n, err = c.Conn.Read(p)
	}
	c.queries.add(p[:n])
	if errors.Is(err, io.EOF) {
		c.waiting.Do(c.waitForReplies)
	}
	return n, err
}

func (c *halfCloseConn) Close() error {
	c.waiting.Do(c.waitForReplies)
	return c.Conn.Close()
}

// breakOff closes the connection without waiting for replies.
func (c *halfCloseConn) breakOff() {
	c.mu.Lock()
	c.broken = true
	c.mu.Unlock()
	c.Conn.Close()
	c.wake()
}

func (c *halfCloseConn) waitForReplies() {
	for !c.isIdle() {
		select {
		case <-c.replied:
		case <-time.After(replyTimeout):
			return
		}
	}
}

func (c *halfCloseConn) isIdle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.broken || c.replies >= c.queries.complete
}

// expectAnotherReply says that the next reply is not the last one to its query.
func (c *halfCloseConn) expectAnotherReply() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replies--
}

// Write is called once for each reply. After an error the client cannot tell
// where the next reply starts, so the connection ends.
func (c *halfCloseConn) Write(p []byte) (int, error) {
	c.writing.Lock()
	c.Conn.SetWriteDeadline(time.Now().Add(replyWriteTimeout))
	n, err := c.Conn.Write(p)
	c.writing.Unlock()
	if err != nil {
		c.breakOff()
	}
	c.mu.Lock()
	c.replies++
	c.mu.Unlock()
	c.wake()
	return n, err
}

// wake lets waitForReplies look again.
func (c *halfCloseConn) wake() {
	select {
	case c.replied <- struct{}{}:
	default:
	}
}

// frameCounter counts the messages in a TCP stream, each of which has its
// length in two bytes in front.
type frameCounter struct {
	complete int
	// length has the bytes of a length that is not complete yet.
	length []byte
	// missing is how much of the current message is still to come.
	missing int
}

func (f *frameCounter) add(p []byte) {
	for len(p) > 0 {
		if f.missing == 0 {
			f.length = append(f.length, p[0])
			p = p[1:]
			if len(f.length) < 2 {
				continue
			}
			f.missing = int(f.length[0])<<8 | int(f.length[1])
			f.length = f.length[:0]
			if f.missing == 0 {
				f.complete++
			}
			continue
		}
		n := min(f.missing, len(p))
		p = p[n:]
		if f.missing -= n; f.missing == 0 {
			f.complete++
		}
	}
}
