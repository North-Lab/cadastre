// Package identity holds the identity provider's settings and the sessions of
// the people who logged in with it. It is part of the replicated state, so the
// same changes in the same order give the same sessions on every node.
package identity

import (
	"cmp"
	"crypto/rand"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// valuePrefix lets secret scanners find a leaked session, so it cannot change.
const valuePrefix = "cadastre_session_"

// NewValue returns a new secret with 130 random bits.
func NewValue() string { return valuePrefix + rand.Text() }

// IsValue tells a session's value from an API token's.
func IsValue(text string) bool { return strings.HasPrefix(text, valuePrefix) }

// Provider is the identity provider as it was written. Someone in groups of
// both roles is an admin.
type Provider struct {
	Issuer         string   `json:"issuer"`
	ClientID       string   `json:"client_id"`
	AdminGroups    []string `json:"admin_groups,omitempty"`
	ReadOnlyGroups []string `json:"read_only_groups,omitempty"`
	// Owner is the only one who may change or delete the settings.
	Owner owners.Owner `json:"owner,omitzero"`
}

// RoleOf returns the role of someone in these groups, or false for none.
func (p Provider) RoleOf(groups []string) (access.Role, bool) {
	inAny := func(mapped []string) bool {
		return slices.ContainsFunc(groups, func(group string) bool { return slices.Contains(mapped, group) })
	}
	switch {
	case inAny(p.AdminGroups):
		return access.Admin, true
	case inAny(p.ReadOnlyGroups):
		return access.ReadOnly, true
	default:
		return "", false
	}
}

func (p Provider) sameClient(issuer, clientID string) bool {
	return p.Issuer == issuer && p.ClientID == clientID
}

// Session is one login of one person. It holds their groups instead of a role,
// so that a new mapping applies to it at once.
type Session struct {
	ID string `json:"id"`
	// Issuer and Subject together are the person's stable identity. A name or
	// an email address can move to someone else.
	Issuer    string    `json:"issuer"`
	Subject   string    `json:"subject"`
	ClientID  string    `json:"client_id"`
	Groups    []string  `json:"groups"`
	ExpiresAt time.Time `json:"expires_at"`
	Hash      string    `json:"hash"`
}

// Identity is the owner of what the person creates.
func (s Session) Identity() owners.Owner { return owners.OfPerson(s.Issuer, s.Subject) }

// Reader is a Store without the means to change it.
type Reader interface {
	Provider() (Provider, error)
	Authenticate(value string, now time.Time) (Session, access.Role, bool)
}

// ProviderID is the ID of the only identity provider there is.
const ProviderID = "identity-provider"

// Store is safe for concurrent use.
type Store struct {
	mu       sync.RWMutex
	provider *Provider
	sessions map[string]Session // by hash
}

func NewStore() *Store { return &Store{sessions: map[string]Session{}} }

func (s *Store) Provider() (Provider, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.provider == nil {
		return Provider{}, errNoProvider()
	}
	return *s.provider, nil
}

func errNoProvider() error {
	return problem.New(problem.NotFound, "", "no identity provider is set")
}

// Authenticate finds the session with this value, unless it has expired. The role
// is empty if the person's groups no longer have one.
func (s *Store) Authenticate(value string, now time.Time) (Session, access.Role, bool) {
	hash := access.Hash(value)
	s.mu.RLock()
	defer s.mu.RUnlock()
	found, ok := s.sessions[hash]
	if !ok || !now.Before(found.ExpiresAt) {
		return Session{}, "", false
	}
	role, _ := s.provider.RoleOf(found.Groups)
	return found, role, true
}

// Session finds a session by its ID, also after it has expired.
func (s *Store) Session(id string) (Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, session := range s.sorted() {
		if session.ID == id {
			return session, nil
		}
	}
	return Session{}, problem.New(problem.NotFound, "", fmt.Sprintf("there is no session with the ID %q", id))
}

// Sessions returns every session, including those that have expired, in the
// order of their IDs.
func (s *Store) Sessions() []Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sorted()
}

func (s *Store) sorted() []Session {
	return slices.SortedFunc(maps.Values(s.sessions), byID)
}

// byID ends with the hash, because nothing refuses a second session with the same ID, and
// every node must have the same order.
func byID(a, b Session) int { return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Hash, b.Hash)) }

type Snapshot struct {
	Provider *Provider `json:"provider,omitempty"`
	Sessions []Session `json:"sessions,omitempty"`
}

func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Snapshot{s.provider, s.sorted()}
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces everything and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot, _ replicated.Others) (replace func(), err error) {
	restored := NewStore()
	if snapshot.Provider != nil {
		if _, err := restored.Apply(replicated.By(snapshot.Provider.Owner), Change{Operation: CreateProvider, Provider: snapshot.Provider}); err != nil {
			return nil, fmt.Errorf("identity provider: %w", err)
		}
	}
	for _, session := range snapshot.Sessions {
		if err := restored.restoreSession(session); err != nil {
			return nil, fmt.Errorf("session %s: %w", session.ID, err)
		}
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.provider, s.sessions = restored.provider, restored.sessions
	}, nil
}
