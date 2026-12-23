package identity

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

// sessionsPerPerson limits what one person can add to the replicated state.
// Nodes of different versions must drop the same sessions, so another number
// has to come with the change instead of from here.
const sessionsPerPerson = 10

type Operation string

const (
	CreateProvider   Operation = "create-provider"
	ReplaceProvider  Operation = "replace-provider"
	DeleteProvider   Operation = "delete-provider"
	TakeOverProvider Operation = "take-over-provider"
	CreateSession    Operation = "create-session"
	DeleteSession    Operation = "delete-session"
)

// Change is one change to the provider or the sessions. It is stored in the
// Raft log, so a node must be able to read what an older version wrote.
type Change struct {
	Operation Operation `json:"operation"`
	Provider  *Provider `json:"provider,omitempty"`
	Session   *Session  `json:"session,omitempty"`
	// At is when a session was created. Sessions that expired before it are
	// forgotten, and the nodes must agree on which those are.
	At time.Time `json:"at,omitzero"`
}

// Check finds the mistakes that do not depend on what the store holds.
func (c Change) Check() error {
	if err := c.checkForm(); err != nil {
		return err
	}
	if c.Operation == CreateProvider || c.Operation == ReplaceProvider {
		return c.Provider.Check()
	}
	return nil
}

func (c Change) checkForm() error {
	switch c.Operation {
	case CreateProvider, ReplaceProvider:
		if c.Provider == nil {
			return fmt.Errorf("the change %q has no provider", c.Operation)
		}
	case CreateSession, DeleteSession:
		if c.Session == nil || c.Session.Hash == "" {
			return fmt.Errorf("the change %q has no session with a hash", c.Operation)
		}
	case DeleteProvider, TakeOverProvider:
	default:
		return unknownChange(c.Operation)
	}
	return nil
}

func unknownChange(o Operation) error { return fmt.Errorf("unknown change %q", o) }

// Check finds the mistakes that do not need the provider's answer.
func (p Provider) Check() error {
	if err := checkIssuer(p.Issuer); err != nil {
		return problem.New(problem.Invalid, "issuer", err.Error())
	}
	if err := checkText("client ID", p.ClientID); err != nil {
		return problem.New(problem.Invalid, "client_id", err.Error())
	}
	if len(p.AdminGroups)+len(p.ReadOnlyGroups) == 0 {
		return problem.New(problem.Invalid, "admin_groups", "admin_groups or read_only_groups needs a group, or nobody can log in")
	}
	seen := map[string]string{}
	for _, role := range []struct {
		field  string
		groups []string
	}{{"admin_groups", p.AdminGroups}, {"read_only_groups", p.ReadOnlyGroups}} {
		for i, group := range role.groups {
			err := checkText("group", group)
			if other, taken := seen[group]; err == nil && taken {
				err = fmt.Errorf("the group %q is already in %s", group, other)
			}
			if err != nil {
				return problem.New(problem.Invalid, fmt.Sprintf("%s[%d]", role.field, i), err.Error())
			}
			seen[group] = role.field
		}
	}
	return nil
}

// issuerForm is a fixed pattern, because what url.Parse accepts changes between
// Go releases. Every node must decide alike about a committed change, and must
// always be able to load what it accepted before.
var issuerForm = regexp.MustCompile(`^https://([A-Za-z0-9._-]+|\[[0-9A-Fa-f:.]+\])(:[0-9]{1,5})?(/([A-Za-z0-9._~!$&'()*+,;=:@/-]|%[0-9A-Fa-f]{2})*)?$`)

func checkIssuer(issuer string) error {
	if !issuerForm.MatchString(issuer) {
		return fmt.Errorf("%q is not an issuer: it must be an address such as https://id.example.com", issuer)
	}
	return nil
}

// checkText refuses control characters and not all that unicode.IsPrint does,
// because only the set of control characters is the same in every Go release.
func checkText(what, text string) error {
	switch {
	case text == "":
		return fmt.Errorf("the %s is empty", what)
	case strings.TrimSpace(text) != text:
		return fmt.Errorf("the %s %q starts or ends with a space", what, text)
	case strings.ContainsFunc(text, unicode.IsControl):
		return fmt.Errorf("the %s %q has a control character", what, text)
	}
	return nil
}

// Apply makes a writer's change, or refuses it and changes nothing. It returns the
// change with the provider or the session as it is now stored, or with neither
// after a deletion. A refusal is a *problem.Problem, and any other error means
// that this version cannot read the change.
//
// Whoever wrote the change checked it, so one that fails its Check has something
// that only another version knows, such as a new form of issuer.
func (s *Store) Apply(writer owners.Owner, c Change) (Change, error) {
	if err := c.Check(); err != nil {
		// Only the text, because wrapping a *problem.Problem would make this a refusal.
		return Change{}, errors.New(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ofProvider := func(p Provider, err error) (Change, error) {
		return Change{Operation: c.Operation, Provider: &p}, err
	}
	switch c.Operation {
	case CreateProvider:
		return ofProvider(s.createProvider(c.Provider.ownedBy(writer)))
	case ReplaceProvider:
		return ofProvider(s.replaceProvider(writer, *c.Provider))
	case TakeOverProvider:
		return ofProvider(s.takeOverProvider(writer))
	case DeleteProvider:
		return Change{Operation: c.Operation}, s.deleteProvider(writer)
	case CreateSession:
		return c, s.createSession(*c.Session, c.At)
	case DeleteSession:
		return Change{Operation: c.Operation}, s.deleteSession(c.Session.Hash)
	default:
		return Change{}, unknownChange(c.Operation)
	}
}

func (p Provider) ownedBy(owner owners.Owner) Provider {
	p.Owner = owner
	return p
}

// createProvider refuses even the settings that are already there, because the
// one provider has no ID that tells a writer whether it set them.
func (s *Store) createProvider(wanted Provider) (Provider, error) {
	if s.provider != nil {
		return Provider{}, problem.New(problem.Conflict, "", fmt.Sprintf("an identity provider is already set and belongs to %s, and there can be only one", s.provider.Owner))
	}
	s.provider = &wanted
	return wanted, nil
}

// replaceProvider ends every session if the issuer or the client changes. The
// same subject at another issuer is someone else.
func (s *Store) replaceProvider(writer owners.Owner, wanted Provider) (Provider, error) {
	if err := s.checkProviderWriter(writer); err != nil {
		return Provider{}, err
	}
	if !s.provider.sameClient(wanted.Issuer, wanted.ClientID) {
		clear(s.sessions)
	}
	wanted.Owner = s.provider.Owner
	s.provider = &wanted
	return wanted, nil
}

func (s *Store) deleteProvider(writer owners.Owner) error {
	if err := s.checkProviderWriter(writer); err != nil {
		return err
	}
	s.provider = nil
	clear(s.sessions)
	return nil
}

func (s *Store) takeOverProvider(writer owners.Owner) (Provider, error) {
	if s.provider == nil {
		return Provider{}, errNoProvider()
	}
	return s.setProviderOwner(writer), nil
}

func (s *Store) checkProviderWriter(writer owners.Owner) error {
	if s.provider == nil {
		return errNoProvider()
	}
	return s.provider.Owner.Check("the identity provider", writer)
}

// OwnedBy reports whether RenameOwner would change the provider, which is all
// that has an owner here.
func (s *Store) OwnedBy(owner owners.Owner) (provider bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.provider != nil && s.provider.Owner == owner
}

func (s *Store) RenameOwner(from, to owners.Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provider != nil && s.provider.Owner == from {
		s.setProviderOwner(to)
	}
}

// setProviderOwner replaces the provider instead of changing it, because a
// snapshot may still hold the old one.
func (s *Store) setProviderOwner(owner owners.Owner) Provider {
	owned := s.provider.ownedBy(owner)
	s.provider = &owned
	return owned
}

func (s *Store) createSession(wanted Session, at time.Time) error {
	if err := s.checkNewSession(wanted); err != nil {
		return err
	}
	maps.DeleteFunc(s.sessions, func(_ string, old Session) bool { return !at.Before(old.ExpiresAt) })
	s.dropOldest(wanted)
	s.addSession(wanted)
	return nil
}

// restoreSession ends no other session, because a snapshot has only those that every
// node still has, also if they have expired.
func (s *Store) restoreSession(saved Session) error {
	if err := (Change{Operation: CreateSession, Session: &saved}).Check(); err != nil {
		return err
	}
	if err := s.checkNewSession(saved); err != nil {
		return err
	}
	s.addSession(saved)
	return nil
}

// checkNewSession checks the provider again, because it can change between the
// check of someone's login and this.
func (s *Store) checkNewSession(wanted Session) error {
	if s.provider == nil || !s.provider.sameClient(wanted.Issuer, wanted.ClientID) {
		return problem.New(problem.Conflict, "", "the identity provider changed during the login")
	}
	if _, taken := s.sessions[wanted.Hash]; taken {
		return problem.New(problem.Conflict, "", "another session has the same value")
	}
	return nil
}

func (s *Store) addSession(session Session) {
	session.Groups = slices.Clone(session.Groups)
	s.sessions[session.Hash] = session
}

func (s *Store) deleteSession(hash string) error {
	if _, ok := s.sessions[hash]; !ok {
		return problem.New(problem.NotFound, "", "the session has already ended")
	}
	delete(s.sessions, hash)
	return nil
}

// dropOldest makes room for one more session of the same person.
func (s *Store) dropOldest(wanted Session) {
	var theirs []Session
	for _, session := range s.sessions {
		if session.Subject == wanted.Subject {
			theirs = append(theirs, session)
		}
	}
	slices.SortFunc(theirs, func(a, b Session) int {
		return cmp.Or(a.ExpiresAt.Compare(b.ExpiresAt), cmp.Compare(a.ID, b.ID))
	})
	for len(theirs) >= sessionsPerPerson {
		delete(s.sessions, theirs[0].Hash)
		theirs = theirs[1:]
	}
}
