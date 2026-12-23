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
	"github.com/North-Lab/cadastre/internal/problem"
)

const maxNameLength = 100

type Operation string

const (
	CreateToken  Operation = "create-token"
	ReplaceToken Operation = "replace-token"
	DeleteToken  Operation = "delete-token"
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
	if err := c.checkForm(); err != nil || c.Operation == DeleteToken {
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
	case CreateToken, ReplaceToken, DeleteToken:
	default:
		return fmt.Errorf("unknown change %q", c.Operation)
	}
	if c.Token == nil {
		return fmt.Errorf("the change %q has no token", c.Operation)
	}
	if c.Operation == CreateToken && c.Token.Hash == "" {
		return errors.New("the new token has no hash")
	}
	return nil
}

// Apply makes a change, or refuses it and changes nothing. It returns the
// change with the token as it is now stored, or no token after a deletion. A
// refusal is a *problem.Problem, and any other error means that this version
// cannot read the change.
func (s *Store) Apply(c Change) (Change, error) {
	if err := c.checkForm(); err != nil {
		return Change{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Operation == DeleteToken {
		return Change{Operation: c.Operation}, s.delete(c.Token.ID)
	}
	change := s.create
	if c.Operation == ReplaceToken {
		change = s.replace
	}
	stored, err := change(*c.Token)
	return Change{Operation: c.Operation, Token: &stored}, err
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

func (s *Store) replace(wanted Token) (Token, error) {
	existing, err := s.token(wanted.ID)
	if err != nil {
		return Token{}, err
	}
	wanted.Hash = existing.Hash
	replaced, err := parse(wanted)
	if err != nil {
		return Token{}, err
	}
	if err := s.checkNameIsFree(replaced); err != nil {
		return Token{}, err
	}
	*existing = *replaced
	return existing.Token, nil
}

func (s *Store) checkNameIsFree(wanted *token) error {
	if existing := s.named(wanted.Name); existing != nil && existing.ID != wanted.ID {
		return problem.New(problem.Conflict, "name", fmt.Sprintf("a token with the name %q already exists, with the ID %q", existing.Name, existing.ID))
	}
	return nil
}

func (s *Store) delete(id string) error {
	existing, err := s.token(id)
	if err != nil {
		return err
	}
	delete(s.byID, id)
	delete(s.byHash, existing.Hash)
	return nil
}
