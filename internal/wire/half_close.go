package wire

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	// replyTimeout is how long a message without a handler counts as one that may still
	// get a reply.
	replyTimeout = 5 * time.Second
	// replyWriteTimeout is for a client that does not read what it asked for.
	replyWriteTimeout = 4 * time.Second
	// maxUnanswered is how many queries of one connection can be in progress. Each can
	// be 64 KiB large.
	maxUnanswered = 16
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
	return newHalfCloseConn(connection), nil
}

func newHalfCloseConn(connection net.Conn) *halfCloseConn {
	return &halfCloseConn{
		Conn: connection, from: bufio.NewReader(connection), replied: make(chan struct{}, 1),
		replying: make(turns, 1), writing: make(turns, 1), transferring: make(turns, 1),
	}
}

type halfCloseConn struct {
	net.Conn
	from    *bufio.Reader
	queries frameCounter
	replied chan struct{}

	// replying lets one reply at a time be packed.
	replying turns
	// writing makes each reply's deadline its own.
	writing turns
	// transferring lets a client have one zone transfer at a time.
	transferring turns

	mu sync.Mutex
	// settled is how many messages need no more waiting: those that have their last
	// reply, and those that never get one.
	settled int
	// serving is how many messages have a handler at work, which will reply.
	serving   int
	transfers int
	// broken is whether the connection has ended while replies can still be due.
	broken bool
}

// turns is a lock that goes to whoever has waited longest. With a sync.Mutex, a zone
// transfer could send many messages before another reply gets its turn.
type turns chan struct{}

func (t turns) take() { t <- struct{}{} }

func (t turns) leave() { <-t }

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
	c.transferring.take()
	return func() {
		c.transferring.leave()
		count(-1)
	}
}

func (c *halfCloseConn) isTransferring() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.transfers > 0
}

// Read returns no more than one message, and starts another only when few enough wait
// for their reply. It holds back the end of the stream until every query has its reply.
// While there is a zone transfer it goes on reading, because closing a connection with
// a query that nobody read would also throw away the rest of the zone.
func (c *halfCloseConn) Read(p []byte) (int, error) {
	if c.queries.isBetween() {
		c.waitForPlace()
	}
	if c.isBroken() {
		return 0, net.ErrClosed
	}
	p = p[:min(len(p), c.queries.wanted())]
	n, err := c.from.Read(p)
	for n == 0 && errors.Is(err, os.ErrDeadlineExceeded) && c.isTransferring() {
		c.Conn.SetReadDeadline(time.Now().Add(tcpIdleTimeout))
		n, err = c.from.Read(p)
	}
	c.queries.add(p[:n])
	if errors.Is(err, io.EOF) {
		c.waitUntilUnanswered(0)
	}
	return n, err
}

// serve says that a message will get its reply, however long that takes, until the
// caller ends it.
func (c *halfCloseConn) serve() (end func()) {
	count := func(n int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.serving += n
	}
	count(1)
	return func() { count(-1) }
}

// startReply waits until no other reply is being packed or sent, or a client that does
// not read would cost one packed reply for each query. The caller ends it.
func (c *halfCloseConn) startReply() (end func()) {
	c.replying.take()
	return c.replying.leave
}

func (c *halfCloseConn) waitForPlace() {
	if c.unanswered() < maxUnanswered {
		return
	}
	c.waitUntilUnanswered(maxUnanswered - 1)
	// The library set the deadline before the wait.
	c.Conn.SetReadDeadline(time.Now().Add(tcpIdleTimeout))
}

// waitUntilUnanswered forgets the messages that never get a reply, such as responses. The
// library drops them without a word, but no message waits long for its handler.
func (c *halfCloseConn) waitUntilUnanswered(atMost int) {
	for c.unanswered() > atMost && !c.isBroken() {
		select {
		case <-c.replied:
		case <-time.After(replyTimeout):
			c.forgetUnserved()
		}
	}
}

// Close is for the library, which calls it when it stops reading. That can be because
// no query came for a while, with replies to earlier ones still due.
func (c *halfCloseConn) Close() error {
	c.waitUntilUnanswered(0)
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

func (c *halfCloseConn) isBroken() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.broken
}

// unanswered is for the goroutine that reads, as is forgetUnserved.
func (c *halfCloseConn) unanswered() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.queries.complete - c.settled
}

func (c *halfCloseConn) forgetUnserved() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settled = max(c.settled, c.queries.complete-c.serving)
}

// expectAnotherReply says that the next reply is not the last one to its query.
func (c *halfCloseConn) expectAnotherReply() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settled--
}

// Write is called once for each reply. After an error the client cannot tell
// where the next reply starts, so the connection ends.
func (c *halfCloseConn) Write(p []byte) (int, error) {
	c.writing.take()
	c.Conn.SetWriteDeadline(time.Now().Add(replyWriteTimeout))
	n, err := c.Conn.Write(p)
	c.writing.leave()
	if err != nil {
		c.breakOff()
	}
	c.mu.Lock()
	c.settled++
	c.mu.Unlock()
	c.wake()
	return n, err
}

// wake lets waitUntilUnanswered look again.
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

func (f *frameCounter) isBetween() bool { return f.missing == 0 && len(f.length) == 0 }

// wanted is how much is still to come of the current length or message.
func (f *frameCounter) wanted() int {
	if f.missing > 0 {
		return f.missing
	}
	return 2 - len(f.length)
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
