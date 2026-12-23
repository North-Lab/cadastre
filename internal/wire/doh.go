package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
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
)

// dohClient asks over HTTPS (RFC 8484).
type dohClient struct {
	server Server
	url    string

	mu           sync.Mutex
	transport    *http.Transport
	lastReceived time.Time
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
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: connectTimeout}).DialContext(ctx, "tcp", c.server.Address.String())
		},
		TLSClientConfig:     tlsConfig(c.server.TLSName),
		TLSHandshakeTimeout: connectTimeout,
		ForceAttemptHTTP2:   true,
		IdleConnTimeout:     idleTimeout,
		// Only for servers without HTTP/2, where a connection has one question at a time.
		MaxIdleConnsPerHost: 16,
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
	reply, reused, err := c.post(ctx, transport, query)
	if err != nil && reused && ctx.Err() == nil {
		// The server may close a connection at any time, and the transport does
		// not always notice before it has sent the question.
		c.replace(transport)
		transport = c.currentTransport()
		reply, _, err = c.post(ctx, transport, query)
	}
	if err != nil {
		if ctx.Err() != nil && c.wasSilentSince(sent) {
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
		c.transport = c.newTransport()
		old.CloseIdleConnections()
	}
}

func (c *dohClient) wasSilentSince(sent time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastReceived.Before(sent)
}

type httpReply struct {
	status      int
	contentType string
	// age is for how many seconds an HTTP cache has kept the answer.
	age uint32
	// message has room for its length in front, as the library has it.
	message []byte
}

// post fails only if the server did not reply.
func (c *dohClient) post(ctx context.Context, transport *http.Transport, query *dns.Msg) (httpReply, bool, error) {
	var reused atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) }})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(query.Data[dns.MsgPrefixSize:]))
	if err != nil {
		return httpReply{}, false, err
	}
	request.Header.Set("Content-Type", dnsMessageType)
	request.Header.Set("Accept", dnsMessageType)
	request.Header.Set("User-Agent", "") // Go would name itself.
	// An http.Client would follow redirects.
	response, err := transport.RoundTrip(request)
	if err != nil {
		return httpReply{}, reused.Load(), err
	}
	defer response.Body.Close()
	body := bytes.NewBuffer(make([]byte, dns.MsgPrefixSize, 1024))
	if _, err := body.ReadFrom(io.LimitReader(response.Body, dns.MaxMsgSize+1)); err != nil {
		return httpReply{}, reused.Load(), err
	}
	c.mu.Lock()
	c.lastReceived = time.Now()
	c.mu.Unlock()
	age, _ := strconv.ParseUint(response.Header.Get("Age"), 10, 32)
	return httpReply{response.StatusCode, response.Header.Get("Content-Type"), uint32(age), body.Bytes()}, reused.Load(), nil
}

func (r httpReply) read(query *dns.Msg) (Response, error) {
	if r.status != http.StatusOK {
		return Response{}, fmt.Errorf("it answered with the HTTP status %d", r.status)
	}
	if mediaType, _, _ := mime.ParseMediaType(r.contentType); mediaType != dnsMessageType {
		return Response{}, fmt.Errorf("it answered with the type %q, not %s", r.contentType, dnsMessageType)
	}
	if len(r.message) > dns.MsgPrefixSize+dns.MaxMsgSize {
		return Response{}, errors.New("the answer is larger than a DNS message can be")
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
