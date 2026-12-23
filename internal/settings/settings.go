// Package settings holds which upstreams a cluster asks for names it does not
// hold, how long it may use their answers, which clients may ask it anything,
// how much audit history it keeps, whether it logs queries, and when it takes
// snapshots. It is part of the replicated state, so the same changes in the same
// order give the same settings on every node.
package settings

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/addresses"
	"github.com/North-Lab/cadastre/internal/objects"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Upstream is an upstream as it was written. An empty protocol means plain DNS,
// as versions without a choice wrote it. A Store always returns one.
type Upstream struct {
	ID               string        `json:"id"`
	Name             string        `json:"name"`
	Address          string        `json:"address"`
	Protocol         wire.Protocol `json:"protocol,omitzero"`
	TLSName          string        `json:"tls_name,omitempty"`
	Path             string        `json:"path,omitempty"`
	MixWithEncrypted bool          `json:"mix_with_encrypted,omitempty"`
	// OnlyForRules keeps it from being asked for a name that no rule sends to it.
	OnlyForRules bool `json:"only_for_rules,omitempty"`
	// Owner, here and below, is the only one who may change the object.
	Owner owners.Owner `json:"owner,omitzero"`
}

// ClientAccessID is the ID of the only client access there is.
const ClientAccessID = "client-access"

func (Upstream) Kind() string              { return "upstream" }
func (u Upstream) Keys() (id, name string) { return u.ID, u.Name }
func (u Upstream) OwnedBy() owners.Owner   { return u.Owner }

func (u Upstream) SameSettings(o Upstream) bool {
	o.ID, o.Name, o.Owner = u.ID, u.Name, u.Owner
	return u == o
}

func (u Upstream) WithOwner(owner owners.Owner) Upstream {
	u.Owner = owner
	return u
}

// ClientAccess is which clients may ask, as it was written.
type ClientAccess struct {
	AllowedRanges []string `json:"allowed_ranges"`
	// Owner is zero while the defaults apply, which anyone may replace.
	Owner owners.Owner `json:"owner,omitzero"`
}

func (a ClientAccess) owner() owners.Owner { return a.Owner }

func (a ClientAccess) ownedBy(owner owners.Owner) ClientAccess {
	a.Owner = owner
	return a
}

func defaultClientAccess() ClientAccess { return ClientAccess{AllowedRanges: defaultAllowedRanges()} }

// defaultAllowedRanges are the private, loopback, link-local and Tailscale
// addresses (ADR 0007).
func defaultAllowedRanges() []string {
	return []string{
		"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7",
		"127.0.0.0/8", "::1/128",
		"169.254.0.0/16", "fe80::/10",
		"100.64.0.0/10",
	}
}

// Reader is a Store without the means to change it.
type Reader interface {
	Upstreams() []Upstream
	Upstream(id string) (Upstream, error)
	ForwardingRules() []ForwardingRule
	ForwardingRule(id string) (ForwardingRule, error)
	ClientAccess() ClientAccess
	StaleAnswers() StaleAnswers
	AuditRetention() AuditRetention
	SnapshotSchedule() SnapshotSchedule
	QueryLog() QueryLog
	Route(name wire.Name) (domain wire.Name, servers []wire.NamedServer)
	HasRuleIn(name wire.Name) bool
	Servers() []wire.NamedServer
	MaxStaleAge() time.Duration
	Allows(client netip.Addr) bool
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	mu sync.RWMutex
	// upstreams are in the order of their names.
	upstreams objects.Collection[Upstream]
	// rules are in the order of their domains.
	rules  objects.Collection[ForwardingRule]
	routes routes
	access singleton[ClientAccess]
	// allowed are the ranges of access. Only changeAccess changes them.
	allowed   []netip.Prefix
	stale     singleton[StaleAnswers]
	retention singleton[AuditRetention]
	queryLog  singleton[QueryLog]
	schedule  singleton[SnapshotSchedule]
}

func NewStore() *Store {
	s := &Store{
		access:    singleton[ClientAccess]{id: ClientAccessID, name: "client access", defaults: defaultClientAccess},
		stale:     singleton[StaleAnswers]{id: StaleAnswersID, name: "the setting for stale answers", defaults: defaultStaleAnswers},
		retention: singleton[AuditRetention]{id: AuditRetentionID, name: "audit retention", defaults: defaultAuditRetention},
		queryLog:  singleton[QueryLog]{id: QueryLogID, name: "the setting for the query log", defaults: defaultQueryLog},
		schedule:  singleton[SnapshotSchedule]{id: SnapshotScheduleID, name: "the snapshot schedule", defaults: defaultSnapshotSchedule},
	}
	if err := s.changeAccess(func(*singleton[ClientAccess]) error { return nil }); err != nil {
		panic(err)
	}
	return s
}

type ownable interface {
	objectID() string
	isOwnedBy(owners.Owner) bool
	renameOwner(from, to owners.Owner)
}

// singletons are in the order in which a rename adds them to the audit history, so a new
// one goes at the end.
func (s *Store) singletons() []ownable {
	return []ownable{&s.access, &s.stale, &s.retention, &s.queryLog, &s.schedule}
}

func (s *Store) Upstreams() []Upstream {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.upstreams)
}

func (s *Store) Upstream(id string) (Upstream, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.upstreams.Get(id)
}

func (s *Store) ClientAccess() ClientAccess {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.access.get()
}

// Allows reports whether a client with this address may ask.
func (s *Store) Allows(client netip.Addr) bool {
	client = addresses.OfClient(client)
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.ContainsFunc(s.allowed, func(p netip.Prefix) bool { return p.Contains(client) })
}

type Snapshot struct {
	Upstreams        []Upstream        `json:"upstreams"`
	ForwardingRules  []ForwardingRule  `json:"forwarding_rules,omitempty"`
	ClientAccess     *ClientAccess     `json:"client_access,omitempty"`
	StaleAnswers     *StaleAnswers     `json:"stale_answers,omitempty"`
	AuditRetention   *AuditRetention   `json:"audit_retention,omitempty"`
	QueryLog         *QueryLog         `json:"query_log,omitempty"`
	SnapshotSchedule *SnapshotSchedule `json:"snapshot_schedule,omitempty"`
}

func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Snapshot{append([]Upstream{}, s.upstreams...), slices.Clone(s.rules), s.access.set, s.stale.set, s.retention.set, s.queryLog.set, s.schedule.set}
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces every setting and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot) (replace func(), err error) {
	restored := NewStore()
	for _, u := range snapshot.Upstreams {
		if err := u.Check(); err != nil {
			return nil, fmt.Errorf("upstream %s: %w", u.ID, err)
		}
		if _, err := restored.createUpstream(u.Owner, u); err != nil {
			return nil, fmt.Errorf("upstream %s: %w", u.ID, err)
		}
	}
	rules, err := objects.Collect(snapshot.ForwardingRules)
	if err != nil {
		return nil, err
	}
	for _, r := range rules {
		if err := restored.checkUpstreamsExist(r); err != nil {
			return nil, fmt.Errorf("forwarding rule %s: %w", r.ID, err)
		}
	}
	restored.setRules(rules)
	if snapshot.ClientAccess != nil {
		if _, err := restored.createAccess(*snapshot.ClientAccess); err != nil {
			return nil, fmt.Errorf("client access: %w", err)
		}
	}
	if snapshot.StaleAnswers != nil {
		if _, err := restored.stale.create(*snapshot.StaleAnswers); err != nil {
			return nil, fmt.Errorf("stale answers: %w", err)
		}
	}
	if snapshot.AuditRetention != nil {
		if _, err := restored.retention.create(*snapshot.AuditRetention); err != nil {
			return nil, fmt.Errorf("audit retention: %w", err)
		}
	}
	if snapshot.QueryLog != nil {
		if _, err := restored.queryLog.create(*snapshot.QueryLog); err != nil {
			return nil, fmt.Errorf("query log: %w", err)
		}
	}
	if snapshot.SnapshotSchedule != nil {
		if _, err := restored.schedule.create(*snapshot.SnapshotSchedule); err != nil {
			return nil, fmt.Errorf("the snapshot schedule: %w", err)
		}
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.upstreams, s.rules, s.routes = restored.upstreams, restored.rules, restored.routes
		s.access, s.allowed = restored.access, restored.allowed
		s.stale, s.retention, s.queryLog = restored.stale, restored.retention, restored.queryLog
		s.schedule = restored.schedule
	}, nil
}

func (s *Store) setUpstreams(upstreams objects.Collection[Upstream]) {
	s.upstreams = upstreams
	s.setRoutes()
}
