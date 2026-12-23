package link

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/logs"
	"github.com/North-Lab/cadastre/internal/nodes"
)

// These are the protocols that share one port. Each side names one as it connects. The
// names of the last two never change, because a node of any version may ask whether it can
// take part.
const (
	// Raft has the format after it that both sides can read, as in cadastre-raft/1.
	Raft     = "cadastre-raft"
	Requests = "cadastre-node/1"
	Join     = "cadastre-join/1"
)

const (
	handshakeTimeout = 10 * time.Second
	// strangerTimeout ends a connection of a node that wants to join, which has
	// only one question.
	strangerTimeout = 30 * time.Second
	// maxStrangers and maxHandshakes bound what those without a certificate can use.
	maxStrangers  = 16
	maxHandshakes = 128
)

var errNoCluster = errors.New("the cluster has no certificate authority yet")

// Link is one node's end of the connections to the others.
type Link struct {
	listener net.Listener
	log      *slog.Logger
	now      func() time.Time
	raft     *queue
	requests *queue

	handshakes, strangers chan struct{}
	refused               logs.Throttle

	mu          sync.Mutex
	roster      *Roster
	certificate *tls.Certificate
	open        map[*Conn]bool
	// needed is the oldest format that reads all that this node has on its disk, and newest
	// is the newest that it reads.
	needed, newest int
}

// New takes over the listener. Until the first Update nobody can connect. The clock is
// for certificates.
func New(listener net.Listener, log *slog.Logger, now func() time.Time) *Link {
	l := &Link{
		listener: listener, log: log, now: now, open: map[*Conn]bool{}, needed: 1, newest: 1,
		raft: newQueue(listener.Addr()), requests: newQueue(listener.Addr()),
		handshakes: make(chan struct{}, maxHandshakes), strangers: make(chan struct{}, maxStrangers),
	}
	go l.accept()
	return l
}

func (l *Link) Address() string { return l.listener.Addr().String() }

// Raft gives the connections for Raft.
func (l *Link) Raft() net.Listener { return l.raft }

// Requests gives the connections of nodes with a request, and those of strangers
// that want to join. Each is a *Conn.
func (l *Link) Requests() net.Listener { return l.requests }

// Update replaces the roster, and closes the Raft connections of nodes that it does
// not have. Those for requests stay, because a node that asks to be removed waits for
// the answer on one, and whoever serves them checks each request with Has.
func (l *Link) Update(roster Roster) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roster, l.certificate = &roster, nil
	for connection := range l.open {
		if connection.protocol == Raft && !roster.Has(*connection.Node) {
			connection.cut()
		}
	}
}

// UseFormats makes this node talk Raft only with those that can read the needed format,
// and whose disk needs none newer than the newest. It closes the connections to others.
func (l *Link) UseFormats(needed, newest int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.needed, l.newest = needed, newest
	for connection := range l.open {
		if connection.protocol == Raft && connection.format < needed {
			connection.cut()
		}
	}
}

// raftProtocols has a name for each format that this node can use now, the newest first.
// Two nodes have one in common if each reads all that the other one has. The newest of
// those is the newest that both read, so a connection says whether it can go on when this
// node gets something newer.
func (l *Link) raftProtocols() (names []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for format := l.newest; format >= l.needed; format-- {
		names = append(names, fmt.Sprintf("%s/%d", Raft, format))
	}
	return names
}

// parseProtocol splits the format from the name of the protocol for Raft.
func parseProtocol(name string) (protocol string, format int) {
	if number, ok := strings.CutPrefix(name, Raft+"/"); ok {
		if format, err := strconv.Atoi(number); err == nil {
			return Raft, format
		}
	}
	return name, 0
}

// Has reports whether a node belongs to the cluster.
func (l *Link) Has(node Identity) bool {
	roster := l.current()
	return roster != nil && roster.Has(node)
}

func (l *Link) current() *Roster {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.roster
}

// own returns this node's certificate, and makes a new one in time.
func (l *Link) own() (*tls.Certificate, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.roster == nil {
		return nil, errNoCluster
	}
	now := l.now()
	if l.certificate == nil || l.certificate.Leaf.NotAfter.Sub(now) < renewBefore {
		issued, err := l.roster.Authority.issue(l.roster.Self, now)
		if err != nil {
			return nil, err
		}
		l.certificate = issued
	}
	return l.certificate, nil
}

func (l *Link) identify(state tls.ConnectionState) (Identity, error) {
	roster := l.current()
	if roster == nil {
		return Identity{}, errNoCluster
	}
	if len(state.PeerCertificates) == 0 {
		return Identity{}, errors.New("there is no certificate")
	}
	return verify(state.PeerCertificates[0], roster.Authority.certificate, l.now())
}

func (l *Link) check(state tls.ConnectionState) error {
	node, err := l.identify(state)
	if err != nil {
		return err
	}
	return l.current().check(node)
}

func (l *Link) serverConfig(hello *tls.ClientHelloInfo) (*tls.Config, error) {
	config := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		GetCertificate:         func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return l.own() },
	}
	if slices.Contains(hello.SupportedProtos, Join) {
		config.NextProtos = []string{Join}
		return config, nil
	}
	config.NextProtos = append(l.raftProtocols(), Requests)
	config.ClientAuth = tls.RequireAnyClientCert
	config.VerifyConnection = func(state tls.ConnectionState) error {
		// A node that was removed may ask, to hear that it was.
		if state.NegotiatedProtocol == Requests {
			_, err := l.identify(state)
			return err
		}
		return l.check(state)
	}
	return config, nil
}

func (l *Link) accept() {
	for {
		connection, err := l.listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			l.log.Warn("another node could not connect", "error", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		select {
		case l.handshakes <- struct{}{}:
			go l.receive(connection)
		default:
			connection.Close()
		}
	}
}

func (l *Link) receive(from net.Conn) {
	connection, err := l.handshake(from)
	<-l.handshakes
	if err != nil {
		from.Close()
		if l.refused.Allows(time.Now()) {
			l.log.Warn("a connection to the cluster's port was refused", "client", from.RemoteAddr().String(), "error", err)
		}
		return
	}
	to := l.requests
	if connection.protocol == Raft {
		to = l.raft
	}
	to.put(connection)
}

func (l *Link) handshake(from net.Conn) (*Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	secured := tls.Server(from, &tls.Config{GetConfigForClient: l.serverConfig, MinVersion: tls.VersionTLS13})
	if err := secured.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	state := secured.ConnectionState()
	switch protocol, _ := parseProtocol(state.NegotiatedProtocol); protocol {
	case Join:
		return l.admitStranger(secured)
	case Raft, Requests:
		node, err := l.identify(state)
		if err != nil {
			return nil, err
		}
		connection, err := l.track(secured, &node)
		if err != nil {
			connection.Close()
		}
		return connection, err
	default:
		return nil, errors.New("the other side named no protocol")
	}
}

func (l *Link) admitStranger(secured *tls.Conn) (*Conn, error) {
	select {
	case l.strangers <- struct{}{}:
	default:
		return nil, errors.New("too many nodes want to join at once")
	}
	secured.SetDeadline(time.Now().Add(strangerTimeout))
	// The HTTP server sets deadlines of its own, which could move that one.
	timer := time.AfterFunc(strangerTimeout, func() { secured.Close() })
	connection, err := l.track(secured, nil)
	// Nothing else has the connection yet.
	connection.release = func() {
		timer.Stop()
		<-l.strangers
	}
	return connection, err
}

// Dial connects to another node. It fails unless that one belongs to the cluster.
func (l *Link) Dial(ctx context.Context, protocol, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	names := []string{protocol}
	if protocol == Raft {
		names = l.raftProtocols()
	}
	dialer := tls.Dialer{Config: &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: names,
		// VerifyConnection checks the certificate, which has no name to check.
		InsecureSkipVerify:   true,
		VerifyConnection:     l.check,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return l.own() },
	}}
	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	secured, _ := connection.(*tls.Conn)
	node, err := l.identify(secured.ConnectionState())
	if err != nil {
		secured.Close()
		return nil, err
	}
	tracked, err := l.track(secured, &node)
	if err != nil {
		tracked.Close()
		return nil, err
	}
	return tracked, nil
}

// DialToJoin connects to a node of the cluster whose authority has the fingerprint.
func DialToJoin(ctx context.Context, address, fingerprint string) (net.Conn, error) {
	dialer := tls.Dialer{Config: &tls.Config{
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{Join},
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			for _, authority := range state.PeerCertificates[1:] {
				if nodes.Fingerprint(authority.Raw) == fingerprint {
					_, err := verify(state.PeerCertificates[0], authority, time.Now())
					return err
				}
			}
			return errors.New("the node there is not of the cluster that the join token is for")
		},
	}}
	return dialer.DialContext(ctx, "tcp", address)
}

// Conn is a connection whose other end is known. It hides that it uses TLS, or
// Go's HTTP server would refuse its protocol.
type Conn struct {
	net.Conn
	// Node is nil for a stranger that wants to join.
	Node     *Identity
	secured  *tls.Conn
	protocol string
	// format is the newest that both sides read, for Raft only.
	format  int
	link    *Link
	release func()
	closed  sync.Once
}

// cut ends the connection without the farewell of TLS, which can block.
func (c *Conn) cut() { c.secured.NetConn().Close() }

// track returns a connection also with an error, for the caller to close.
func (l *Link) track(secured *tls.Conn, node *Identity) (*Conn, error) {
	protocol, format := parseProtocol(secured.ConnectionState().NegotiatedProtocol)
	connection := &Conn{Conn: secured, secured: secured, Node: node, protocol: protocol, format: format, link: l}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.open[connection] = true
	// Both can have changed since the handshake.
	if protocol == Raft && format < l.needed {
		return connection, fmt.Errorf("the node %q reads only formats up to %d, and this one needs %d", node.ID, format, l.needed)
	}
	if node != nil && protocol != Requests {
		return connection, l.roster.check(*node)
	}
	return connection, nil
}

func (c *Conn) Close() error {
	c.closed.Do(func() {
		c.link.mu.Lock()
		delete(c.link.open, c)
		c.link.mu.Unlock()
		if c.release != nil {
			c.release()
		}
	})
	return c.Conn.Close()
}

func (l *Link) Close() error {
	err := l.listener.Close()
	l.raft.Close()
	l.requests.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	for connection := range l.open {
		connection.cut()
	}
	return err
}

// queue is a listener for the connections of one kind.
type queue struct {
	address net.Addr
	waiting chan *Conn
	closed  chan struct{}
	once    sync.Once
}

func newQueue(address net.Addr) *queue {
	return &queue{address: address, waiting: make(chan *Conn), closed: make(chan struct{})}
}

func (q *queue) put(connection *Conn) {
	select {
	case q.waiting <- connection:
	case <-q.closed:
		connection.Close()
	}
}

func (q *queue) Accept() (net.Conn, error) {
	select {
	case connection := <-q.waiting:
		return connection, nil
	case <-q.closed:
		return nil, fmt.Errorf("the link: %w", net.ErrClosed)
	}
}

func (q *queue) Close() error {
	q.once.Do(func() { close(q.closed) })
	return nil
}

func (q *queue) Addr() net.Addr { return q.address }
