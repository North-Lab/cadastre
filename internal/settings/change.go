package settings

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/wire"
)

const defaultDoHPath = "/dns-query"

var defaultPorts = map[wire.Protocol]uint16{wire.Plain: 53, wire.DoT: 853, wire.DoH: 443}

type Operation string

const (
	CreateUpstream       Operation = "create-upstream"
	ReplaceUpstream      Operation = "replace-upstream"
	DeleteUpstream       Operation = "delete-upstream"
	TakeOverUpstream     Operation = "take-over-upstream"
	CreateClientAccess   Operation = "create-client-access"
	ReplaceClientAccess  Operation = "replace-client-access"
	ResetClientAccess    Operation = "reset-client-access"
	TakeOverClientAccess Operation = "take-over-client-access"

	CreateForwardingRule   Operation = "create-forwarding-rule"
	ReplaceForwardingRule  Operation = "replace-forwarding-rule"
	DeleteForwardingRule   Operation = "delete-forwarding-rule"
	TakeOverForwardingRule Operation = "take-over-forwarding-rule"

	CreateStaleAnswers   Operation = "create-stale-answers"
	ReplaceStaleAnswers  Operation = "replace-stale-answers"
	ResetStaleAnswers    Operation = "reset-stale-answers"
	TakeOverStaleAnswers Operation = "take-over-stale-answers"
)

// Change is one change to the settings. It is stored in the Raft log, so a node
// must be able to read what an older version wrote. The writer chooses the ID
// of a new object, because every node must give it the same one.
type Change struct {
	Operation      Operation       `json:"operation"`
	Upstream       *Upstream       `json:"upstream,omitempty"`
	ForwardingRule *ForwardingRule `json:"forwarding_rule,omitempty"`
	ClientAccess   *ClientAccess   `json:"client_access,omitempty"`
	StaleAnswers   *StaleAnswers   `json:"stale_answers,omitempty"`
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
	case CreateForwardingRule, ReplaceForwardingRule:
		return c.ForwardingRule.Check()
	case CreateStaleAnswers, ReplaceStaleAnswers:
		return c.StaleAnswers.Check()
	}
	return nil
}

// checkForm refuses an unknown operation, and one without its object.
func (c Change) checkForm() error {
	hasObject := true
	switch c.Operation {
	case CreateUpstream, ReplaceUpstream, DeleteUpstream, TakeOverUpstream:
		hasObject = c.Upstream != nil
	case CreateClientAccess, ReplaceClientAccess:
		hasObject = c.ClientAccess != nil
	case CreateForwardingRule, ReplaceForwardingRule, DeleteForwardingRule, TakeOverForwardingRule:
		hasObject = c.ForwardingRule != nil
	case CreateStaleAnswers, ReplaceStaleAnswers:
		hasObject = c.StaleAnswers != nil
	case ResetClientAccess, TakeOverClientAccess, ResetStaleAnswers, TakeOverStaleAnswers:
	default:
		return unknownChange(c.Operation)
	}
	if !hasObject {
		return fmt.Errorf("the change %q has no object", c.Operation)
	}
	return nil
}

func unknownChange(o Operation) error { return fmt.Errorf("unknown change %q", o) }

// Apply makes a writer's change, or refuses it and changes nothing. It returns the
// change with its object as it is now stored: a repeated creation returns the
// object that already exists. A deletion returns no object. A refusal is a
// *problem.Problem, and any other error means that this version cannot read the
// change.
//
// Whoever wrote the change checked it, so one that fails its Check has something
// that only another version knows, such as a new form of address.
func (s *Store) Apply(writer owners.Owner, c Change) (Change, error) {
	if err := c.Check(); err != nil {
		// Only the text, because wrapping a *problem.Problem would make this a refusal.
		return Change{}, errors.New(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ofUpstream := func(u Upstream, err error) (Change, error) {
		return Change{Operation: c.Operation, Upstream: &u}, err
	}
	ofAccess := func(a ClientAccess, err error) (Change, error) {
		return Change{Operation: c.Operation, ClientAccess: &a}, err
	}
	ofRule := func(r ForwardingRule, err error) (Change, error) {
		return Change{Operation: c.Operation, ForwardingRule: &r}, err
	}
	ofStale := func(a StaleAnswers, err error) (Change, error) {
		return Change{Operation: c.Operation, StaleAnswers: &a}, err
	}
	switch c.Operation {
	case CreateUpstream:
		return ofUpstream(s.createUpstream(c.Upstream.ownedBy(writer)))
	case ReplaceUpstream:
		return ofUpstream(s.replaceUpstream(writer, *c.Upstream))
	case TakeOverUpstream:
		return ofUpstream(s.takeOverUpstream(writer, c.Upstream.ID))
	case DeleteUpstream:
		return Change{Operation: c.Operation}, s.deleteUpstream(writer, c.Upstream.ID)
	case CreateClientAccess:
		return ofAccess(s.createClientAccess(c.ClientAccess.ownedBy(writer)))
	case ReplaceClientAccess:
		return ofAccess(s.replaceClientAccess(writer, *c.ClientAccess))
	case TakeOverClientAccess:
		return ofAccess(s.takeOverClientAccess(writer))
	case ResetClientAccess:
		if err := s.checkClientAccessWriter(writer); err != nil {
			return Change{}, err
		}
		s.resetClientAccess()
		return Change{Operation: c.Operation}, nil
	case CreateForwardingRule:
		return ofRule(s.createRule(c.ForwardingRule.ownedBy(writer)))
	case ReplaceForwardingRule:
		return ofRule(s.replaceRule(writer, *c.ForwardingRule))
	case TakeOverForwardingRule:
		return ofRule(s.takeOverRule(writer, c.ForwardingRule.ID))
	case DeleteForwardingRule:
		return Change{Operation: c.Operation}, s.deleteRule(writer, c.ForwardingRule.ID)
	case CreateStaleAnswers:
		return ofStale(s.createStaleAnswers(c.StaleAnswers.ownedBy(writer)))
	case ReplaceStaleAnswers:
		return ofStale(s.replaceStaleAnswers(writer, *c.StaleAnswers))
	case TakeOverStaleAnswers:
		return ofStale(s.takeOverStaleAnswers(writer))
	case ResetStaleAnswers:
		if err := s.checkStaleAnswersWriter(writer); err != nil {
			return Change{}, err
		}
		s.stale = nil
		return Change{Operation: c.Operation}, nil
	default:
		return Change{}, unknownChange(c.Operation)
	}
}

func (u Upstream) ownedBy(owner owners.Owner) Upstream {
	u.Owner = owner
	return u
}

func (a ClientAccess) ownedBy(owner owners.Owner) ClientAccess {
	a.Owner = owner
	return a
}

func (s *Store) createUpstream(wanted Upstream) (Upstream, error) {
	if err := wanted.Check(); err != nil {
		return Upstream{}, err
	}
	wanted.Protocol = wanted.protocol()
	if i := s.named(wanted.Name); i >= 0 {
		repeated := wanted
		repeated.ID = s.upstreams[i].ID
		if s.upstreams[i] == repeated {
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

func (s *Store) replaceUpstream(writer owners.Owner, wanted Upstream) (Upstream, error) {
	i, err := s.find(wanted.ID)
	if err != nil {
		return Upstream{}, err
	}
	if err := s.upstreams[i].checkWriter(writer); err != nil {
		return Upstream{}, err
	}
	if other := s.named(wanted.Name); other >= 0 && other != i {
		return Upstream{}, s.nameTaken(other)
	}
	upstreams := slices.Clone(s.upstreams)
	wanted.Owner, wanted.Protocol = upstreams[i].Owner, wanted.protocol()
	upstreams[i] = wanted
	s.setUpstreams(upstreams)
	return wanted, nil
}

func (u Upstream) checkWriter(writer owners.Owner) error {
	return u.Owner.Check("the upstream", writer)
}

func (s *Store) takeOverUpstream(writer owners.Owner, id string) (Upstream, error) {
	i, err := s.find(id)
	if err != nil {
		return Upstream{}, err
	}
	s.upstreams = slices.Clone(s.upstreams)
	s.upstreams[i].Owner = writer
	return s.upstreams[i], nil
}

func (s *Store) deleteUpstream(writer owners.Owner, id string) error {
	i, err := s.find(id)
	if err != nil {
		return err
	}
	if err := s.upstreams[i].checkWriter(writer); err != nil {
		return err
	}
	if err := s.checkInNoRule(id); err != nil {
		return err
	}
	s.setUpstreams(slices.Delete(slices.Clone(s.upstreams), i, i+1))
	return nil
}

func (s *Store) named(name string) int {
	return slices.IndexFunc(s.upstreams, func(u Upstream) bool { return u.Name == name })
}

func (s *Store) nameTaken(by int) error {
	return problem.New(problem.Conflict, "name", fmt.Sprintf("another upstream has this name, with the ID %q, and belongs to %s", s.upstreams[by].ID, s.upstreams[by].Owner))
}

// createClientAccess refuses even the ranges that are already set, because
// client access has no ID that tells the writer whether it set them.
func (s *Store) createClientAccess(wanted ClientAccess) (ClientAccess, error) {
	if s.access != nil {
		return ClientAccess{}, problem.New(problem.Conflict, "", fmt.Sprintf("client access is already set and belongs to %s, so the defaults no longer apply", s.access.Owner))
	}
	return s.setClientAccess(wanted)
}

func (s *Store) replaceClientAccess(writer owners.Owner, wanted ClientAccess) (ClientAccess, error) {
	if err := s.checkClientAccessWriter(writer); err != nil {
		return ClientAccess{}, err
	}
	return s.setClientAccess(wanted.ownedBy(writer))
}

// checkClientAccessWriter lets anyone replace the defaults, which have no owner.
func (s *Store) checkClientAccessWriter(writer owners.Owner) error {
	if s.access == nil {
		return nil
	}
	return s.access.Owner.Check("client access", writer)
}

func (s *Store) takeOverClientAccess(writer owners.Owner) (ClientAccess, error) {
	if s.access == nil {
		return ClientAccess{}, problem.New(problem.NotFound, "", "client access has its defaults, which belong to nobody; set it to own it")
	}
	taken := s.access.ownedBy(writer)
	s.access = &taken
	return taken, nil
}

func (s *Store) RenameOwner(from, to owners.Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upstreams = slices.Clone(s.upstreams)
	for i := range s.upstreams {
		if s.upstreams[i].Owner == from {
			s.upstreams[i].Owner = to
		}
	}
	if s.access != nil && s.access.Owner == from {
		renamed := s.access.ownedBy(to)
		s.access = &renamed
	}
	s.rules = slices.Clone(s.rules)
	for i := range s.rules {
		if s.rules[i].Owner == from {
			s.rules[i].Owner = to
		}
	}
	if s.stale != nil && s.stale.Owner == from {
		renamed := s.stale.ownedBy(to)
		s.stale = &renamed
	}
}

func (s *Store) setClientAccess(wanted ClientAccess) (ClientAccess, error) {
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
	if u.OnlyForRules && u.MixWithEncrypted {
		return invalid("mix_with_encrypted", errors.New("this is about default upstreams, and one with only_for_rules is not a default one"))
	}
	_, err := u.server()
	return err
}

func (u Upstream) protocol() wire.Protocol { return cmp.Or(u.Protocol, wire.Plain) }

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
	server := wire.Server{Address: address, Protocol: protocol, TLSName: u.TLSName}
	switch protocol {
	case wire.Plain:
		if u.TLSName != "" {
			return wire.Server{}, invalid("tls_name", errors.New("plain DNS has no TLS; set the protocol to dot or doh, or leave this out"))
		}
		err = u.checkNoPath()
	case wire.DoT:
		err = cmp.Or(u.checkEncrypted(), u.checkNoPath())
	case wire.DoH:
		server.Path = cmp.Or(u.Path, defaultDoHPath)
		err = cmp.Or(u.checkEncrypted(), checkPath(server.Path))
	}
	if err != nil {
		return wire.Server{}, err
	}
	return server, nil
}

func (u Upstream) checkEncrypted() error {
	if err := checkTLSName(u.TLSName); err != nil {
		return invalid("tls_name", err)
	}
	if u.MixWithEncrypted {
		return invalid("mix_with_encrypted", errors.New("this is only for plain upstreams, and this one is encrypted"))
	}
	return nil
}

func (u Upstream) checkNoPath() error {
	if u.Path != "" {
		return invalid("path", errors.New("only doh has a path"))
	}
	return nil
}

func checkPath(path string) error {
	if !dohPath.MatchString(path) {
		return invalid("path", fmt.Errorf("%q must start with / and have no query or template, such as %s", path, defaultDoHPath))
	}
	return nil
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
