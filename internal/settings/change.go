package settings

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"regexp"

	"github.com/North-Lab/cadastre/internal/addresses"
	"github.com/North-Lab/cadastre/internal/objects"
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

	CreateStaleAnswers     Operation = "create-stale-answers"
	ReplaceStaleAnswers    Operation = "replace-stale-answers"
	ResetStaleAnswers      Operation = "reset-stale-answers"
	TakeOverStaleAnswers   Operation = "take-over-stale-answers"
	CreateAuditRetention   Operation = "create-audit-retention"
	ReplaceAuditRetention  Operation = "replace-audit-retention"
	ResetAuditRetention    Operation = "reset-audit-retention"
	TakeOverAuditRetention Operation = "take-over-audit-retention"

	CreateQueryLog   Operation = "create-query-log"
	ReplaceQueryLog  Operation = "replace-query-log"
	ResetQueryLog    Operation = "reset-query-log"
	TakeOverQueryLog Operation = "take-over-query-log"

	CreateSnapshotSchedule   Operation = "create-snapshot-schedule"
	ReplaceSnapshotSchedule  Operation = "replace-snapshot-schedule"
	ResetSnapshotSchedule    Operation = "reset-snapshot-schedule"
	TakeOverSnapshotSchedule Operation = "take-over-snapshot-schedule"
)

// Change is one change to the settings. It is stored in the Raft log, so a node
// must be able to read what an older version wrote. The writer chooses the ID
// of a new object, because every node must give it the same one.
type Change struct {
	Operation        Operation         `json:"operation"`
	Upstream         *Upstream         `json:"upstream,omitempty"`
	ForwardingRule   *ForwardingRule   `json:"forwarding_rule,omitempty"`
	ClientAccess     *ClientAccess     `json:"client_access,omitempty"`
	StaleAnswers     *StaleAnswers     `json:"stale_answers,omitempty"`
	AuditRetention   *AuditRetention   `json:"audit_retention,omitempty"`
	QueryLog         *QueryLog         `json:"query_log,omitempty"`
	SnapshotSchedule *SnapshotSchedule `json:"snapshot_schedule,omitempty"`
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
	case CreateAuditRetention, ReplaceAuditRetention:
		return c.AuditRetention.Check()
	case CreateQueryLog, ReplaceQueryLog:
		return c.QueryLog.Check()
	case CreateSnapshotSchedule, ReplaceSnapshotSchedule:
		return c.SnapshotSchedule.Check()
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
	case CreateAuditRetention, ReplaceAuditRetention:
		hasObject = c.AuditRetention != nil
	case CreateSnapshotSchedule, ReplaceSnapshotSchedule:
		hasObject = c.SnapshotSchedule != nil
	case CreateQueryLog, ReplaceQueryLog:
		hasObject = c.QueryLog != nil
	case ResetClientAccess, TakeOverClientAccess, ResetStaleAnswers, TakeOverStaleAnswers, ResetAuditRetention, TakeOverAuditRetention, ResetQueryLog, TakeOverQueryLog,
		ResetSnapshotSchedule, TakeOverSnapshotSchedule:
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
	ofRetention := func(r AuditRetention, err error) (Change, error) {
		return Change{Operation: c.Operation, AuditRetention: &r}, err
	}
	ofQueryLog := func(l QueryLog, err error) (Change, error) {
		return Change{Operation: c.Operation, QueryLog: &l}, err
	}
	ofSchedule := func(w SnapshotSchedule, err error) (Change, error) {
		return Change{Operation: c.Operation, SnapshotSchedule: &w}, err
	}
	switch c.Operation {
	case CreateUpstream:
		return ofUpstream(s.createUpstream(writer, *c.Upstream))
	case ReplaceUpstream:
		return ofUpstream(s.replaceUpstream(writer, *c.Upstream))
	case TakeOverUpstream:
		return ofUpstream(s.changeUpstreams(s.upstreams.TakeOver(writer, c.Upstream.ID)))
	case DeleteUpstream:
		return Change{Operation: c.Operation}, s.deleteUpstream(writer, c.Upstream.ID)
	case CreateClientAccess:
		return ofAccess(s.createAccess(c.ClientAccess.ownedBy(writer)))
	case ReplaceClientAccess:
		return ofAccess(s.replaceAccess(c.ClientAccess.ownedBy(writer)))
	case TakeOverClientAccess:
		return ofAccess(s.access.takeOver(writer))
	case ResetClientAccess:
		return Change{Operation: c.Operation}, s.resetAccess(writer)
	case CreateForwardingRule:
		return ofRule(s.changeRules(s.rules.Create(writer, *c.ForwardingRule)))
	case ReplaceForwardingRule:
		return ofRule(s.changeRules(s.rules.Replace(writer, *c.ForwardingRule)))
	case TakeOverForwardingRule:
		return ofRule(s.changeRules(s.rules.TakeOver(writer, c.ForwardingRule.ID)))
	case DeleteForwardingRule:
		return Change{Operation: c.Operation}, s.deleteRule(writer, c.ForwardingRule.ID)
	case CreateStaleAnswers:
		return ofStale(s.stale.create(c.StaleAnswers.ownedBy(writer)))
	case ReplaceStaleAnswers:
		return ofStale(s.stale.replace(c.StaleAnswers.ownedBy(writer)))
	case TakeOverStaleAnswers:
		return ofStale(s.stale.takeOver(writer))
	case ResetStaleAnswers:
		return Change{Operation: c.Operation}, s.stale.reset(writer)
	case CreateAuditRetention:
		return ofRetention(s.retention.create(c.AuditRetention.ownedBy(writer)))
	case ReplaceAuditRetention:
		return ofRetention(s.retention.replace(c.AuditRetention.ownedBy(writer)))
	case TakeOverAuditRetention:
		return ofRetention(s.retention.takeOver(writer))
	case ResetAuditRetention:
		return Change{Operation: c.Operation}, s.retention.reset(writer)
	case CreateQueryLog:
		return ofQueryLog(s.queryLog.create(c.QueryLog.ownedBy(writer)))
	case ReplaceQueryLog:
		return ofQueryLog(s.queryLog.replace(c.QueryLog.ownedBy(writer)))
	case TakeOverQueryLog:
		return ofQueryLog(s.queryLog.takeOver(writer))
	case ResetQueryLog:
		return Change{Operation: c.Operation}, s.queryLog.reset(writer)
	case CreateSnapshotSchedule:
		return ofSchedule(s.schedule.create(c.SnapshotSchedule.ownedBy(writer)))
	case ReplaceSnapshotSchedule:
		return ofSchedule(s.schedule.replace(c.SnapshotSchedule.ownedBy(writer)))
	case TakeOverSnapshotSchedule:
		return ofSchedule(s.schedule.takeOver(writer))
	case ResetSnapshotSchedule:
		return Change{Operation: c.Operation}, s.schedule.reset(writer)
	default:
		return Change{}, unknownChange(c.Operation)
	}
}

func (s *Store) createUpstream(writer owners.Owner, wanted Upstream) (Upstream, error) {
	wanted.Protocol = wanted.protocol()
	return s.changeUpstreams(s.upstreams.Create(writer, wanted))
}

func (s *Store) replaceUpstream(writer owners.Owner, wanted Upstream) (Upstream, error) {
	wanted.Protocol = wanted.protocol()
	return s.changeUpstreams(s.upstreams.Replace(writer, wanted))
}

func (s *Store) changeUpstreams(changed objects.Collection[Upstream], upstream Upstream, err error) (Upstream, error) {
	if err != nil {
		return Upstream{}, err
	}
	s.setUpstreams(changed)
	return upstream, nil
}

func (s *Store) deleteUpstream(writer owners.Owner, id string) error {
	changed, err := s.upstreams.Delete(writer, id)
	if err != nil {
		return err
	}
	if err := s.checkInNoRule(id); err != nil {
		return err
	}
	s.setUpstreams(changed)
	return nil
}

// Owned is the part of the settings that one owner has.
type Owned struct {
	Upstreams                                            []Upstream
	ForwardingRules                                      []ForwardingRule
	ClientAccess, StaleAnswers, AuditRetention, QueryLog bool
	SnapshotSchedule                                     bool
}

// OwnedBy lists what RenameOwner would change.
func (s *Store) OwnedBy(owner owners.Owner) Owned {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Owned{
		Upstreams: s.upstreams.OwnedBy(owner), ForwardingRules: s.rules.OwnedBy(owner),
		ClientAccess: s.access.isOwnedBy(owner), StaleAnswers: s.stale.isOwnedBy(owner), AuditRetention: s.retention.isOwnedBy(owner),
		QueryLog:         s.queryLog.isOwnedBy(owner),
		SnapshotSchedule: s.schedule.isOwnedBy(owner),
	}
}

func (s *Store) RenameOwner(from, to owners.Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upstreams = s.upstreams.RenameOwner(from, to)
	s.rules = s.rules.RenameOwner(from, to)
	s.access.renameOwner(from, to)
	s.stale.renameOwner(from, to)
	s.retention.renameOwner(from, to)
	s.queryLog.renameOwner(from, to)
	s.schedule.renameOwner(from, to)
}

func (s *Store) createAccess(wanted ClientAccess) (created ClientAccess, err error) {
	err = s.changeAccess(func(access *singleton[ClientAccess]) error {
		created, err = access.create(wanted)
		return err
	})
	return created, err
}

func (s *Store) replaceAccess(wanted ClientAccess) (replaced ClientAccess, err error) {
	err = s.changeAccess(func(access *singleton[ClientAccess]) error {
		replaced, err = access.replace(wanted)
		return err
	})
	return replaced, err
}

func (s *Store) resetAccess(writer owners.Owner) error {
	return s.changeAccess(func(access *singleton[ClientAccess]) error { return access.reset(writer) })
}

// changeAccess is for every change of the ranges. It keeps allowed the same as
// them, and changes nothing if either cannot be done.
func (s *Store) changeAccess(change func(*singleton[ClientAccess]) error) error {
	access := s.access
	if err := change(&access); err != nil {
		return err
	}
	allowed, err := parseRanges(access.get().AllowedRanges)
	if err != nil {
		// Only the text, because wrapping a *problem.Problem would make this a refusal.
		return errors.New("reading the ranges of client access: " + err.Error())
	}
	s.access, s.allowed = access, allowed
	return nil
}

func invalid(field string, err error) error {
	return problem.New(problem.Invalid, field, err.Error())
}

// A path has no template, because Cadastre sends every question in a body.
var dohPath = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@/-]*$`)

var hostName = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)*[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// Check finds the mistakes that do not depend on what else exists.
func (u Upstream) Check() error {
	if err := objects.CheckName("an upstream", u.Name); err != nil {
		return err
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
	ranges, i, err := addresses.ParseRanges(texts)
	if err != nil {
		return nil, invalid(fmt.Sprintf("allowed_ranges[%d]", i), err)
	}
	return ranges, nil
}
