// Package bounded keeps clients from using up a node's connections.
package bounded

import (
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/net/netutil"

	"github.com/North-Lab/cadastre/internal/logs"
)

const (
	maxConnections = 512
	// maxOfOneClient leaves room for several clients that each open all they can. Many
	// devices can share one address, such as those behind a Tailscale subnet router.
	maxOfOneClient = 64
	// maxOfOnePrefix is for the /64 prefix of an IPv6 address, all of which one machine can
	// use. All machines at home can be in one too, so it is not lower.
	maxOfOnePrefix = 256
)

// Listener limits the connections in all, and those of each address and IPv6 prefix. One
// more in all waits until another ends. One more of an address or prefix is closed, or
// that client could take every place that others wait for.
type Listener struct {
	net.Listener
	log      *slog.Logger
	refusals logs.Throttle

	mu       sync.Mutex
	open     map[netip.Addr]int
	prefixes map[netip.Prefix]int
}

func NewListener(listener net.Listener, log *slog.Logger) *Listener {
	return &Listener{
		Listener: netutil.LimitListener(listener, maxConnections), log: log,
		open: map[netip.Addr]int{}, prefixes: map[netip.Prefix]int{},
	}
}

func (l *Listener) Accept() (net.Conn, error) {
	for {
		accepted, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		client := addressOf(accepted)
		if l.enter(client) {
			return &connection{Conn: accepted, leave: sync.OnceFunc(func() { l.leave(client) })}, nil
		}
		accepted.Close()
		if l.refusals.Allows(time.Now()) {
			l.log.Warn("a client has too many connections, and gets no more", "client", client.String(), "address", l.Addr().String())
		}
	}
}

func addressOf(connection net.Conn) netip.Addr {
	if address, ok := connection.RemoteAddr().(*net.TCPAddr); ok {
		return address.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}

// prefixOf returns the zero value for an IPv4 address, whose prefix is not limited.
func prefixOf(client netip.Addr) netip.Prefix {
	const prefixBits = 64
	if !client.Is6() {
		return netip.Prefix{}
	}
	return netip.PrefixFrom(client.WithZone(""), prefixBits).Masked()
}

func (l *Listener) enter(client netip.Addr) bool {
	prefix := prefixOf(client)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[client] >= maxOfOneClient || prefix.IsValid() && l.prefixes[prefix] >= maxOfOnePrefix {
		return false
	}
	l.open[client]++
	l.prefixes[prefix]++
	return true
}

func (l *Listener) leave(client netip.Addr) {
	prefix := prefixOf(client)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[client]--; l.open[client] == 0 {
		delete(l.open, client)
	}
	if l.prefixes[prefix]--; l.prefixes[prefix] == 0 {
		delete(l.prefixes, prefix)
	}
}

type connection struct {
	net.Conn
	leave func()
}

func (c *connection) Close() error {
	defer c.leave()
	return c.Conn.Close()
}

// WithWriteTimeout ends a connection whose client stops reading. The limit is on each
// write, so an answer may take as long as it needs while the client goes on reading.
func WithWriteTimeout(listener net.Listener, timeout time.Duration) net.Listener {
	return impatientListener{listener, timeout}
}

type impatientListener struct {
	net.Listener
	timeout time.Duration
}

func (l impatientListener) Accept() (net.Conn, error) {
	accepted, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &impatient{Conn: accepted, timeout: l.timeout}, nil
}

type impatient struct {
	net.Conn
	timeout time.Duration

	mu sync.Mutex
	// until is the deadline that the user of the connection has set, if any.
	until time.Time
}

func (c *impatient) SetDeadline(at time.Time) error {
	return errors.Join(c.SetReadDeadline(at), c.SetWriteDeadline(at))
}

// SetWriteDeadline takes effect at once, because it can be there to end a write.
func (c *impatient) SetWriteDeadline(at time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.until = at
	return c.Conn.SetWriteDeadline(at)
}

func (c *impatient) Write(p []byte) (int, error) {
	c.mu.Lock()
	deadline := time.Now().Add(c.timeout)
	if !c.until.IsZero() && c.until.Before(deadline) {
		deadline = c.until
	}
	c.Conn.SetWriteDeadline(deadline)
	c.mu.Unlock()
	return c.Conn.Write(p)
}
