package harness

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	dnsMessageType = "application/dns-message"
	// DoHPath is the only path at which a fake DoH upstream answers.
	DoHPath         = "/dns-query"
	DoHWithoutHTTP2 = "doh over HTTP/1.1"
)

// SecureUpstream is a fake upstream that is asked over TLS.
type SecureUpstream struct {
	Address string
	// Age is how many seconds a DoH upstream says its answers were in an HTTP cache.
	Age atomic.Int32
	// ContentType is what a DoH upstream says its answers are, if it is not a DNS message.
	ContentType atomic.Pointer[string]
	// HandshakeDelay is how many nanoseconds pass before the TLS handshake of a new connection.
	HandshakeDelay atomic.Int64

	certificate string
	listener    *trackingListener
}

// StartSecureUpstream starts a DNS server for dot, doh or DoHWithoutHTTP2 on a local
// address, with a certificate for tlsName. It answers each query with what
// answer returns, or not at all if that is nil.
func StartSecureUpstream(t *testing.T, protocol, tlsName string, answer func(UpstreamQuery) *dnsmessage.Message) *SecureUpstream {
	t.Helper()
	pair := newCertificate(t, tlsName, tlsName)
	certificate, err := tls.X509KeyPair([]byte(pair.certificate), []byte(pair.key))
	if err != nil {
		t.Fatal(err)
	}
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &SecureUpstream{Address: inner.Addr().String(), certificate: pair.certificate, listener: &trackingListener{Listener: inner}}
	u.listener.delay = &u.HandshakeDelay
	t.Cleanup(func() { inner.Close(); u.CloseConnections() })
	config := &tls.Config{Certificates: []tls.Certificate{certificate}}
	respond := responder(t, answer)
	switch protocol {
	case "dot":
		go serveDoT(tls.NewListener(u.listener, config), respond)
	case "doh", DoHWithoutHTTP2:
		server := &http.Server{
			Handler:   u.dohHandler(t, respond),
			TLSConfig: config,
			ConnContext: func(ctx context.Context, c net.Conn) context.Context {
				return context.WithValue(ctx, connectionKey{}, numberOf(c))
			},
			ErrorLog: log.New(io.Discard, "", 0),
		}
		if protocol == DoHWithoutHTTP2 {
			server.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
		}
		go server.ServeTLS(u.listener, "", "")
	default:
		t.Fatalf("no fake upstream speaks %q", protocol)
	}
	return u
}

// Connections is how many connections were opened so far.
func (u *SecureUpstream) Connections() int {
	u.listener.mu.Lock()
	defer u.listener.mu.Unlock()
	return u.listener.accepted
}

// CloseConnections closes every open connection without a word.
func (u *SecureUpstream) CloseConnections() {
	u.listener.mu.Lock()
	defer u.listener.mu.Unlock()
	for _, c := range u.listener.open {
		c.Close()
	}
	u.listener.open = nil
}

type trackingListener struct {
	net.Listener
	mu       sync.Mutex
	accepted int
	open     []net.Conn
	delay    *atomic.Int64
}

type numberedConn struct {
	net.Conn
	number     int
	readableAt time.Time
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accepted++
	l.open = append(l.open, c)
	return &numberedConn{c, l.accepted, time.Now().Add(time.Duration(l.delay.Load()))}, nil
}

func (c *numberedConn) Read(p []byte) (int, error) {
	time.Sleep(time.Until(c.readableAt))
	return c.Conn.Read(p)
}

func numberOf(c net.Conn) int { return c.(*tls.Conn).NetConn().(*numberedConn).number }

func serveDoT(listener net.Listener, respond func(network string, connection int, packet []byte) []byte) {
	for {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer connection.Close()
			for {
				var length [2]byte
				if _, err := io.ReadFull(connection, length[:]); err != nil {
					return
				}
				query := make([]byte, binary.BigEndian.Uint16(length[:]))
				if _, err := io.ReadFull(connection, query); err != nil {
					return
				}
				go func() {
					if response := respond("dot", numberOf(connection), query); response != nil {
						connection.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(response))), response...))
					}
				}()
			}
		}()
	}
}

type connectionKey struct{}

func (u *SecureUpstream) dohHandler(t *testing.T, respond func(network string, connection int, packet []byte) []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != DoHPath {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != dnsMessageType {
			t.Errorf("the DoH upstream was sent %s %s with %v", r.Proto, r.Method, r.Header)
		}
		query, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		response := respond("doh", r.Context().Value(connectionKey{}).(int), query)
		if response == nil {
			<-r.Context().Done()
			return
		}
		contentType := dnsMessageType
		if other := u.ContentType.Load(); other != nil {
			contentType = *other
		}
		w.Header().Set("Content-Type", contentType)
		if age := u.Age.Load(); age > 0 {
			w.Header().Set("Age", strconv.Itoa(int(age)))
		}
		w.Write(response)
	})
}
