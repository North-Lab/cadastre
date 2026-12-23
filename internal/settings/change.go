package settings

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"

	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/wire"
)

const defaultDoHPath = "/dns-query"

var defaultPorts = map[wire.Protocol]uint16{wire.Plain: 53, wire.DoT: 853, wire.DoH: 443}

type Operation string

const (
	CreateUpstream      Operation = "create-upstream"
	ReplaceUpstream     Operation = "replace-upstream"
	DeleteUpstream      Operation = "delete-upstream"
	CreateClientAccess  Operation = "create-client-access"
	ReplaceClientAccess Operation = "replace-client-access"
	ResetClientAccess   Operation = "reset-client-access"
)

// Change is one change to the settings. It is stored in the Raft log, so a node
// must be able to read what an older version wrote. The writer chooses the ID
// of a new object, because every node must give it the same one.
type Change struct {
	Operation    Operation     `json:"operation"`
	Upstream     *Upstream     `json:"upstream,omitempty"`
	ClientAccess *ClientAccess `json:"client_access,omitempty"`
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	if err := c.checkForm(); err != nil {
		return err
	}
	switch c.Operation {
	case CreateUpstream, ReplaceUpstream:
		return c.Upstream.Check()
	case CreateClientAccess, ReplaceClientAccess:
		return c.ClientAccess.Check()
	}
	return nil
}

// checkForm refuses an unknown operation, and one without its object.
func (c Change) checkForm() error {
	hasObject := true
	switch c.Operation {
	case CreateUpstream, ReplaceUpstream, DeleteUpstream:
		hasObject = c.Upstream != nil
	case CreateClientAccess, ReplaceClientAccess:
		hasObject = c.ClientAccess != nil
	case ResetClientAccess:
	default:
		return unknownChange(c.Operation)
	}
	if !hasObject {
		return fmt.Errorf("the change %q has no object", c.Operation)
	}
	if c.Upstream != nil && c.Upstream.Protocol != "" {
		// Another node may know it, so a refusal here would make them differ.
		if _, known := defaultPorts[c.Upstream.Protocol]; !known {
			return fmt.Errorf("unknown protocol %q", c.Upstream.Protocol)
		}
	}
	return nil
}

func unknownChange(o Operation) error { return fmt.Errorf("unknown change %q", o) }

// Apply makes a change, or refuses it and changes nothing. It returns the
// change with its object as it is now stored: a repeated creation returns the
// object that already exists. A deletion returns no object. A refusal is a
// *problem.Problem, and any other error means that this version cannot read the
// change.
func (s *Store) Apply(c Change) (Change, error) {
	if err := c.checkForm(); err != nil {
		return Change{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch c.Operation {
	case CreateUpstream:
		u, err := s.createUpstream(*c.Upstream)
		return Change{Operation: c.Operation, Upstream: &u}, err
	case ReplaceUpstream:
		u, err := s.replaceUpstream(*c.Upstream)
		return Change{Operation: c.Operation, Upstream: &u}, err
	case DeleteUpstream:
		return Change{Operation: c.Operation}, s.deleteUpstream(c.Upstream.ID)
	case CreateClientAccess:
		access, err := s.createClientAccess(*c.ClientAccess)
		return Change{Operation: c.Operation, ClientAccess: &access}, err
	case ReplaceClientAccess:
		access, err := s.replaceClientAccess(*c.ClientAccess)
		return Change{Operation: c.Operation, ClientAccess: &access}, err
	case ResetClientAccess:
		s.resetClientAccess()
		return Change{Operation: c.Operation}, nil
	default:
		return Change{}, unknownChange(c.Operation)
	}
}

func (s *Store) createUpstream(wanted Upstream) (Upstream, error) {
	if err := wanted.Check(); err != nil {
		return Upstream{}, err
	}
	if i := s.named(wanted.Name); i >= 0 {
		if s.upstreams[i].hasSettingsOf(wanted) {
			return s.upstreams[i], nil
		}
		return Upstream{}, s.nameTaken(i)
	}
	if _, err := s.find(wanted.ID); err == nil {
		return Upstream{}, problem.New(problem.Conflict, "", fmt.Sprintf("the ID %q is taken", wanted.ID))
	}
	s.setUpstreams(append(slices.Clone(s.upstreams), wanted))
	return wanted, nil
}

func (s *Store) replaceUpstream(wanted Upstream) (Upstream, error) {
	i, err := s.find(wanted.ID)
	if err != nil {
		return Upstream{}, err
	}
	if err := wanted.Check(); err != nil {
		return Upstream{}, err
	}
	if other := s.named(wanted.Name); other >= 0 && other != i {
		return Upstream{}, s.nameTaken(other)
	}
	upstreams := slices.Clone(s.upstreams)
	upstreams[i] = wanted
	s.setUpstreams(upstreams)
	return wanted, nil
}

func (s *Store) deleteUpstream(id string) error {
	i, err := s.find(id)
	if err != nil {
		return err
	}
	s.setUpstreams(slices.Delete(slices.Clone(s.upstreams), i, i+1))
	return nil
}

func (s *Store) named(name string) int {
	return slices.IndexFunc(s.upstreams, func(u Upstream) bool { return u.Name == name })
}

func (s *Store) nameTaken(by int) error {
	return problem.New(problem.Conflict, "name", fmt.Sprintf("another upstream has this name, with the ID %q", s.upstreams[by].ID))
}

// createClientAccess refuses even the ranges that are already set, because
// client access has no ID that tells the writer whether it set them.
func (s *Store) createClientAccess(wanted ClientAccess) (ClientAccess, error) {
	if err := wanted.Check(); err != nil {
		return ClientAccess{}, err
	}
	if s.access != nil {
		return ClientAccess{}, problem.New(problem.Conflict, "", "client access is already set, so the defaults no longer apply")
	}
	return s.replaceClientAccess(wanted)
}

func (s *Store) replaceClientAccess(wanted ClientAccess) (ClientAccess, error) {
	allowed, err := parseRanges(wanted.AllowedRanges)
	if err != nil {
		return ClientAccess{}, err
	}
	s.access, s.allowed = &wanted, allowed
	return wanted, nil
}

func (s *Store) resetClientAccess() {
	s.access = nil
	s.allowed, _ = parseRanges(defaultAllowedRanges())
}

func invalid(field string, err error) error {
	return problem.New(problem.Invalid, field, err.Error())
}

var upstreamName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,63}$`)

// A path has no template, because Cadastre sends every question in a body.
var dohPath = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@/-]*$`)

var hostName = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)*[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// Check finds the mistakes that do not depend on what else exists.
func (u Upstream) Check() error {
	if !upstreamName.MatchString(u.Name) {
		return invalid("name", fmt.Errorf("%q is not a name for an upstream: use 1 to 63 letters, digits, dots, hyphens and underscores", u.Name))
	}
	_, err := u.server()
	return err
}

func (u Upstream) protocol() wire.Protocol { return cmp.Or(u.Protocol, wire.Plain) }

func (u Upstream) hasSettingsOf(other Upstream) bool {
	u.ID, u.Protocol, other.Protocol = other.ID, u.protocol(), other.protocol()
	return u == other
}

func (u Upstream) server() (wire.Server, error) {
	protocol := u.protocol()
	port, known := defaultPorts[protocol]
	if !known {
		return wire.Server{}, invalid("protocol", fmt.Errorf("the protocol is %q, and must be %s, %s or %s", protocol, wire.Plain, wire.DoT, wire.DoH))
	}
	address, err := parseAddress(u.Address, port)
	if err != nil {
		return wire.Server{}, invalid("address", err)
	}
	if protocol == wire.Plain && u.TLSName != "" {
		return wire.Server{}, invalid("tls_name", errors.New("plain DNS has no TLS; set the protocol to dot or doh, or leave this out"))
	}
	if protocol != wire.Plain {
		if err := checkTLSName(u.TLSName); err != nil {
			return wire.Server{}, invalid("tls_name", err)
		}
		if u.MixWithEncrypted {
			return wire.Server{}, invalid("mix_with_encrypted", errors.New("this is only for plain upstreams, and this one is encrypted"))
		}
	}
	server := wire.Server{Address: address, Protocol: protocol, TLSName: u.TLSName}
	if protocol == wire.DoH {
		server.Path = cmp.Or(u.Path, defaultDoHPath)
		if !dohPath.MatchString(server.Path) {
			return wire.Server{}, invalid("path", fmt.Errorf("%q must start with / and have no query or template, such as %s", u.Path, defaultDoHPath))
		}
	} else if u.Path != "" {
		return wire.Server{}, invalid("path", errors.New("only doh has a path"))
	}
	return server, nil
}

func checkTLSName(name string) error {
	if name == "" {
		return errors.New("an encrypted upstream needs the name that its certificate has")
	}
	_, err := netip.ParseAddr(name)
	if err == nil || len(name) > 253 || !hostName.MatchString(name) {
		return fmt.Errorf("%q is not a host name, such as dns.example.com", name)
	}
	return nil
}

func parseAddress(text string, defaultPort uint16) (netip.AddrPort, error) {
	server, err := netip.ParseAddrPort(text)
	if err != nil {
		address, err := netip.ParseAddr(text)
		if err != nil {
			return netip.AddrPort{}, fmt.Errorf("%q is not an IP address with an optional port, such as 192.0.2.53, 192.0.2.53:5353 or [2001:db8::53]:5353", text)
		}
		server = netip.AddrPortFrom(address, defaultPort)
	}
	if server.Port() == 0 {
		return netip.AddrPort{}, fmt.Errorf("%q has port 0, which no server can have", text)
	}
	if server.Addr().IsUnspecified() || server.Addr().IsMulticast() || server.Addr().Unmap() == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return netip.AddrPort{}, fmt.Errorf("%q is not the address of one server", text)
	}
	return server, nil
}

// Check finds mistakes in the ranges.
func (a ClientAccess) Check() error {
	_, err := parseRanges(a.AllowedRanges)
	return err
}

func parseRanges(texts []string) ([]netip.Prefix, error) {
	if len(texts) == 0 {
		return nil, invalid("allowed_ranges", errors.New("it needs at least one range, or no client can ask"))
	}
	var ranges []netip.Prefix
	for i, text := range texts {
		parsed, err := parseRange(text)
		if err == nil && slices.Contains(ranges, parsed) {
			err = fmt.Errorf("%q is there more than once", text)
		}
		if err != nil {
			return nil, invalid(fmt.Sprintf("allowed_ranges[%d]", i), err)
		}
		ranges = append(ranges, parsed)
	}
	return ranges, nil
}

func parseRange(text string) (netip.Prefix, error) {
	parsed, err := netip.ParsePrefix(text)
	switch {
	case err != nil:
		return netip.Prefix{}, fmt.Errorf("%q is not an address range, such as 192.0.2.0/24 or 2001:db8::/32", text)
	case parsed.Addr().Is4In6():
		return netip.Prefix{}, fmt.Errorf("%q is a range of IPv4 addresses; write it as one", text)
	case parsed != parsed.Masked():
		return netip.Prefix{}, fmt.Errorf("%q does not start at the first address of a range; did you mean %s?", text, parsed.Masked())
	}
	return parsed, nil
}
