// Package bounded keeps clients from using up a node's connections.
package bounded

import (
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
)

// Listener limits the connections in all and those of each address. One more in all
// waits until another ends. One more of an address is closed, or that client could take
// every place that others wait for.
type Listener struct {
	net.Listener
	log      *slog.Logger
	refusals logs.Throttle

	mu   sync.Mutex
	open map[netip.Addr]int
}

func NewListener(listener net.Listener, log *slog.Logger) *Listener {
	return &Listener{Listener: netutil.LimitListener(listener, maxConnections), log: log, open: map[netip.Addr]int{}}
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
			l.log.Warn("a client has too many connections, and gets no more", "client", client.String(), "address", l.Addr().String(), "limit", maxOfOneClient)
		}
	}
}

func addressOf(connection net.Conn) netip.Addr {
	if address, ok := connection.RemoteAddr().(*net.TCPAddr); ok {
		return address.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}

func (l *Listener) enter(client netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[client] >= maxOfOneClient {
		return false
	}
	l.open[client]++
	return true
}

func (l *Listener) leave(client netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[client]--; l.open[client] == 0 {
		delete(l.open, client)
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
	return impatient{accepted, l.timeout}, nil
}

type impatient struct {
	net.Conn
	timeout time.Duration
}

func (c impatient) Write(p []byte) (int, error) {
	c.SetWriteDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(p)
}
