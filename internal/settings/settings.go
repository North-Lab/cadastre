// Package settings holds which upstreams a cluster asks for names it does not
// hold, which clients may ask it anything, and how much audit history it keeps.
// It is part of the replicated state, so the same changes in the same order give
// the same settings on every node.
package settings

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"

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
	ClientAccess() ClientAccess
	AuditRetention() AuditRetention
	Servers() []wire.Server
	Allows(client netip.Addr) bool
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	mu sync.RWMutex
	// upstreams are in the order of their names.
	upstreams objects.Collection[Upstream]
	servers   []wire.Server
	access    singleton[ClientAccess]
	// allowed are the ranges of access. Only changeAccess changes them.
	allowed   []netip.Prefix
	retention singleton[AuditRetention]
}

func NewStore() *Store {
	s := &Store{
		access:    singleton[ClientAccess]{name: "client access", defaults: defaultClientAccess},
		retention: singleton[AuditRetention]{name: "audit retention", defaults: defaultAuditRetention},
	}
	if err := s.changeAccess(func(*singleton[ClientAccess]) error { return nil }); err != nil {
		panic(err)
	}
	return s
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

// Servers returns the upstreams to ask, in their order. While there is an
// encrypted one, a plain one is left out unless it says that it may be mixed.
// The slice changes only when the servers in it do.
func (s *Store) Servers() []wire.Server {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.servers
}

// Allows reports whether a client with this address may ask.
func (s *Store) Allows(client netip.Addr) bool {
	client = addresses.OfClient(client)
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.ContainsFunc(s.allowed, func(p netip.Prefix) bool { return p.Contains(client) })
}

type Snapshot struct {
	Upstreams      []Upstream      `json:"upstreams"`
	ClientAccess   *ClientAccess   `json:"client_access,omitempty"`
	AuditRetention *AuditRetention `json:"audit_retention,omitempty"`
}

func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Snapshot{append([]Upstream{}, s.upstreams...), s.access.set, s.retention.set}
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
	if snapshot.ClientAccess != nil {
		if _, err := restored.createAccess(*snapshot.ClientAccess); err != nil {
			return nil, fmt.Errorf("client access: %w", err)
		}
	}
	if snapshot.AuditRetention != nil {
		if _, err := restored.retention.create(*snapshot.AuditRetention); err != nil {
			return nil, fmt.Errorf("audit retention: %w", err)
		}
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.upstreams, s.servers = restored.upstreams, restored.servers
		s.access, s.allowed = restored.access, restored.allowed
		s.retention = restored.retention
	}, nil
}

func (s *Store) setUpstreams(upstreams objects.Collection[Upstream]) {
	s.upstreams = upstreams
	if servers := serversToAsk(upstreams); !slices.Equal(servers, s.servers) {
		s.servers = servers
	}
}

func serversToAsk(upstreams []Upstream) []wire.Server {
	encrypted := slices.ContainsFunc(upstreams, func(u Upstream) bool { return u.Protocol != wire.Plain })
	servers := make([]wire.Server, 0, len(upstreams))
	for _, u := range upstreams {
		if encrypted && u.Protocol == wire.Plain && !u.MixWithEncrypted {
			continue
		}
		server, _ := u.server()
		servers = append(servers, server)
	}
	return servers
}
