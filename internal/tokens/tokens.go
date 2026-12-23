// Package tokens holds the API tokens. It is part of the replicated state, so
// the same changes in the same order give the same tokens on every node.
package tokens

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

type Role string

const (
	Admin    Role = "admin"
	ReadOnly Role = "read-only"
)

// valuePrefix lets secret scanners find a leaked token, so it cannot change.
const valuePrefix = "cadastre_"

// NewValue returns a new secret with 130 random bits.
func NewValue() string { return valuePrefix + rand.Text() }

// Hash needs no salt and no slow function, because nobody can guess a value
// that NewValue made.
func Hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Token is a token as it was written, with the hash of its value and its owner.
type Token struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Role      Role         `json:"role"`
	ExpiresAt string       `json:"expires_at"`
	Hash      string       `json:"hash,omitempty"`
	Owner     owners.Owner `json:"owner,omitzero"`
}

// Identity is the owner of what the token creates. It is the name and not the
// ID, so that a new token of the same name owns what the old one made (ADR 0013).
func (t Token) Identity() owners.Owner { return owners.Owner{Kind: owners.APIToken, Name: t.Name} }

// Reader is a Store without the means to change it.
type Reader interface {
	Tokens() []Token
	Token(id string) (Token, error)
	Authenticate(value string, now time.Time) (Token, bool)
}

// Store is safe for concurrent use.
type Store struct {
	mu     sync.RWMutex
	byID   map[string]*token
	byHash map[string]*token
}

type token struct {
	Token
	expiry time.Time
}

func NewStore() *Store {
	return &Store{byID: map[string]*token{}, byHash: map[string]*token{}}
}

// Authenticate finds the token with this value, unless it has expired.
func (s *Store) Authenticate(value string, now time.Time) (Token, bool) {
	hash := Hash(value)
	s.mu.RLock()
	defer s.mu.RUnlock()
	found, ok := s.byHash[hash]
	if !ok || !now.Before(found.expiry) {
		return Token{}, false
	}
	return found.Token, true
}

// Tokens returns every token, including those that have expired.
func (s *Store) Tokens() []Token {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := make([]Token, 0, len(s.byID))
	for _, t := range s.byID {
		list = append(list, t.Token)
	}
	slices.SortFunc(list, func(a, b Token) int { return cmp.Compare(a.Name, b.Name) })
	return list
}

func (s *Store) Token(id string) (Token, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	found, err := s.token(id)
	if err != nil {
		return Token{}, err
	}
	return found.Token, nil
}

func (s *Store) token(id string) (*token, error) {
	found, ok := s.byID[id]
	if !ok {
		return nil, problem.New(problem.NotFound, "", fmt.Sprintf("there is no token with the ID %q", id))
	}
	return found, nil
}

func (s *Store) named(name string) *token {
	for _, t := range s.byID {
		if t.Name == name {
			return t
		}
	}
	return nil
}

type Snapshot []Token

func (s *Store) Snapshot() Snapshot {
	snapshot := Snapshot(s.Tokens())
	slices.SortFunc(snapshot, func(a, b Token) int { return strings.Compare(a.ID, b.ID) })
	return snapshot
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns
// replaces every token and cannot fail.
func (s *Store) PrepareRestore(snapshot Snapshot) (replace func(), err error) {
	restored := NewStore()
	for _, from := range snapshot {
		if _, err := restored.Apply(from.Owner, Change{Operation: CreateToken, Token: &from}); err != nil {
			return nil, fmt.Errorf("token %s: %w", from.ID, err)
		}
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.byID, s.byHash = restored.byID, restored.byHash
	}, nil
}
