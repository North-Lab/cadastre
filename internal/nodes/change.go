package nodes

import (
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/North-Lab/cadastre/internal/problem"
)

type Operation string

const (
	// CreateAuthority also makes the node that runs the cluster alone its first one.
	CreateAuthority Operation = "create-cluster-ca"
	CreateJoinToken Operation = "create-join-token"
	DeleteJoinToken Operation = "delete-join-token"
	// JoinNode uses up the token.
	JoinNode   Operation = "join-node"
	RemoveNode Operation = "remove-node"
	// SayVersion is what a node says about its version when it starts.
	SayVersion Operation = "say-version"
	// StartFormat makes the cluster use the next format, if every node can read that.
	StartFormat Operation = "start-format"
)

// Change is one change to the nodes. It is stored in the Raft log, so a node must
// be able to read what an older version wrote. The forms of JoinNode, SayVersion and
// StartFormat can never change, because a node of any version must be able to read them.
type Change struct {
	Operation Operation  `json:"operation"`
	Authority *Authority `json:"authority,omitempty"`
	Node      *Node      `json:"node,omitempty"`
	Token     *JoinToken `json:"join_token,omitempty"`
	Format    *Format    `json:"format,omitempty"`
	// Term is the only one in which a removal counts, because the checks before it say
	// nothing about what another leader did since. It is 0 in entries from before there was
	// this rule, which always count.
	Term uint64 `json:"term,omitempty"`
}

func (a Authority) check() error {
	if a.SealedKey == "" {
		return errors.New("the certificate authority has no key")
	}
	if _, err := x509.ParseCertificate(a.Certificate); err != nil {
		return fmt.Errorf("the certificate authority: %w", err)
	}
	return nil
}

func (t JoinToken) check() error {
	if t.ID == "" || t.Hash == "" || t.ExpiresAt.IsZero() {
		return errors.New("the join token has no ID, no hash or no expiry")
	}
	return nil
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	switch c.Operation {
	case CreateAuthority:
		if c.Authority == nil || c.Node == nil {
			return fmt.Errorf("the change %q has no authority or no node", c.Operation)
		}
		return errors.Join(c.Authority.check(), CheckID(c.Node.ID))
	case CreateJoinToken:
		if c.Token == nil {
			return fmt.Errorf("the change %q has no join token", c.Operation)
		}
		return c.Token.check()
	case DeleteJoinToken:
		if c.Token == nil {
			return fmt.Errorf("the change %q has no join token", c.Operation)
		}
		return nil
	case JoinNode:
		if c.Node == nil || c.Token == nil || c.Token.Hash == "" {
			return fmt.Errorf("the change %q has no node or no join token", c.Operation)
		}
		return CheckID(c.Node.ID)
	case RemoveNode:
		if c.Node == nil {
			return fmt.Errorf("the change %q has no node", c.Operation)
		}
		return nil
	case SayVersion:
		if c.Node == nil || c.Node.Number == 0 || c.Node.Reads.Format < 1 || c.Node.Reads.Count == 0 {
			return fmt.Errorf("the change %q has no node, or does not say what that can read", c.Operation)
		}
		return CheckID(c.Node.ID)
	case StartFormat:
		if c.Format == nil || c.Format.Number < 2 {
			return fmt.Errorf("the change %q has no format that can start", c.Operation)
		}
		return nil
	default:
		return unknownChange(c.Operation)
	}
}

func unknownChange(o Operation) error { return fmt.Errorf("unknown change %q", o) }

// Apply makes a change, or refuses it and changes nothing. The term is that of its entry
// in the log, and the time is that of the change. A refusal is a *problem.Problem, and any
// other error means that this version cannot read the change.
func (s *Store) Apply(c Change, term uint64, now time.Time) (Change, error) {
	if err := c.Check(); err != nil {
		return Change{}, err
	}
	if c.Term != 0 && c.Term != term {
		return Change{}, ErrOtherTerm
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = unexpired(s.tokens, now)
	applied := Change{Operation: c.Operation}
	switch c.Operation {
	case CreateAuthority:
		// Two requests for the first join token can both find no authority.
		if s.roster.IsZero() {
			s.roster.Authority = *c.Authority
			s.add(*c.Node, now)
		}
		return applied, nil
	case CreateJoinToken:
		if s.roster.IsZero() {
			return Change{}, problem.New(problem.Conflict, "", "the cluster has no certificate authority yet")
		}
		s.tokens = append(s.tokens, *c.Token)
		applied.Token = c.Token
		return applied, nil
	case DeleteJoinToken:
		i := slices.IndexFunc(s.tokens, func(t JoinToken) bool { return t.ID == c.Token.ID })
		if i < 0 {
			return Change{}, problem.New(problem.NotFound, "", fmt.Sprintf("there is no join token with the ID %q", c.Token.ID))
		}
		s.tokens = slices.Delete(s.tokens, i, i+1)
		return applied, nil
	case JoinNode:
		i, err := s.usable(c.Token.Hash, now)
		if err != nil {
			return Change{}, err
		}
		if _, taken := s.roster.Named(c.Node.ID); taken {
			return Change{}, AlreadyExists(c.Node.ID)
		}
		// Entries from before nodes said this are all from format 1.
		if c.Node.Reads != (Reads{}) || s.format.Number > 1 {
			if err := s.format.Check(c.Node.Reads.Format); err != nil {
				return Change{}, err
			}
		}
		s.tokens = slices.Delete(s.tokens, i, i+1)
		node := s.add(*c.Node, now)
		applied.Node = &node
		return applied, nil
	case RemoveNode:
		i := slices.IndexFunc(s.roster.Nodes, func(n Node) bool { return n.ID == c.Node.ID })
		if i < 0 {
			return Change{}, NotFound(c.Node.ID)
		}
		if len(s.roster.Nodes) == 1 {
			return Change{}, ErrOnlyNode
		}
		s.roster.Nodes = slices.Delete(slices.Clone(s.roster.Nodes), i, i+1)
		s.roster.Revision++
		return applied, nil
	case SayVersion:
		return applied, s.hear(*c.Node)
	case StartFormat:
		return applied, s.startFormat(*c.Format)
	default:
		return Change{}, unknownChange(c.Operation)
	}
}

// ErrOnlyNode refuses to remove the last node.
var ErrOnlyNode = problem.New(problem.Conflict, "", "it is the only node of the cluster")

// ErrOtherTerm refuses a change that is for an earlier term.
var ErrOtherTerm = problem.New(problem.Conflict, "", "another node has led the cluster since this change was checked")

// JoinedAgain refuses to remove a node that nobody asked to remove.
func JoinedAgain(id string) error {
	return problem.New(problem.Conflict, "", fmt.Sprintf("a node %q has joined that this node had not heard of when it was asked to remove the one with that ID; to remove the new one, ask again", id))
}

func NotFound(id string) error {
	return problem.New(problem.NotFound, "", fmt.Sprintf("there is no node with the ID %q", id))
}

func AlreadyExists(id string) error {
	return problem.New(problem.Conflict, "", fmt.Sprintf("the cluster already has a node %q; choose another node.id, or remove that node first", id))
}

func (s *Store) add(joining Node, now time.Time) Node {
	s.roster.Revision++
	node := Node{ID: joining.ID, Number: s.roster.Revision, JoinedAt: now, Reads: joining.Reads}
	s.roster.Nodes = append(slices.Clone(s.roster.Nodes), node)
	slices.SortFunc(s.roster.Nodes, byID)
	return node
}
