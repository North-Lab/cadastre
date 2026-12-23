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
	// maxOfOneNetwork is for the /64 network of an IPv6 address, all of which one machine
	// can use. All machines of a network at home are in one too, so it is not lower.
	maxOfOneNetwork = 256
)

// Listener limits the connections in all, and those of each address and IPv6 network. One
// more in all waits until another ends. One more of an address or network is closed, or
// that client could take every place that others wait for.
type Listener struct {
	net.Listener
	log      *slog.Logger
	refusals logs.Throttle

	mu       sync.Mutex
	open     map[netip.Addr]int
	networks map[netip.Prefix]int
}

func NewListener(listener net.Listener, log *slog.Logger) *Listener {
	return &Listener{
		Listener: netutil.LimitListener(listener, maxConnections), log: log,
		open: map[netip.Addr]int{}, networks: map[netip.Prefix]int{},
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

// networkOf returns the zero value for an IPv4 address, whose network is not limited.
func networkOf(client netip.Addr) netip.Prefix {
	const networkBits = 64
	if !client.Is6() {
		return netip.Prefix{}
	}
	return netip.PrefixFrom(client.WithZone(""), networkBits).Masked()
}

func (l *Listener) enter(client netip.Addr) bool {
	network := networkOf(client)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[client] >= maxOfOneClient || network.IsValid() && l.networks[network] >= maxOfOneNetwork {
		return false
	}
	l.open[client]++
	l.networks[network]++
	return true
}

func (l *Listener) leave(client netip.Addr) {
	network := networkOf(client)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[client]--; l.open[client] == 0 {
		delete(l.open, client)
	}
	if l.networks[network]--; l.networks[network] == 0 {
		delete(l.networks, network)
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
