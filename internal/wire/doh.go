package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"codeberg.org/miekg/dns"
)

const (
	dnsMessageType = "application/dns-message"
	httpsPort      = 443
	// Without a limit, each question of a burst connects by itself, because Go does
	// not know yet that the server has HTTP/2, where they share a connection.
	maxConnections = 4
	// With HTTP/1.1, a connection has one question at a time.
	maxConnectionsWithoutHTTP2 = 64
)

// dohClient asks over HTTPS (RFC 8484).
type dohClient struct {
	server Server
	url    string

	mu           sync.Mutex
	transport    *http.Transport
	lastReceived time.Time
	withoutHTTP2 bool
}

func newDoHClient(s Server) *dohClient {
	host := s.TLSName
	if s.Address.Port() != httpsPort {
		host = net.JoinHostPort(host, strconv.Itoa(int(s.Address.Port())))
	}
	c := &dohClient{server: s, url: (&url.URL{Scheme: "https", Host: host, Path: s.Path}).String()}
	c.transport = c.newTransport()
	return c
}

// newTransport connects to the server's address, whatever the URL says, and
// uses no proxy.
func (c *dohClient) newTransport() *http.Transport {
	limit := maxConnections
	if c.withoutHTTP2 {
		limit = maxConnectionsWithoutHTTP2
	}
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: connectTimeout}).DialContext(ctx, "tcp", c.server.Address.String())
		},
		TLSClientConfig:     tlsConfig(c.server.TLSName),
		TLSHandshakeTimeout: connectTimeout,
		ForceAttemptHTTP2:   true,
		IdleConnTimeout:     idleTimeout,
		MaxConnsPerHost:     limit,
		MaxIdleConnsPerHost: limit,
		DisableCompression:  true,
	}
}

func (c *dohClient) Exchange(ctx context.Context, q Query) (Response, error) {
	query, err := newQuery(q)
	if err != nil {
		return Response{}, err
	}
	// RFC 8484, section 4.1, asks for the ID 0.
	query.ID = 0
	binary.BigEndian.PutUint16(query.Data[dns.MsgPrefixSize:], 0)

	sent := time.Now()
	transport := c.currentTransport()
	reply, connection, err := c.post(ctx, transport, query)
	if err != nil && connection == reusedConnection && ctx.Err() == nil {
		// The server may close a connection at any time, and the transport does
		// not always notice before it has sent the question.
		c.replace(transport)
		transport = c.currentTransport()
		reply, connection, err = c.post(ctx, transport, query)
	}
	if err != nil {
		if ctx.Err() != nil && connection != noConnection && c.wasSilentSince(sent) {
			c.replace(transport)
		}
		return Response{}, err
	}
	return reply.read(query)
}

func (c *dohClient) currentTransport() *http.Transport {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.transport
}

// replace makes later questions open a new connection. Those that still wait
// for an answer over the old one are not disturbed.
func (c *dohClient) replace(old *http.Transport) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transport == old {
		c.renewTransport()
	}
}

// renewTransport needs the lock.
func (c *dohClient) renewTransport() {
	old := c.transport
	c.transport = c.newTransport()
	old.CloseIdleConnections()
}

// noteReply remembers that the server replied, and allows more connections once
// it turns out to have no HTTP/2.
func (c *dohClient) noteReply(protoMajor int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastReceived = time.Now()
	if protoMajor < 2 && !c.withoutHTTP2 {
		c.withoutHTTP2 = true
		c.renewTransport()
	}
}

func (c *dohClient) wasSilentSince(sent time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastReceived.Before(sent)
}

// connectionUse is which connection a question went over. It has none while the
// transport still connects, which goes on for later questions.
type connectionUse int32

const (
	noConnection connectionUse = iota
	newConnection
	reusedConnection
)

type httpReply struct {
	status      int
	contentType string
	// age is for how many seconds an HTTP cache has kept the answer.
	age uint32
	// message has room for its length in front, as the library has it.
	message []byte
}

// post fails only if the server did not reply.
func (c *dohClient) post(ctx context.Context, transport *http.Transport, query *dns.Msg) (httpReply, connectionUse, error) {
	var used atomic.Int32
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if info.Reused {
			used.Store(int32(reusedConnection))
		} else {
			used.Store(int32(newConnection))
		}
	}})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(query.Data[dns.MsgPrefixSize:]))
	if err != nil {
		return httpReply{}, noConnection, err
	}
	request.Header.Set("Content-Type", dnsMessageType)
	request.Header.Set("Accept", dnsMessageType)
	request.Header.Set("User-Agent", "") // Go would name itself.
	// An http.Client would follow redirects.
	response, err := transport.RoundTrip(request)
	if err != nil {
		return httpReply{}, connectionUse(used.Load()), err
	}
	defer response.Body.Close()
	body := bytes.NewBuffer(make([]byte, dns.MsgPrefixSize, 1024))
	if _, err := body.ReadFrom(io.LimitReader(response.Body, dns.MaxMsgSize+1)); err != nil {
		return httpReply{}, connectionUse(used.Load()), err
	}
	c.noteReply(response.ProtoMajor)
	age, _ := strconv.ParseUint(response.Header.Get("Age"), 10, 32)
	return httpReply{response.StatusCode, response.Header.Get("Content-Type"), uint32(age), body.Bytes()}, connectionUse(used.Load()), nil
}

func (r httpReply) read(query *dns.Msg) (Response, error) {
	if r.status != http.StatusOK {
		return Response{}, fmt.Errorf("it answered with the HTTP status %d", r.status)
	}
	if mediaType, _, _ := mime.ParseMediaType(r.contentType); mediaType != dnsMessageType {
		return Response{}, fmt.Errorf("it answered with the type %q, not %s", r.contentType, dnsMessageType)
	}
	if len(r.message) > dns.MsgPrefixSize+dns.MaxMsgSize {
		return Response{}, fmt.Errorf("%w: it is larger than a DNS message can be", ErrUnusable)
	}
	answer, err := decodeAnswer(r.message, query)
	if err != nil {
		return Response{}, err
	}
	if answer.Truncated {
		return Response{}, errTruncated
	}
	response := received(answer)
	for _, section := range [][]Record{response.Answer, response.Authority, response.Additional} {
		for i := range section {
			// RFC 8484, section 5.1.
			section[i].TTL -= min(section[i].TTL, r.age)
		}
	}
	return response, nil
}
