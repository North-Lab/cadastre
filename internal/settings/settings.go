// Package settings holds which upstreams a cluster asks for names it does not
// hold, how long it may use their answers, and which clients may ask it
// anything. It is part of the replicated state, so the same changes in the same
// order give the same settings on every node.
package settings

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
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

// ClientAccess is which clients may ask, as it was written.
type ClientAccess struct {
	AllowedRanges []string `json:"allowed_ranges"`
	// Owner is zero while the defaults apply, which anyone may replace.
	Owner owners.Owner `json:"owner,omitzero"`
}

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
	Route(name wire.Name) (domain wire.Name, servers []wire.Server)
	Servers() []wire.Server
	MaxStaleAge() time.Duration
	Allows(client netip.Addr) bool
}

// Store is safe for concurrent use. The objects it returns must not be changed.
type Store struct {
	mu sync.RWMutex
	// upstreams are in the order of their names.
	upstreams []Upstream
	// rules are in the order of their domains.
	rules  []ForwardingRule
	routes routes
	// access is nil while the defaults apply.
	access  *ClientAccess
	allowed []netip.Prefix
	// stale is nil while the default applies.
	stale *StaleAnswers
}

func NewStore() *Store {
	s := &Store{}
	s.resetClientAccess()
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
	i, err := s.find(id)
	if err != nil {
		return Upstream{}, err
	}
	return s.upstreams[i], nil
}

func (s *Store) find(id string) (int, error) {
	i := slices.IndexFunc(s.upstreams, func(u Upstream) bool { return u.ID == id })
	if i < 0 {
		return 0, problem.New(problem.NotFound, "", fmt.Sprintf("there is no upstream with the ID %q", id))
	}
	return i, nil
}

func (s *Store) ClientAccess() ClientAccess {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.access == nil {
		return ClientAccess{AllowedRanges: defaultAllowedRanges()}
	}
	return *s.access
}

// Allows reports whether a client with this address may ask.
func (s *Store) Allows(client netip.Addr) bool {
	client = client.Unmap().WithZone("")
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.ContainsFunc(s.allowed, func(p netip.Prefix) bool { return p.Contains(client) })
}

type Snapshot struct {
	Upstreams       []Upstream       `json:"upstreams"`
	ForwardingRules []ForwardingRule `json:"forwarding_rules,omitempty"`
	ClientAccess    *ClientAccess    `json:"client_access,omitempty"`
	StaleAnswers    *StaleAnswers    `json:"stale_answers,omitempty"`
}

func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Snapshot{append([]Upstream{}, s.upstreams...), slices.Clone(s.rules), s.access, s.stale}
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces every setting and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot) (replace func(), err error) {
	restored := NewStore()
	for _, u := range snapshot.Upstreams {
		if _, err := restored.createUpstream(u); err != nil {
			return nil, fmt.Errorf("upstream %s: %w", u.ID, err)
		}
	}
	for _, r := range snapshot.ForwardingRules {
		if _, err := restored.createRule(r); err != nil {
			return nil, fmt.Errorf("forwarding rule %s: %w", r.ID, err)
		}
	}
	if snapshot.ClientAccess != nil {
		if _, err := restored.setClientAccess(*snapshot.ClientAccess); err != nil {
			return nil, fmt.Errorf("client access: %w", err)
		}
	}
	if snapshot.StaleAnswers != nil {
		if err := snapshot.StaleAnswers.Check(); err != nil {
			return nil, fmt.Errorf("stale answers: %w", err)
		}
		restored.stale = snapshot.StaleAnswers
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.upstreams, s.rules, s.routes = restored.upstreams, restored.rules, restored.routes
		s.access, s.allowed = restored.access, restored.allowed
		s.stale = restored.stale
	}, nil
}

func (s *Store) setUpstreams(upstreams []Upstream) {
	slices.SortFunc(upstreams, func(a, b Upstream) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	s.upstreams = upstreams
	s.setRoutes()
}
