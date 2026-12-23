package wire

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"codeberg.org/miekg/dns"
)

const (
	// connectTimeout may be longer than a question waits, because the
	// connection then serves the next one.
	connectTimeout = 5 * time.Second
	// idleTimeout keeps the node from using a connection that a firewall on the
	// way has forgotten.
	idleTimeout  = 30 * time.Second
	writeTimeout = time.Second
)

var (
	errConnectionLost = errors.New("the connection was lost")
	errTruncated      = fmt.Errorf("%w: it is truncated, though its size has no limit here", ErrUnusable)
)

func tlsConfig(serverName string) *tls.Config {
	return &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
}

// dotClient sends every question over one connection without waiting for the
// answers to earlier ones (RFC 7858, section 3.3).
type dotClient struct {
	server Server

	mu      sync.Mutex
	current *stream
}

func (c *dotClient) Exchange(ctx context.Context, q Query) (Response, error) {
	query, err := newQuery(q)
	if err != nil {
		return Response{}, err
	}
	s, reused := c.stream()
	answer, err := s.exchange(ctx, query)
	if reused && errors.Is(err, errConnectionLost) && ctx.Err() == nil {
		// The server may close a connection at any time, and then has not
		// answered what it was just sent (RFC 7766, section 6.2.4).
		s, _ = c.stream()
		answer, err = s.exchange(ctx, query)
	}
	if err != nil {
		return Response{}, err
	}
	if answer.Truncated {
		return Response{}, errTruncated
	}
	return received(answer), nil
}

// stream returns the open connection, or else a new one.
func (c *dotClient) stream() (s *stream, reused bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current != nil && !c.current.isLost() {
		return c.current, true
	}
	c.current = &stream{connected: make(chan struct{}), lost: make(chan struct{}), waiting: map[uint16]chan []byte{}}
	go c.current.run(c.server)
	return c.current, false
}

// stream is one connection, from before it is open until it is lost.
type stream struct {
	connected chan struct{}
	// connection is set before connected is closed.
	connection net.Conn

	lost chan struct{}
	// reason is set before lost is closed.
	reason error

	mu      sync.Mutex
	waiting map[uint16]chan []byte
	// lastReceived is when the last answer came, to any question.
	lastReceived time.Time
}

func (s *stream) isLost() bool {
	select {
	case <-s.lost:
		return true
	default:
		return false
	}
}

func (s *stream) lose(reason error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isLost() {
		return
	}
	s.reason = reason
	close(s.lost)
	if s.connection != nil {
		// Closing TLS says goodbye first, which can block.
		go s.connection.Close()
	}
}

func (s *stream) run(server Server) {
	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()
	dialer := &tls.Dialer{Config: tlsConfig(server.TLSName)}
	connection, err := dialer.DialContext(ctx, "tcp", server.Address.String())
	if err != nil {
		s.lose(err)
		return
	}
	s.mu.Lock()
	s.connection = connection
	s.mu.Unlock()
	connection.SetReadDeadline(time.Now().Add(idleTimeout))
	close(s.connected)
	for {
		message, err := readFrame(connection)
		if err != nil {
			s.lose(fmt.Errorf("%w: %w", errConnectionLost, err))
			return
		}
		s.deliver(message)
	}
}

// readFrame returns a message with its length in front, as the library has it.
func readFrame(from io.Reader) ([]byte, error) {
	message := make([]byte, dns.MsgPrefixSize)
	if _, err := io.ReadFull(from, message); err != nil {
		return nil, err
	}
	message = append(message, make([]byte, binary.BigEndian.Uint16(message))...)
	_, err := io.ReadFull(from, message[dns.MsgPrefixSize:])
	return message, err
}

func (s *stream) deliver(message []byte) {
	if len(message) < dns.MsgPrefixSize+2 {
		return
	}
	id := binary.BigEndian.Uint16(message[dns.MsgPrefixSize:])
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastReceived = time.Now()
	if answer, ok := s.waiting[id]; ok {
		delete(s.waiting, id)
		answer <- message
	}
}

func (s *stream) exchange(ctx context.Context, query *dns.Msg) (*dns.Msg, error) {
	select {
	case <-s.connected:
	case <-s.lost:
		return nil, s.reason
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	answer := make(chan []byte, 1)
	id := s.register(answer)
	defer s.unregister(id)
	query.ID = id
	binary.BigEndian.PutUint16(query.Data, uint16(len(query.Data)-dns.MsgPrefixSize))
	binary.BigEndian.PutUint16(query.Data[dns.MsgPrefixSize:], id)

	sent := time.Now()
	s.connection.SetReadDeadline(sent.Add(idleTimeout))
	s.connection.SetWriteDeadline(sent.Add(writeTimeout))
	if _, err := s.connection.Write(query.Data); err != nil {
		s.lose(fmt.Errorf("%w: %w", errConnectionLost, err))
		return nil, s.reason
	}
	select {
	case message := <-answer:
		return decodeAnswer(message, query)
	case <-s.lost:
		return nil, s.reason
	case <-ctx.Done():
		if s.wasSilentSince(sent) {
			s.lose(fmt.Errorf("%w: it was silent", errConnectionLost))
		}
		return nil, ctx.Err()
	}
}

// register finds an ID that no other question on this connection has.
func (s *stream) register(answer chan []byte) uint16 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		id := dns.ID()
		if _, taken := s.waiting[id]; !taken {
			s.waiting[id] = answer
			return id
		}
	}
}

func (s *stream) unregister(id uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.waiting, id)
}

func (s *stream) wasSilentSince(sent time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastReceived.Before(sent)
}
