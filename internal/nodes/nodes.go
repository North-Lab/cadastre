// Package nodes holds which nodes belong to the cluster, the tokens with which
// others can join it, and its certificate authority. It is part of the replicated
// state, so the same changes in the same order give the same on every node.
package nodes

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// AuthorityID is the ID of the certificate authority, because there is only one.
const AuthorityID = "cluster-ca"

// Node is one node of the cluster.
type Node struct {
	ID string `json:"id"`
	// Number is another one each time that a node joins, so a node that joins
	// again with the same ID is not taken for the one that was removed.
	Number   uint64    `json:"number"`
	JoinedAt time.Time `json:"joined_at"`
	// Reads is what the node said last. It is zero for a node that has said nothing, which
	// no version since format 1 does.
	Reads Reads `json:"reads,omitzero"`
}

// Authority signs the certificates with which nodes know each other.
type Authority struct {
	// Certificate is in DER.
	Certificate []byte `json:"certificate"`
	SealedKey   string `json:"sealed_key"`
}

func (a Authority) isZero() bool { return len(a.Certificate) == 0 && a.SealedKey == "" }

// Roster says which nodes belong to the cluster, and what proves that a node is one.
type Roster struct {
	Authority Authority `json:"authority"`
	Nodes     []Node    `json:"nodes"`
	// Revision increases with each node that joins or is removed. It is the
	// highest number that a node of this roster can have.
	Revision uint64 `json:"revision"`
}

func (r Roster) IsZero() bool { return r.Authority.isZero() }

// Numbered finds a node by its number.
func (r Roster) Numbered(number uint64) (Node, bool) {
	i := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Number == number })
	if i < 0 {
		return Node{}, false
	}
	return r.Nodes[i], true
}

// Named finds a node by its ID.
func (r Roster) Named(id string) (Node, bool) {
	i := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.ID == id })
	if i < 0 {
		return Node{}, false
	}
	return r.Nodes[i], true
}

// JoinToken lets one node join. Only the hash of its value is kept.
type JoinToken struct {
	ID        string    `json:"id"`
	Hash      string    `json:"hash,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// tokenPrefix lets secret scanners find a leaked token, so it cannot change.
const tokenPrefix = "cadastre_join_"

const (
	secretLength      = 26
	fingerprintLength = 52
)

var encoding = base32.StdEncoding.WithPadding(base32.NoPadding)

var tokenForm = regexp.MustCompile(fmt.Sprintf(`^%s[A-Z2-7]{%d}_[A-Z2-7]{%d}$`, tokenPrefix, secretLength, fingerprintLength))

// NewTokenValue returns a new secret with 130 random bits. It names the authority
// too, so that a node can tell the right cluster before it sends the secret.
func NewTokenValue(authority []byte) string {
	return tokenPrefix + rand.Text() + "_" + Fingerprint(authority)
}

// Fingerprint names a certificate, which is in DER.
func Fingerprint(certificate []byte) string {
	sum := sha256.Sum256(certificate)
	return encoding.EncodeToString(sum[:])
}

// FingerprintIn returns which authority a token's value names.
func FingerprintIn(value string) (string, error) {
	if !tokenForm.MatchString(value) {
		return "", errors.New("this is not a join token")
	}
	return value[len(value)-fingerprintLength:], nil
}

var nodeID = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$`)

func CheckID(id string) error {
	if !nodeID.MatchString(id) {
		return fmt.Errorf("%q must be 1 to 63 letters, digits, dots, hyphens or underscores, with a letter or digit at each end", id)
	}
	return nil
}

// Store is safe for concurrent use.
type Store struct {
	mu     sync.RWMutex
	roster Roster
	tokens []JoinToken
	format Format
}

func NewStore() *Store { return &Store{format: First} }

func (s *Store) Roster() Roster {
	s.mu.RLock()
	defer s.mu.RUnlock()
	roster := s.roster
	roster.Nodes = slices.Clone(roster.Nodes)
	return roster
}

// JoinTokens leaves out those that have expired, which the next change removes.
func (s *Store) JoinTokens(now time.Time) []JoinToken {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return unexpired(s.tokens, now)
}

func unexpired(tokens []JoinToken, now time.Time) []JoinToken {
	return slices.DeleteFunc(slices.Clone(tokens), func(t JoinToken) bool { return !now.Before(t.ExpiresAt) })
}

var errNoToken = problem.New(problem.NotFound, "", "the join token is unknown, was used or has expired")

// UsableToken finds the token with this value, unless it has expired.
func (s *Store) UsableToken(value string, now time.Time) (JoinToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i, err := s.usable(access.Hash(value), now)
	if err != nil {
		return JoinToken{}, err
	}
	return s.tokens[i], nil
}

func (s *Store) usable(hash string, now time.Time) (int, error) {
	i := slices.IndexFunc(s.tokens, func(t JoinToken) bool { return t.Hash == hash && now.Before(t.ExpiresAt) })
	if i < 0 {
		return 0, errNoToken
	}
	return i, nil
}

// TokenWithHash finds a token, also one that has expired.
func (s *Store) TokenWithHash(hash string) (JoinToken, bool) {
	return s.token(func(t JoinToken) bool { return t.Hash == hash })
}

// Token finds a token by its ID, also one that has expired.
func (s *Store) Token(id string) (JoinToken, bool) {
	return s.token(func(t JoinToken) bool { return t.ID == id })
}

func (s *Store) token(is func(JoinToken) bool) (JoinToken, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i := slices.IndexFunc(s.tokens, is)
	if i < 0 {
		return JoinToken{}, false
	}
	return s.tokens[i], true
}

type Snapshot struct {
	Roster Roster      `json:"roster"`
	Tokens []JoinToken `json:"join_tokens,omitempty"`
}

// IsZero is for omitzero: a cluster that never had a join token has no field for it.
func (s Snapshot) IsZero() bool { return s.Roster.IsZero() }

func (s *Store) Snapshot() Snapshot {
	roster := s.Roster()
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Snapshot{roster, slices.Clone(s.tokens)}
}

// PrepareRestore reads a snapshot and changes nothing. The function it returns replaces
// everything and cannot fail. The Format is another part of the same snapshot.
func (s *Store) PrepareRestore(snapshot Snapshot, others replicated.Others) (replace func(), err error) {
	if err := snapshot.check(); err != nil {
		return nil, err
	}
	format, err := replicated.Other[Format](others, FormatName)
	if err != nil {
		return nil, fmt.Errorf("the nodes: %w", err)
	}
	format = cmp.Or(format, First)
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.roster, s.tokens, s.format = snapshot.Roster, snapshot.Tokens, format
	}, nil
}

func (s Snapshot) check() error {
	if s.Roster.IsZero() {
		if len(s.Roster.Nodes) > 0 || len(s.Tokens) > 0 {
			return errors.New("the cluster has nodes or join tokens but no certificate authority")
		}
		return nil
	}
	if err := s.Roster.Authority.check(); err != nil {
		return err
	}
	for _, node := range s.Roster.Nodes {
		if err := CheckID(node.ID); err != nil {
			return fmt.Errorf("a node: %w", err)
		}
		if node.Number == 0 || node.Number > s.Roster.Revision {
			return fmt.Errorf("the node %q has the number %d", node.ID, node.Number)
		}
	}
	for _, token := range s.Tokens {
		if err := token.check(); err != nil {
			return err
		}
	}
	return nil
}

func byID(a, b Node) int { return cmp.Or(strings.Compare(a.ID, b.ID), cmp.Compare(a.Number, b.Number)) }
