package settings

import (
	"fmt"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
)

// SnapshotScheduleID is the ID of the only snapshot schedule there is.
const SnapshotScheduleID = "snapshot-schedule"

// The limits can be raised later but never lowered (ADR 0002).
const (
	maxSnapshotIntervalHours = 24 * 366
	maxSnapshotsKept         = 1000
)

// SnapshotSchedule is how often each node takes a snapshot by itself, and how many
// of those it keeps.
type SnapshotSchedule struct {
	// IntervalHours is 0 for no scheduled snapshots.
	IntervalHours int `json:"interval_hours"`
	Keep          int `json:"keep"`
	// Owner is zero while the defaults apply, which anyone may replace.
	Owner owners.Owner `json:"owner,omitzero"`
}

func defaultSnapshotSchedule() SnapshotSchedule { return SnapshotSchedule{IntervalHours: 24, Keep: 7} }

func (s SnapshotSchedule) Interval() time.Duration {
	return time.Duration(s.IntervalHours) * time.Hour
}

// Check finds a number that is out of range.
func (s SnapshotSchedule) Check() error {
	if s.IntervalHours < 0 || s.IntervalHours > maxSnapshotIntervalHours {
		return invalid("interval_hours", fmt.Errorf("%d is not a number of hours from 0 to %d", s.IntervalHours, maxSnapshotIntervalHours))
	}
	if s.Keep < 1 || s.Keep > maxSnapshotsKept {
		return invalid("keep", fmt.Errorf("%d is not a number of snapshots from 1 to %d", s.Keep, maxSnapshotsKept))
	}
	return nil
}

func (s *Store) SnapshotSchedule() SnapshotSchedule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.schedule.get()
}

func (s SnapshotSchedule) owner() owners.Owner { return s.Owner }

func (s SnapshotSchedule) ownedBy(owner owners.Owner) SnapshotSchedule {
	s.Owner = owner
	return s
}
