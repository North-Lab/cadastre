package settings

import (
	"fmt"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

// AuditRetentionID is the ID of the only audit retention there is.
const AuditRetentionID = "audit-retention"

// The limits can be raised later but never lowered (ADR 0002). The history is
// in memory and in every snapshot, so it cannot grow without end.
const (
	maxAuditAgeDays = 3650
	maxAuditSizeMiB = 256
)

// AuditRetention is how much audit history the cluster keeps. The oldest
// entries go first when either limit is reached.
type AuditRetention struct {
	MaxAgeDays int `json:"max_age_days"`
	MaxSizeMiB int `json:"max_size_mib"`
	// Owner is zero while the defaults apply, which anyone may replace.
	Owner owners.Owner `json:"owner,omitzero"`
}

func defaultAuditRetention() AuditRetention { return AuditRetention{MaxAgeDays: 90, MaxSizeMiB: 32} }

func (r AuditRetention) MaxAge() time.Duration { return time.Duration(r.MaxAgeDays) * 24 * time.Hour }

// MaxSize is in bytes.
func (r AuditRetention) MaxSize() int { return r.MaxSizeMiB << 20 }

// Check finds a limit that is out of range.
func (r AuditRetention) Check() error {
	if r.MaxAgeDays < 1 || r.MaxAgeDays > maxAuditAgeDays {
		return invalid("max_age_days", fmt.Errorf("%d is not a number of days from 1 to %d", r.MaxAgeDays, maxAuditAgeDays))
	}
	if r.MaxSizeMiB < 1 || r.MaxSizeMiB > maxAuditSizeMiB {
		return invalid("max_size_mib", fmt.Errorf("%d is not a size from 1 to %d MiB", r.MaxSizeMiB, maxAuditSizeMiB))
	}
	return nil
}

func (r AuditRetention) ownedBy(owner owners.Owner) AuditRetention {
	r.Owner = owner
	return r
}

func (s *Store) AuditRetention() AuditRetention {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.retention == nil {
		return defaultAuditRetention()
	}
	return *s.retention
}

// createAuditRetention refuses even the limits that are already set, for the
// same reason as createClientAccess.
func (s *Store) createAuditRetention(wanted AuditRetention) (AuditRetention, error) {
	if s.retention != nil {
		return AuditRetention{}, problem.New(problem.Conflict, "", fmt.Sprintf("audit retention is already set and belongs to %s, so the defaults no longer apply", s.retention.Owner))
	}
	return s.setAuditRetention(wanted)
}

func (s *Store) replaceAuditRetention(wanted AuditRetention) (AuditRetention, error) {
	if err := s.checkAuditRetentionWriter(wanted.Owner); err != nil {
		return AuditRetention{}, err
	}
	return s.setAuditRetention(wanted)
}

func (s *Store) setAuditRetention(wanted AuditRetention) (AuditRetention, error) {
	if err := wanted.Check(); err != nil {
		return AuditRetention{}, err
	}
	s.retention = &wanted
	return wanted, nil
}

func (s *Store) takeOverAuditRetention(writer owners.Owner) (AuditRetention, error) {
	if s.retention == nil {
		return AuditRetention{}, problem.New(problem.NotFound, "", "audit retention has its defaults, which belong to nobody; set it to own it")
	}
	return s.setAuditRetention(s.retention.ownedBy(writer))
}

func (s *Store) resetAuditRetention(writer owners.Owner) error {
	if err := s.checkAuditRetentionWriter(writer); err != nil {
		return err
	}
	s.retention = nil
	return nil
}

// checkAuditRetentionWriter lets anyone replace the defaults, which have no owner.
func (s *Store) checkAuditRetentionWriter(writer owners.Owner) error {
	if s.retention == nil {
		return nil
	}
	return s.retention.Owner.Check("audit retention", writer)
}
