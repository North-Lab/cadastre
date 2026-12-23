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
// middle of a zone transfer.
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

	// writing makes each reply's deadline its own.
	writing sync.Mutex

	mu      sync.Mutex
	replies int
}

// SetDeadline leaves writes alone. The library calls it before it waits for the
// next query, when the reply to an earlier one can still be on its way.
func (c *halfCloseConn) SetDeadline(at time.Time) error { return c.Conn.SetReadDeadline(at) }

// SetWriteDeadline does nothing, because Write sets the deadline. The library's
// is too short for a zone transfer over a slow network.
func (c *halfCloseConn) SetWriteDeadline(time.Time) error { return nil }

// Read holds back the end of the stream until every query has its reply.
func (c *halfCloseConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.queries.add(p[:n])
	if errors.Is(err, io.EOF) || errors.Is(err, os.ErrDeadlineExceeded) {
		c.waitForReplies()
	}
	return n, err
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
	return c.replies >= c.queries.complete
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
		c.Conn.Close()
	}
	c.mu.Lock()
	c.replies++
	c.mu.Unlock()
	select {
	case c.replied <- struct{}{}:
	default:
	}
	return n, err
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
