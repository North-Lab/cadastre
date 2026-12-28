package tokens

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

const maxNameLength = 100

type Operation string

const (
	CreateToken   Operation = "create-token"
	ReplaceToken  Operation = "replace-token"
	DeleteToken   Operation = "delete-token"
	TakeOverToken Operation = "take-over-token"
)

// Change is one change to the tokens. It is stored in the Raft log, so a node
// must be able to read what an older version wrote. The writer chooses the ID
// and the value of a new token, and only the value's hash is in the change.
type Change struct {
	Operation Operation `json:"operation"`
	Token     *Token    `json:"token,omitempty"`
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	if err := c.checkForm(); err != nil || c.Operation == DeleteToken || c.Operation == TakeOverToken {
		return err
	}
	return c.Token.Check()
}

// Check finds the mistakes that do not depend on what else exists. An expiry
// in the past is not one, because every token has it in the end.
func (t Token) Check() error {
	_, err := parse(t)
	return err
}

// CheckExpiry refuses an expiry that has passed. A new or changed expiry must
// pass it, and an old one need not.
func CheckExpiry(expiresAt string, now time.Time) error {
	expiry, err := parseExpiry(expiresAt)
	if err != nil {
		return err
	}
	if !now.Before(expiry) {
		return problem.New(problem.Invalid, "expires_at", fmt.Sprintf("%s has passed", expiresAt))
	}
	return nil
}

// time.Parse takes more than RFC 3339 allows, and a later Go might not. A node
// must always be able to load what it accepted before.
var rfc3339 = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)$`)

func parseExpiry(text string) (time.Time, error) {
	expiry, err := time.Parse(time.RFC3339, text)
	if err != nil || !rfc3339.MatchString(text) {
		return time.Time{}, problem.New(problem.Invalid, "expires_at", fmt.Sprintf("%q is not a time in RFC 3339 form, such as 2027-01-31T00:00:00Z", text))
	}
	return expiry, nil
}

func parse(t Token) (*token, error) {
	invalid := func(field, reason string) (*token, error) {
		return nil, problem.New(problem.Invalid, field, reason)
	}
	switch {
	case t.Name == "":
		return invalid("name", "a token needs a name")
	case utf8.RuneCountInString(t.Name) > maxNameLength:
		return invalid("name", fmt.Sprintf("the name is longer than %d characters", maxNameLength))
	case strings.ContainsFunc(t.Name, func(r rune) bool { return !unicode.IsPrint(r) }):
		return invalid("name", "the name has a character that cannot be printed")
	case strings.TrimSpace(t.Name) != t.Name:
		return invalid("name", "the name starts or ends with a space")
	case t.Role != access.Admin && t.Role != access.ReadOnly:
		return invalid("role", fmt.Sprintf("the role is %q, and must be %s or %s", t.Role, access.Admin, access.ReadOnly))
	}
	expiry, err := parseExpiry(t.ExpiresAt)
	if err != nil {
		return nil, err
	}
	return &token{t, expiry}, nil
}

func (c Change) checkForm() error {
	switch c.Operation {
	case CreateToken, ReplaceToken, DeleteToken, TakeOverToken:
	default:
		return unknownChange(c.Operation)
	}
	if c.Token == nil {
		return fmt.Errorf("the change %q has no token", c.Operation)
	}
	if c.Operation == CreateToken && c.Token.Hash == "" {
		return errors.New("the new token has no hash")
	}
	return nil
}

func unknownChange(o Operation) error { return fmt.Errorf("unknown change %q", o) }

// Apply makes a writer's change, or refuses it and changes nothing. It returns the
// change with the token as it is now stored, or no token after a deletion. A
// refusal is a *problem.Problem, and any other error means that this version
// cannot read the change.
//
// Whoever wrote the change checked it, so one that fails its Check has something
// that only another version knows, such as a new role.
func (s *Store) Apply(from replicated.Entry, c Change) (Change, error) {
	writer := from.Writer
	if err := c.Check(); err != nil {
		// Only the text, because wrapping a *problem.Problem would make this a refusal.
		return Change{}, errors.New(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ofToken := func(t Token, err error) (Change, error) { return Change{Operation: c.Operation, Token: &t}, err }
	switch c.Operation {
	case CreateToken:
		return ofToken(s.create(c.Token.ownedBy(writer)))
	case ReplaceToken:
		return ofToken(s.replace(writer, *c.Token))
	case TakeOverToken:
		return ofToken(s.takeOver(writer, c.Token.ID))
	case DeleteToken:
		return Change{Operation: c.Operation}, s.delete(writer, c.Token.ID)
	default:
		return Change{}, unknownChange(c.Operation)
	}
}

func (t Token) ownedBy(owner owners.Owner) Token {
	t.Owner = owner
	return t
}

// create also refuses to repeat a creation, because the value of the token
// that exists cannot be shown again.
func (s *Store) create(wanted Token) (Token, error) {
	created, err := parse(wanted)
	if err != nil {
		return Token{}, err
	}
	if err := s.checkNameIsFree(created); err != nil {
		return Token{}, err
	}
	if _, taken := s.byID[wanted.ID]; taken {
		return Token{}, problem.New(problem.Conflict, "", fmt.Sprintf("the ID %q is taken", wanted.ID))
	}
	if _, taken := s.byHash[wanted.Hash]; taken {
		return Token{}, problem.New(problem.Conflict, "", "another token has the same value")
	}
	s.byID[created.ID], s.byHash[created.Hash] = created, created
	return created.Token, nil
}

func (s *Store) replace(writer owners.Owner, wanted Token) (Token, error) {
	existing, err := s.token(wanted.ID)
	if err != nil {
		return Token{}, err
	}
	if err := existing.checkWriter(writer); err != nil {
		return Token{}, err
	}
	wanted.Hash, wanted.Owner = existing.Hash, existing.Owner
	replaced, err := parse(wanted)
	if err != nil {
		return Token{}, err
	}
	if err := s.checkNameIsFree(replaced); err != nil {
		return Token{}, err
	}
	before := existing.Identity()
	*existing = *replaced
	// The token can own itself, and the writer gets it with its new owner.
	s.renameOwner(before, existing.Identity())
	return existing.Token, nil
}

func (s *Store) takeOver(writer owners.Owner, id string) (Token, error) {
	existing, err := s.token(id)
	if err != nil {
		return Token{}, err
	}
	existing.Owner = writer
	return existing.Token, nil
}

func (s *Store) RenameOwner(from, to owners.Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renameOwner(from, to)
}

func (s *Store) renameOwner(from, to owners.Owner) {
	for _, t := range s.byID {
		if t.Owner == from {
			t.Owner = to
		}
	}
}

func (t *token) checkWriter(writer owners.Owner) error { return t.Owner.Check("the token", writer) }

func (s *Store) checkNameIsFree(wanted *token) error {
	if existing := s.named(wanted.Name); existing != nil && existing.ID != wanted.ID {
		return problem.New(problem.Conflict, "name", fmt.Sprintf("a token with the name %q already exists, with the ID %q, and belongs to %s", existing.Name, existing.ID, existing.Owner))
	}
	return nil
}

func (s *Store) delete(writer owners.Owner, id string) error {
	existing, err := s.token(id)
	if err != nil {
		return err
	}
	if err := existing.checkWriter(writer); err != nil {
		return err
	}
	delete(s.byID, id)
	delete(s.byHash, existing.Hash)
	return nil
}
