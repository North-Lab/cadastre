package wire

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
)

// Protocol is how an upstream is asked. The values are stored and in the API.
type Protocol string

const (
	Plain Protocol = "plain"
	DoT   Protocol = "dot"
	DoH   Protocol = "doh"
)

// IsZero lets omitzero leave out plain DNS as well as no protocol. Versions that
// knew only plain DNS assume it, and refuse a protocol in stored data (ADR 0002).
func (p Protocol) IsZero() bool { return p == "" || p == Plain }

// Server is where and how to ask an upstream. TLSName is the name that its
// certificate must have, and is empty for plain DNS. Only DoH has a Path.
type Server struct {
	Address  netip.AddrPort
	Protocol Protocol
	TLSName  string
	Path     string
}

func (s Server) String() string {
	if s.Protocol == Plain {
		return s.Address.String()
	}
	return fmt.Sprintf("%s %s (%s%s)", s.Protocol, s.Address, s.TLSName, s.Path)
}

// NamedServer is the server of an upstream with the name of that upstream. Two
// upstreams can have the same server. Its text is that of the server alone.
type NamedServer struct {
	Name string
	Server
}

// ErrUnusable is why an exchange failed although the server answered.
var ErrUnusable = errors.New("the answer cannot be used")

// Client asks one upstream, and keeps connections to it open between questions
// if they are encrypted. It is safe for concurrent use.
type Client interface {
	// Exchange asks a question. The response has what the server said, whether
	// or not it belongs to the question.
	Exchange(ctx context.Context, q Query) (Response, error)
}

// NewClient opens no connection yet. Connections that are not used close by
// themselves, so a client needs no closing.
func NewClient(s Server) Client {
	switch s.Protocol {
	case Plain:
		return plainClient{s.Address}
	case DoT:
		return &dotClient{server: s}
	case DoH:
		return newDoHClient(s)
	default:
		return unknownProtocol{s.Protocol}
	}
}

// unknownProtocol fails, because asking over plain DNS instead would reveal
// what should have been encrypted.
type unknownProtocol struct{ protocol Protocol }

func (u unknownProtocol) Exchange(context.Context, Query) (Response, error) {
	return Response{}, fmt.Errorf("the protocol %q is unknown", u.protocol)
}
