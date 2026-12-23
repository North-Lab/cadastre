package settings

import (
	"fmt"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

const (
	// RFC 8767, section 5, suggests 1 to 3 days.
	defaultMaxStaleAge = 24 * 60 * 60
	// The RFC sees no use for more than a week.
	maxMaxStaleAge = 7 * 24 * 60 * 60
)

// StaleAnswers is how long answers may be used after their TTL has ended.
type StaleAnswers struct {
	// MaxAge is in seconds from the end of the TTL. 0 allows no stale answers.
	MaxAge uint32 `json:"max_age"`
	// Owner is zero while the default applies, which anyone may replace.
	Owner owners.Owner `json:"owner,omitzero"`
}

func (a StaleAnswers) ownedBy(owner owners.Owner) StaleAnswers {
	a.Owner = owner
	return a
}

// Check finds a maximum age that is too long.
func (a StaleAnswers) Check() error {
	if a.MaxAge > maxMaxStaleAge {
		return invalid("max_age", fmt.Errorf("%d seconds is more than %d, which is 7 days", a.MaxAge, maxMaxStaleAge))
	}
	return nil
}

func (s *Store) StaleAnswers() StaleAnswers {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.stale == nil {
		return StaleAnswers{MaxAge: defaultMaxStaleAge}
	}
	return *s.stale
}

func (s *Store) MaxStaleAge() time.Duration {
	return time.Duration(s.StaleAnswers().MaxAge) * time.Second
}

// createStaleAnswers refuses even the age that is already set, as
// createClientAccess does.
func (s *Store) createStaleAnswers(wanted StaleAnswers) (StaleAnswers, error) {
	if s.stale != nil {
		return StaleAnswers{}, problem.New(problem.Conflict, "", fmt.Sprintf("the setting for stale answers is already set and belongs to %s, so the default no longer applies", s.stale.Owner))
	}
	s.stale = &wanted
	return wanted, nil
}

func (s *Store) replaceStaleAnswers(writer owners.Owner, wanted StaleAnswers) (StaleAnswers, error) {
	if err := s.checkStaleAnswersWriter(writer); err != nil {
		return StaleAnswers{}, err
	}
	wanted = wanted.ownedBy(writer)
	s.stale = &wanted
	return wanted, nil
}

// checkStaleAnswersWriter lets anyone replace the default, which has no owner.
func (s *Store) checkStaleAnswersWriter(writer owners.Owner) error {
	if s.stale == nil {
		return nil
	}
	return s.stale.Owner.Check("the setting for stale answers", writer)
}

func (s *Store) takeOverStaleAnswers(writer owners.Owner) (StaleAnswers, error) {
	if s.stale == nil {
		return StaleAnswers{}, problem.New(problem.NotFound, "", "the setting for stale answers has its default, which belongs to nobody; set it to own it")
	}
	taken := s.stale.ownedBy(writer)
	s.stale = &taken
	return taken, nil
}
