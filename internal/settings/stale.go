package settings

import (
	"fmt"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
)

// StaleAnswersID is the ID of the only setting for stale answers there is.
const StaleAnswersID = "stale-answers"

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

func defaultStaleAnswers() StaleAnswers { return StaleAnswers{MaxAge: defaultMaxStaleAge} }

func (a StaleAnswers) owner() owners.Owner { return a.Owner }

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
	return s.stale.get()
}

func (s *Store) MaxStaleAge() time.Duration {
	return time.Duration(s.StaleAnswers().MaxAge) * time.Second
}
