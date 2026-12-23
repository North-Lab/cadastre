package wire

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"runtime/debug"
	"time"

	"codeberg.org/miekg/dns"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/net/netutil"
)

const (
	// The largest UDP query we take, which we also tell clients. It avoids
	// fragments on any network (RFC 9715).
	udpQuerySize = 1232
	// What fits in one IPv4 packet with its headers.
	maxUDPPayload     = 65507
	maxTCPConnections = 512
	tcpReadTimeout    = 5 * time.Second
	tcpIdleTimeout    = 10 * time.Second
	portAttempts      = 20
)

type Code uint16

const (
	Success       = Code(dns.RcodeSuccess)
	ServerFailure = Code(dns.RcodeServerFailure)
	NameError     = Code(dns.RcodeNameError)
	Refused       = Code(dns.RcodeRefused)
	NameTooLong   = Code(dns.RcodeYXDomain)
)

// Query is one question of class IN.
type Query struct {
	Name Name
	Type Type
}

type Response struct {
	Code          Code
	Authoritative bool
	Answer        []Record
	Authority     []Record
	Additional    []Record
}

type Handler func(Query) Response

// Listener holds one address for DNS over UDP and TCP.
type Listener struct {
	tcp net.Listener
	udp *net.UDPConn
}

// Listen takes the address without answering yet. Port 0 picks a port that is
// free for both UDP and TCP.
func Listen(address netip.AddrPort) (*Listener, error) {
	for attempt := 1; ; attempt++ {
		l, err := listen(address)
		if err == nil || address.Port() != 0 || attempt == portAttempts {
			return l, err
		}
	}
}

func listen(address netip.AddrPort) (*Listener, error) {
	tcp, err := net.Listen("tcp", address.String())
	if err != nil {
		return nil, err
	}
	port := tcp.Addr().(*net.TCPAddr).AddrPort().Port()
	udp, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(address.Addr(), port)))
	if err != nil {
		tcp.Close()
		return nil, err
	}
	// On a wildcard address, a reply must leave from the address that was asked.
	err4 := ipv4.NewPacketConn(udp).SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface, true)
	err6 := ipv6.NewPacketConn(udp).SetControlMessage(ipv6.FlagDst|ipv6.FlagInterface, true)
	if err4 != nil && err6 != nil {
		tcp.Close()
		udp.Close()
		return nil, err4
	}
	return &Listener{tcp, udp}, nil
}

func (l *Listener) Addr() string { return l.tcp.Addr().String() }

// Close releases an address that is not being served.
func (l *Listener) Close() { l.tcp.Close(); l.udp.Close() }

// Serve answers queries until the context ends, and then releases the address.
func (l *Listener) Serve(ctx context.Context, handler Handler, log *slog.Logger) error {
	defer l.Close()
	s := &server{handler, log}
	udp, tcp := s.newServer(), s.newServer()
	udp.PacketConn = l.udp
	tcp.Listener = netutil.LimitListener(l.tcp, maxTCPConnections)

	stopped := make(chan error, 2)
	for network, server := range map[string]*dns.Server{"UDP": udp, "TCP": tcp} {
		defer server.Shutdown(context.Background())
		if err := start(ctx, network, server, stopped); err != nil {
			return err
		}
	}
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		return nil
	}
}

// start returns once the server has started, has stopped, or the context has
// ended. The server reports to stopped when it stops after that.
func start(ctx context.Context, network string, server *dns.Server, stopped chan error) error {
	started := make(chan struct{})
	server.NotifyStartedFunc = func(context.Context) { close(started) }
	go func() { stopped <- errors.Join(fmt.Errorf("DNS over %s stopped", network), server.ListenAndServe()) }()
	select {
	case <-started:
		return nil
	case err := <-stopped:
		return err
	case <-ctx.Done():
		return nil
	}
}

type server struct {
	handler Handler
	log     *slog.Logger
}

func (s *server) newServer() *dns.Server {
	server := dns.NewServer()
	server.UDPSize = udpQuerySize
	server.ReadTimeout = tcpReadTimeout
	server.IdleTimeout = tcpIdleTimeout
	server.MsgAcceptFunc = accept
	server.Handler = s
	return server
}

// accept sees each message when the library has decoded no more than its
// question, and before anything has used that.
func accept(m *dns.Msg) dns.MsgAcceptAction {
	if m.Response {
		return dns.MsgIgnore
	}
	if checkNames(m.Data[dns.MsgPrefixSize:]) != nil {
		m.Question = nil
		return dns.MsgReject
	}
	if m.Opcode != dns.OpcodeQuery {
		return dns.MsgRejectNotImplemented
	}
	if len(m.Question) != 1 {
		m.Question = nil
		return dns.MsgReject
	}
	return dns.MsgAccept
}

func (s *server) ServeDNS(_ context.Context, w dns.ResponseWriter, m *dns.Msg) {
	defer func() {
		if problem := recover(); problem != nil {
			s.log.Error("a DNS query failed", "error", problem, "stack", string(debug.Stack()))
		}
	}()
	if err := m.Unpack(); err != nil {
		m.UDPSize = 0
		m.Security = false
		s.reply(w, m, Response{Code: dns.RcodeFormatError}, dns.MinMsgSize)
		return
	}
	limit := dns.MaxMsgSize
	if _, ok := w.Conn().(*net.UDPConn); ok {
		limit = min(max(dns.MinMsgSize, int(m.UDPSize)), maxUDPPayload)
	}
	if m.UDPSize > 0 {
		m.UDPSize = udpQuerySize
	}
	s.reply(w, m, s.answer(m), limit)
}

func (s *server) answer(m *dns.Msg) Response {
	question := m.Question[0]
	switch {
	case m.Version > 0:
		return Response{Code: dns.RcodeBadVers}
	case question.Header().Class != dns.ClassINET:
		return Response{Code: Refused}
	}
	return s.handler(Query{Name(question.Header().Name), questionType(question)})
}

func questionType(question dns.RR) Type {
	if unknown, ok := question.(*dns.RFC3597); ok {
		return Type(unknown.RRType)
	}
	return Type(dns.RRToType(question))
}

// reply turns the query into its response, because the library reuses its
// buffer. A UDPSize of 0 means that the client did not use EDNS.
func (s *server) reply(w dns.ResponseWriter, m *dns.Msg, response Response, limit int) {
	m.Response = true
	m.Truncated = false
	m.RecursionAvailable = false
	m.AuthenticatedData = false
	m.Zero = false
	m.CompactAnswers, m.Delegation, m.Flags, m.Version = false, false, 0, 0
	m.Pseudo = nil
	fill(m, response)
	err := m.Pack()
	if err != nil {
		s.logUnpackable(m, err)
		fill(m, Response{Code: ServerFailure})
		err = m.Pack()
	} else if len(m.Data)-dns.MsgPrefixSize > limit {
		// Leaving out part of a record set would look like a complete answer.
		fill(m, Response{Code: response.Code, Authoritative: response.Authoritative})
		m.Truncated = true
		err = m.Pack()
	}
	if err != nil {
		s.logUnpackable(m, err)
		return
	}
	m.WriteTo(w)
}

func (s *server) logUnpackable(m *dns.Msg, err error) {
	attributes := []any{"error", err}
	if len(m.Question) > 0 {
		question := m.Question[0]
		attributes = append(attributes, "name", question.Header().Name, "type", questionType(question).String())
	}
	s.log.Error("a DNS response could not be packed", attributes...)
}

func fill(m *dns.Msg, response Response) {
	m.Rcode = uint16(response.Code)
	m.Authoritative = response.Authoritative
	m.Answer = toRRs(response.Answer)
	m.Ns = toRRs(response.Authority)
	m.Extra = toRRs(response.Additional)
}

func toRRs(records []Record) []dns.RR {
	rrs := make([]dns.RR, len(records))
	for i, r := range records {
		rrs[i] = r.Data.record(r.Name, r.TTL)
	}
	return rrs
}
