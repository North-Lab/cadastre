package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/zones"
)

// replicatedState stops at the first committed change that it cannot read, such
// as one from a newer version. Going on without it would give this node other
// zones than the rest of the cluster.
type replicatedState struct {
	zones    *zones.Store
	settings *settings.Store
	tokens   *tokens.Store
	log      *slog.Logger
	fault    atomic.Pointer[error]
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
	Zones    *zones.Change    `json:"zones,omitempty"`
	Settings *settings.Change `json:"settings,omitempty"`
	Tokens   *tokens.Change   `json:"api_tokens,omitempty"`
}

// result holds the change as it was applied, whose type depends on its kind.
type result struct {
	change any
	err    error
}

type snapshot struct {
	Zones    zones.Snapshot    `json:"zones"`
	Settings settings.Snapshot `json:"settings"`
	Tokens   tokens.Snapshot   `json:"api_tokens"`
}

func (s *replicatedState) Apply(log *raft.Log) any {
	if err := s.unreadable(); err != nil {
		return result{err: fmt.Errorf("%w: %w", ErrUnavailable, err)}
	}
	change, err := s.apply(log.Data)
	var refusal *problem.Problem
	if err != nil && !errors.As(err, &refusal) {
		err = fmt.Errorf("this version of Cadastre cannot read the committed change %d: %w", log.Index, err)
		s.fault.Store(&err)
		s.log.Error("the replicated state stopped", "error", err)
	}
	return result{change, err}
}

// decode refuses a field that this version does not know. Ignoring it would lose
// what a newer version meant by it.
func decode(from io.Reader, into any) error {
	decoder := json.NewDecoder(from)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	switch _, err := decoder.Token(); {
	case err == nil:
		return errors.New("there is more after the JSON value")
	case err != io.EOF:
		return err
	}
	return nil
}

func (s *replicatedState) apply(data []byte) (any, error) {
	var entry logEntry
	if err := decode(bytes.NewReader(data), &entry); err != nil {
		return nil, err
	}
	switch {
	case entry.Zones != nil:
		return s.zones.Apply(*entry.Zones)
	case entry.Settings != nil:
		return s.settings.Apply(*entry.Settings)
	case entry.Tokens != nil:
		return s.tokens.Apply(*entry.Tokens)
	default:
		return nil, errors.New("unknown kind of change")
	}
}

// Snapshot fails once the state has stopped, because Raft would then delete the
// log entries that a version able to read them still needs.
func (s *replicatedState) Snapshot() (raft.FSMSnapshot, error) {
	if err := s.unreadable(); err != nil {
		return nil, err
	}
	return snapshot{s.zones.Snapshot(), s.settings.Snapshot(), s.tokens.Snapshot()}, nil
}

func (s *replicatedState) Restore(from io.ReadCloser) error {
	defer from.Close()
	var saved snapshot
	if err := decode(from, &saved); err != nil {
		return fmt.Errorf("reading a snapshot: %w", err)
	}
	// Nothing is replaced until every store can read its part, or the node would
	// hold a state that was never committed.
	replaceZones, zonesErr := s.zones.PrepareRestore(saved.Zones)
	replaceSettings, settingsErr := s.settings.PrepareRestore(saved.Settings)
	replaceTokens, tokensErr := s.tokens.PrepareRestore(saved.Tokens)
	if err := errors.Join(zonesErr, settingsErr, tokensErr); err != nil {
		return err
	}
	replaceZones()
	replaceSettings()
	replaceTokens()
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
