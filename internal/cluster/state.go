package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/zones"
)

// replicatedState applies the entries of the Raft log in order.
type replicatedState struct{ zones *zones.Store }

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
	var entry logEntry
	if err := json.Unmarshal(log.Data, &entry); err != nil {
		return result{err: fmt.Errorf("log entry %d: %w", log.Index, err)}
	}
	if entry.Zones == nil {
		return result{err: fmt.Errorf("log entry %d has an unknown kind of change", log.Index)}
	}
	change, err := s.zones.Apply(*entry.Zones)
	return result{change, err}
}

func (s *replicatedState) Snapshot() (raft.FSMSnapshot, error) {
	return snapshot{s.zones.Snapshot()}, nil
}

func (s *replicatedState) Restore(from io.ReadCloser) error {
	defer from.Close()
	var saved snapshot
	if err := json.NewDecoder(from).Decode(&saved); err != nil {
		return fmt.Errorf("reading a snapshot: %w", err)
	}
	return s.zones.Restore(saved.Zones)
}

func (s snapshot) Persist(sink raft.SnapshotSink) error {
	if err := json.NewEncoder(sink).Encode(s); err != nil {
		return errors.Join(err, sink.Cancel())
	}
	return sink.Close()
}

func (snapshot) Release() {}
