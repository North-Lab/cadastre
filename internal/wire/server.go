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

	"github.com/North-Lab/cadastre/internal/bounded"
	"github.com/North-Lab/cadastre/internal/logs"
)

const (
	// The largest UDP query we take, which we also tell clients. It avoids
	// fragments on any network (RFC 9715).
	udpQuerySize = 1232
	// What fits in one IPv4 packet with its headers.
	maxUDPPayload = 65507
	// Queries wait here while the node is busy for a moment. The system can allow less.
	udpReceiveBuffer = 1 << 20
	tcpReadTimeout   = 5 * time.Second
	tcpIdleTimeout   = 10 * time.Second
	portAttempts     = 20
)

type Code uint16

const (
	Success          = Code(dns.RcodeSuccess)
	FormatError      = Code(dns.RcodeFormatError)
	ServerFailure    = Code(dns.RcodeServerFailure)
	NameError        = Code(dns.RcodeNameError)
	NotImplemented   = Code(dns.RcodeNotImplemented)
	Refused          = Code(dns.RcodeRefused)
	NameTooLong      = Code(dns.RcodeYXDomain)
	NameInUse        = Code(dns.RcodeYXDomain)
	SetInUse         = Code(dns.RcodeYXRrset)
	SetNotInUse      = Code(dns.RcodeNXRrset)
	NotAuthoritative = Code(dns.RcodeNotAuth)
	NotZone          = Code(dns.RcodeNotZone)

	// These are about the signature of an update.
	BadSignature  = Code(dns.RcodeBadSig)
	BadKey        = Code(dns.RcodeBadKey)
	BadTime       = Code(dns.RcodeBadTime)
	BadTruncation = Code(dns.RcodeBadTrunc)
)

// Query is one question of class IN, and how it was asked.
type Query struct {
	Name Name
	Type Type
	// Client is who asked.
	Client           netip.Addr
	RecursionDesired bool
	// DNSSEC is the DO flag: the client takes DNSSEC records.
	DNSSEC bool
	// CheckingDisabled is the CD flag: the client validates by itself.
	CheckingDisabled bool
}

type Response struct {
	Code Code
	// Reason is not part of the message.
	Reason             Reason
	Authoritative      bool
	RecursionAvailable bool
	// AuthenticatedData is the AD flag. Only clients that know DNSSEC get it.
	AuthenticatedData bool
	// Blocked is whether an extended error says that the server withholds the answer
	// (RFC 8914, sections 4.16 to 4.18). Only received responses have it.
	Blocked    bool
	Answer     []Record
	Authority  []Record
	Additional []Record
}

type Handler func(Query) Response

// Handlers say what to do with each kind of message.
type Handlers struct {
	Query Handler
	// Updates is nil for a server that takes none.
	Updates Updater
	// Transfers is nil for a server that gives none.
	Transfers Transferrer
	// Answered is told about each query once its answer was sent or could not be
	// made, but not about updates and zone transfers. It can be nil, and must not
	// wait for anything.
	Answered func(Answered)
}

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
	if err := growReceiveBuffer(udp); err != nil {
		tcp.Close()
		udp.Close()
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

// AddrPort is the same as Addr. A wildcard address for both IPv4 and IPv6 is [::].
func (l *Listener) AddrPort() netip.AddrPort { return l.tcp.Addr().(*net.TCPAddr).AddrPort() }

// Close releases an address that is not being served.
func (l *Listener) Close() { l.tcp.Close(); l.udp.Close() }

// Serve answers messages until the context ends, and then releases the address.
func (l *Listener) Serve(ctx context.Context, handlers Handlers, log *slog.Logger) error {
	defer l.Close()
	s := newServer(handlers, log)
	udp, tcp := s.overUDP(l.udp), s.overTCP(l.tcp)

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
	handler   Handler
	updates   Updater
	transfers Transferrer
	answered  func(Answered)
	log       *slog.Logger
	// sending has a place for each zone transfer that is under way.
	sending chan struct{}
	// A client with a key can cause these at will.
	tooMany, brokeOff logs.Throttle
}

func newServer(handlers Handlers, log *slog.Logger) *server {
	return &server{
		handler: handlers.Query, updates: handlers.Updates, transfers: handlers.Transfers, answered: handlers.Answered, log: log,
		sending: make(chan struct{}, maxTransfers),
	}
}

func (s *server) overUDP(connection *net.UDPConn) *dns.Server {
	server := s.forLibrary()
	server.PacketConn = connection
	return server
}

func (s *server) overTCP(listener net.Listener) *dns.Server {
	server := s.forLibrary()
	// halfCloseConn limits how many queries are in progress instead.
	server.MaxTCPQueries = -1
	server.Listener = halfCloseListener{bounded.NewListener(listener, s.log)}
	return server
}

func (s *server) forLibrary() *dns.Server {
	server := dns.NewServer()
	server.UDPSize = udpQuerySize
	server.ReadTimeout = tcpReadTimeout
	server.IdleTimeout = tcpIdleTimeout
	server.MsgAcceptFunc = s.accept
	server.Handler = s
	return server
}

// accept sees each message when the library has decoded no more than its
// question, and before anything has used that.
func (s *server) accept(m *dns.Msg) dns.MsgAcceptAction {
	action := s.judge(m)
	if action == dns.MsgReject || action == dns.MsgRejectNotImplemented {
		m.UDPSize = ednsSize(m)
	}
	return action
}

func (s *server) judge(m *dns.Msg) dns.MsgAcceptAction {
	if m.Response {
		return dns.MsgIgnore
	}
	if checkNames(m.Data[dns.MsgPrefixSize:]) != nil {
		return s.reject(m)
	}
	// The library makes room for one question only, and sends nothing if there are more.
	if len(m.Question) > 1 {
		m.Question = nil
	}
	if m.Opcode != dns.OpcodeQuery && (m.Opcode != dns.OpcodeUpdate || s.updates == nil) {
		return dns.MsgRejectNotImplemented
	}
	if len(m.Question) != 1 {
		return s.reject(m)
	}
	return dns.MsgAccept
}

// reject makes the library answer FORMERR. The library does not say who asked,
// and the question cannot be trusted.
func (s *server) reject(m *dns.Msg) dns.MsgAcceptAction {
	m.Question = nil
	if s.answered != nil && m.Opcode == dns.OpcodeQuery {
		s.answered(Answered{Code: FormatError, Reason: Malformed, Received: time.Now()})
	}
	return dns.MsgReject
}

func (s *server) ServeDNS(ctx context.Context, w dns.ResponseWriter, m *dns.Msg) {
	defer func() {
		if problem := recover(); problem != nil {
			s.log.Error("a DNS message failed", "error", problem, "stack", string(debug.Stack()))
		}
	}()
	received := time.Now()
	if stream, ok := streamOf(w); ok {
		defer stream.serve()()
	}
	if err := m.Unpack(); err != nil {
		m.UDPSize = ednsSize(m)
		m.Security = false
		s.reply(w, m, received, queryOf(w, m), Response{Code: FormatError, Reason: Malformed}, dns.MinMsgSize)
		return
	}
	limit := dns.MaxMsgSize
	if _, ok := w.Conn().(*net.UDPConn); ok {
		limit = min(max(dns.MinMsgSize, int(m.UDPSize)), maxUDPPayload)
	}
	if m.UDPSize > 0 {
		m.UDPSize = udpQuerySize
	}
	if m.Opcode == dns.OpcodeUpdate && m.Version == 0 {
		s.serveUpdate(w, m, limit)
		return
	}
	if s.transfers != nil && m.Version == 0 && asksForTransfer(m) {
		s.serveTransfer(ctx, w, m, limit)
		return
	}
	q := queryOf(w, m)
	// Only the question counts. The rest can take many times the message's own size
	// while the answer waits for an upstream.
	m.Answer, m.Ns, m.Extra, m.Pseudo = nil, nil, nil, nil
	s.reply(w, m, received, q, s.answer(m, q), limit)
}

func (s *server) answer(m *dns.Msg, q Query) Response {
	switch {
	case m.Version > 0:
		return Response{Code: dns.RcodeBadVers, Reason: Unsupported}
	case m.Question[0].Header().Class != dns.ClassINET:
		return Response{Code: Refused, Reason: Unsupported}
	}
	return s.handler(q)
}

// queryOf also takes a message that could not be read behind its question.
func queryOf(w dns.ResponseWriter, m *dns.Msg) Query {
	q := Query{
		Client:           clientAddress(w.RemoteAddr()),
		RecursionDesired: m.RecursionDesired,
		DNSSEC:           m.Security,
		CheckingDisabled: m.CheckingDisabled,
	}
	if len(m.Question) > 0 {
		q.Name, q.Type = Name(m.Question[0].Header().Name), questionType(m.Question[0])
	}
	return q
}

// streamOf returns the connection of a message that came over TCP.
func streamOf(w dns.ResponseWriter) (*halfCloseConn, bool) {
	stream, ok := w.Conn().(*halfCloseConn)
	return stream, ok
}

func questionType(question dns.RR) Type {
	if unknown, ok := question.(*dns.RFC3597); ok {
		return Type(unknown.RRType)
	}
	return Type(dns.RRToType(question))
}

// ednsSize is the UDPSize of the reply to a message that the library has not decoded.
// Without an OPT record, the reply would say that we do not know EDNS (RFC 6891,
// section 7).
func ednsSize(m *dns.Msg) uint16 {
	if usesEDNS(m.Data[dns.MsgPrefixSize:]) {
		return udpQuerySize
	}
	return 0
}

// becomeResponse turns a request into the start of its response, because the
// library reuses its buffer. A UDPSize of 0 means that the client did not use
// EDNS.
func becomeResponse(m *dns.Msg) {
	m.Response = true
	m.Truncated = false
	m.Zero = false
	m.CompactAnswers, m.Delegation, m.Flags, m.Version = false, false, 0, 0
	m.Answer, m.Ns, m.Extra, m.Pseudo = nil, nil, nil, nil
}

func (s *server) reply(w dns.ResponseWriter, m *dns.Msg, received time.Time, q Query, response Response, limit int) {
	isQuery := m.Opcode == dns.OpcodeQuery
	becomeResponse(m)
	took := time.Since(received)
	if stream, ok := streamOf(w); ok {
		defer stream.startReply()()
	}
	// The wait for a client that does not read is not part of the time that it took.
	packing := time.Now()
	response, err := s.pack(m, response, limit)
	took += time.Since(packing)
	if err != nil {
		s.logUnpackable(m, err)
	} else {
		m.WriteTo(w)
	}
	if s.answered != nil && isQuery {
		s.answered(Answered{Query: q, Code: response.Code, Reason: response.Reason, Received: received, Took: took})
	}
}

// pack makes the message that answers m. It returns the response that the
// message has, which is a failure if the wanted one cannot be packed.
func (s *server) pack(m *dns.Msg, response Response, limit int) (Response, error) {
	knowsDNSSEC := m.Security || m.AuthenticatedData // RFC 6840, section 5.8.
	response.AuthenticatedData = response.AuthenticatedData && knowsDNSSEC
	fill(m, response)
	err := m.Pack()
	if err == nil && len(m.Data)-dns.MsgPrefixSize > limit {
		// Leaving out part of a record set would look like a complete answer.
		fill(m, Response{Code: response.Code, Authoritative: response.Authoritative, RecursionAvailable: response.RecursionAvailable})
		m.Truncated = true
		err = m.Pack()
	}
	if err != nil {
		s.logUnpackable(m, err)
		response = Response{Code: ServerFailure, Reason: Unpackable, RecursionAvailable: response.RecursionAvailable}
		fill(m, response)
		m.Truncated = false
		err = m.Pack()
	}
	return response, err
}

func (s *server) logUnpackable(m *dns.Msg, err error) {
	attributes := []any{"error", err}
	if len(m.Question) > 0 {
		question := m.Question[0]
		attributes = append(attributes, "name", Name(question.Header().Name), "type", questionType(question).String())
	}
	s.log.Error("a DNS response could not be packed", attributes...)
}

func fill(m *dns.Msg, response Response) {
	m.Rcode = uint16(response.Code)
	m.Authoritative = response.Authoritative
	m.RecursionAvailable = response.RecursionAvailable
	m.AuthenticatedData = response.AuthenticatedData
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

func clientAddress(address net.Addr) netip.Addr {
	switch a := address.(type) {
	case *net.UDPAddr:
		return a.AddrPort().Addr()
	case *net.TCPAddr:
		return a.AddrPort().Addr()
	default:
		return netip.Addr{}
	}
}

func (c Code) String() string {
	if text, ok := dns.RcodeToString[uint16(c)]; ok {
		return text
	}
	return fmt.Sprintf("code %d", uint16(c))
}
