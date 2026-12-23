package wire

import (
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// replyTimeout is longer than any answer takes.
const replyTimeout = 5 * time.Second

// halfCloseListener accepts connections that may be closed on the client's side
// while answers are still due. The library closes a connection at the end of
// what the client sends, even if a handler is still waiting for an upstream.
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

	mu      sync.Mutex
	replies int
}

// Read holds back the end of the stream until every query has its reply.
func (c *halfCloseConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.queries.add(p[:n])
	if errors.Is(err, io.EOF) {
		c.waitForReplies()
	}
	return n, err
}

func (c *halfCloseConn) waitForReplies() {
	timeout := time.After(replyTimeout)
	for !c.isIdle() {
		select {
		case <-c.replied:
		case <-timeout:
			return
		}
	}
}

func (c *halfCloseConn) isIdle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.replies >= c.queries.complete
}

// Write is called once for each reply.
func (c *halfCloseConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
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
