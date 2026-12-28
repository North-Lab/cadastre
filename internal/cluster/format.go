package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"

	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

var (
	neededKey  = []byte("cadastre-needed-format")
	versionKey = []byte("cadastre-version")
)

// ErrWrongFormat means that this version is too old or too new for the cluster or for the
// data directory. Starting it again never helps (ADR 0022).
var ErrWrongFormat = errors.New("this version of Cadastre cannot take part")

// wrongFormat turns a refusal into the error at which a node stops, and is nil for any
// other error.
func wrongFormat(err error) error {
	var refusal *problem.Problem
	if errors.As(err, &refusal) && refusal.Type == problem.WrongFormat {
		return fmt.Errorf("%w: %s", ErrWrongFormat, refusal.Reason)
	}
	return nil
}

// tooOldFor returns the error at which a node stops if its version cannot read a format.
func tooOldFor(format nodes.Format, newest int) error {
	return wrongFormat(format.CheckReadable(newest))
}

func isOldCount(err error) bool {
	var refusal *problem.Problem
	return errors.As(err, &refusal) && refusal.Type == problem.OldCount
}

// The format of an entry is beside its data, so that the store can see it without reading
// that. The first one is left out.

func extensionsFor(format int) []byte {
	if format <= nodes.First.Number {
		return nil
	}
	return strconv.AppendInt(nil, int64(format), 10)
}

func formatOf(entry *raft.Log) (int, error) {
	if len(entry.Extensions) == 0 {
		return nodes.First.Number, nil
	}
	format, err := strconv.Atoi(string(entry.Extensions))
	if err != nil || format < 1 {
		return 0, fmt.Errorf("its format is %q", entry.Extensions)
	}
	return format, nil
}

// formatIn finds the format of a snapshot, also of one that this version cannot read.
func (s *replicatedState) formatIn(content []byte) (nodes.Format, error) {
	found := struct{ Format nodes.Format }{nodes.First}
	if err := json.Unmarshal(content, &found); err != nil {
		return nodes.Format{}, fmt.Errorf("reading a snapshot: %w", err)
	}
	if found.Format.Number < 1 {
		return nodes.Format{}, fmt.Errorf("reading a snapshot: its format is %d", found.Format.Number)
	}
	if err := tooOldFor(found.Format, s.newest); err != nil {
		return nodes.Format{}, err
	}
	return found.Format, nil
}

// startFormat stops the state if the format starts and this version cannot read it.
func (s *replicatedState) startFormat(from replicated.Entry, change nodes.Change) (nodes.Change, error) {
	before := s.current()
	applied, err := s.nodes.Apply(from, change)
	if err != nil {
		return applied, err
	}
	started := s.nodes.Format()
	if err := tooOldFor(started, s.newest); err != nil {
		return nodes.Change{}, err
	}
	s.log.Info("the cluster uses a new format", "format", started.Number, "snapshot", started.Snapshot, "snapshot_node", started.NodeID)
	s.reportFormat(&before, from.Time)
	return applied, nil
}

func (s *replicatedState) reportFormat(before *snapshot, at time.Time) {
	if s.formatChanged != nil {
		s.formatChanged(before, at)
	}
}

func (s *store) readJSON(key []byte, into any) error {
	encoded, err := s.Get(key)
	if errors.Is(err, raftboltdb.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(encoded, into); err != nil {
		return fmt.Errorf("reading %s: %w", key, err)
	}
	return nil
}

func (s *store) writeJSON(key []byte, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.BoltStore.Set(key, encoded)
}

// need records that only versions which read this format may start on this disk. It
// reports whether that is new, and has then closed the connections to nodes that cannot.
func (s *store) need(format nodes.Format) (isNew bool, err error) {
	s.needing.Lock()
	defer s.needing.Unlock()
	if format.Number < s.needed.Number || format.Number == s.needed.Number && (format == s.needed || format.Snapshot == "") {
		return false, nil
	}
	if err := s.writeJSON(neededKey, format); err != nil {
		return false, err
	}
	isNewer := format.Number > s.needed.Number
	s.needed = format
	if isNewer && s.formatNeeded != nil {
		s.formatNeeded(format.Number)
	}
	return true, nil
}

// needFormatOf comes before the entries are stored. If the node stops in between, the disk
// needs a format that has no entry yet, but it has started, so no older version can take
// part any more.
func (s *store) needFormatOf(entries []*raft.Log) error {
	highest := nodes.First.Number
	for _, entry := range entries {
		// An entry whose format cannot be read stops the state when it is applied.
		if format, err := formatOf(entry); err == nil {
			highest = max(highest, format)
		}
	}
	_, err := s.need(nodes.Format{Number: highest})
	return err
}

// checkFormat refuses a version that is too old for this disk, and names the snapshot from
// before the format started. If the node stopped before it applied the start, only the log
// has that name.
func (s *store) checkFormat(newest int) error {
	tooOld := tooOldFor(s.needed, newest)
	if tooOld == nil || s.needed.Snapshot != "" {
		return tooOld
	}
	started, err := s.startOf(s.needed.Number)
	if err != nil {
		return err
	}
	return tooOldFor(started, newest)
}

// startOf finds the entry in the log that started a format, for the name of its snapshot.
func (s *store) startOf(format int) (nodes.Format, error) {
	first, err := s.FirstIndex()
	if err != nil {
		return nodes.Format{}, err
	}
	last, err := s.LastIndex()
	if err != nil {
		return nodes.Format{}, err
	}
	for index := last; index >= first && index > 0; index-- {
		var entry raft.Log
		if err := s.GetLog(index, &entry); errors.Is(err, raft.ErrLogNotFound) {
			break
		} else if err != nil {
			return nodes.Format{}, err
		}
		if started, ok := startIn(&entry, format); ok {
			return started, nil
		}
	}
	return nodes.Format{Number: format}, nil
}

func startIn(entry *raft.Log, format int) (started nodes.Format, ok bool) {
	if entry.Type != raft.LogCommand || !bytes.Contains(entry.Data, []byte(nodes.StartFormat)) {
		return nodes.Format{}, false
	}
	var found logEntry
	if decode(bytes.NewReader(entry.Data), &found) != nil || found.Nodes == nil || found.Nodes.Operation != nodes.StartFormat || found.Nodes.Format == nil {
		return nodes.Format{}, false
	}
	return *found.Nodes.Format, found.Nodes.Format.Number == format
}

// ownVersion returns what this node says about its version, with a new count if it had
// another version when it last started here.
func (s *store) ownVersion(newest int, version string) (nodes.Reads, error) {
	var last nodes.Reads
	if err := s.readJSON(versionKey, &last); err != nil {
		return nodes.Reads{}, err
	}
	own := nodes.Reads{Format: newest, Version: version, Count: last.Count}
	if own == last {
		return own, nil
	}
	return s.countOn(own)
}

func (s *store) countOn(own nodes.Reads) (nodes.Reads, error) {
	own.Count++
	return own, s.writeJSON(versionKey, own)
}
