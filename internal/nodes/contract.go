package nodes

import (
	"fmt"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// FormatName is the name of the Format in a snapshot, where it stands apart from the
// nodes so that any version finds it.
const FormatName = "format"

// Name is the name of this store.
const Name = "nodes"

func (c Change) Action() string { return string(c.Operation) }

func (s *Store) Kinds() []audit.Kind {
	return []audit.Kind{audit.Node, audit.JoinToken, audit.ClusterCA, audit.Format}
}

func nodeObject(n Node) audit.Object { return audit.Object{Kind: audit.Node, ID: n.ID} }

func tokenObject(t JoinToken) audit.Object { return audit.Object{Kind: audit.JoinToken, ID: t.ID} }

var (
	formatObject    = audit.Object{Kind: audit.Format, ID: "format"}
	authorityObject = audit.Object{Kind: audit.ClusterCA, ID: AuthorityID}
)

func (s *Store) Touches(change Change, _ time.Time) (replicated.Touched, error) {
	if err := change.Check(); err != nil {
		return replicated.Touched{}, err
	}
	var touched []audit.Object
	switch change.Operation {
	case CreateAuthority:
		touched = []audit.Object{authorityObject, nodeObject(*change.Node)}
	case CreateJoinToken, DeleteJoinToken:
		touched = []audit.Object{tokenObject(*change.Token)}
	case JoinNode:
		token, _ := s.TokenWithHash(change.Token.Hash)
		touched = []audit.Object{nodeObject(*change.Node), tokenObject(token)}
	case RemoveNode, SayVersion:
		touched = []audit.Object{nodeObject(*change.Node)}
	case StartFormat:
		touched = []audit.Object{formatObject}
	default:
		return replicated.Touched{}, replicated.UnknownOperation(change)
	}
	return replicated.Touched{Objects: touched}, nil
}

func (s *Store) Held(object audit.Object) (replicated.Held, error) {
	switch object.Kind {
	case audit.Node:
		node, ok := s.Roster().Named(object.ID)
		if !ok {
			return replicated.Held{}, NotFound(object.ID)
		}
		return replicated.Held{Name: node.ID, Value: nodeValue{node.ID, node.JoinedAt, node.Reads.Version, node.Reads.Format}}, nil
	case audit.JoinToken:
		token, ok := s.Token(object.ID)
		if !ok {
			return replicated.Held{}, tokenNotFound(object.ID)
		}
		secret := token.Hash
		token.Hash = ""
		return replicated.Held{Value: token, Secret: secret}, nil
	case audit.ClusterCA:
		authority := s.Roster().Authority
		if authority.SealedKey == "" {
			return replicated.Held{}, problem.New(problem.NotFound, "", "the cluster has no certificate authority yet")
		}
		return replicated.Held{Value: authorityValue{object.ID, Fingerprint(authority.Certificate)}, Secret: authority.SealedKey}, nil
	case audit.Format:
		return replicated.Held{Value: formatValue{object.ID, s.Format()}}, nil
	default:
		return replicated.Held{}, replicated.UnknownKind(object)
	}
}

func tokenNotFound(id string) error {
	return problem.New(problem.NotFound, "", fmt.Sprintf("there is no join token with the ID %q", id))
}

type nodeValue struct {
	ID       string    `json:"id"`
	JoinedAt time.Time `json:"joined_at"`
	Version  string    `json:"version,omitempty"`
	Reads    int       `json:"reads_format,omitempty"`
}

type formatValue struct {
	ID string `json:"id"`
	Format
}

type authorityValue struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}

// OwnedBy is empty, because nothing here has an owner.
func (s *Store) OwnedBy(owners.Owner) []audit.Object { return nil }

func (s *Store) RenameOwner(_, _ owners.Owner) {}
