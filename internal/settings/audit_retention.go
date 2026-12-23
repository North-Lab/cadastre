package settings

import (
	"fmt"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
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

// Every node removes entries by these defaults, so other ones need a change in
// the log that all nodes can read (ADR 0016).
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

func (s *Store) AuditRetention() AuditRetention {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retention.get()
}

func (r AuditRetention) owner() owners.Owner { return r.Owner }

func (r AuditRetention) ownedBy(owner owners.Owner) AuditRetention {
	r.Owner = owner
	return r
}
