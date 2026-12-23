package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/zones"
)

// replicatedState stops at the first committed change that it cannot read, such
// as one from a newer version. Going on without it would give this node other
// zones than the rest of the cluster.
type replicatedState struct {
	zones *zones.Store
	log   *slog.Logger
	fault atomic.Pointer[error]
}

// unreadable returns why the state stopped, or nil.
func (s *replicatedState) unreadable() error {
	if fault := s.fault.Load(); fault != nil {
		return *fault
	}
	return nil
}

// logEntry is one change to the replicated state. Exactly one field is set.
type logEntry struct {
	Zones *zones.Change `json:"zones,omitempty"`
}

type result struct {
	change zones.Change
	err    error
}

type snapshot struct {
	Zones zones.Snapshot `json:"zones"`
}

func (s *replicatedState) Apply(log *raft.Log) any {
	if err := s.unreadable(); err != nil {
		return result{err: fmt.Errorf("%w: %w", ErrUnavailable, err)}
	}
	change, err := s.apply(log.Data)
	var refusal *zones.Problem
	if err != nil && !errors.As(err, &refusal) {
		err = fmt.Errorf("this version of Cadastre cannot read the committed change %d: %w", log.Index, err)
		s.fault.Store(&err)
		s.log.Error("the replicated state stopped", "error", err)
	}
	return result{change, err}
}

func (s *replicatedState) apply(data []byte) (zones.Change, error) {
	var entry logEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return zones.Change{}, err
	}
	if entry.Zones == nil {
		return zones.Change{}, errors.New("unknown kind of change")
	}
	// The node that wrote the change checked it, so a mistake in it is something
	// that only another version knows, such as a new record type.
	if err := entry.Zones.Check(); err != nil {
		return zones.Change{}, errors.New(err.Error())
	}
	return s.zones.Apply(*entry.Zones)
}

// Snapshot fails once the state has stopped, because Raft would then delete the
// log entries that a version able to read them still needs.
func (s *replicatedState) Snapshot() (raft.FSMSnapshot, error) {
	if err := s.unreadable(); err != nil {
		return nil, err
	}
	return snapshot{s.zones.Snapshot()}, nil
}

func (s *replicatedState) Restore(from io.ReadCloser) error {
	defer from.Close()
	var saved snapshot
	if err := json.NewDecoder(from).Decode(&saved); err != nil {
		return fmt.Errorf("reading a snapshot: %w", err)
	}
	if err := s.zones.Restore(saved.Zones); err != nil {
		return err
	}
	s.fault.Store(nil)
	return nil
}

func (s snapshot) Persist(sink raft.SnapshotSink) error {
	if err := json.NewEncoder(sink).Encode(s); err != nil {
		return errors.Join(err, sink.Cancel())
	}
	return sink.Close()
}

func (snapshot) Release() {}
