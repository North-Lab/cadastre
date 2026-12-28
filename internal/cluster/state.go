package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/formats"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/virtualips"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

var errUnknownChange = errors.New("unknown kind of change")

// replicatedState stops at the first committed change that it cannot read, such
// as one from a newer version. Going on without it would give this node other
// zones than the rest of the cluster.
type replicatedState struct {
	zones      *zones.Store
	settings   *settings.Store
	networks   *networks.Store
	filtering  *filtering.Store
	tokens     *tokens.Store
	updateKeys *updatekeys.Store
	identity   *identity.Store
	nodes      *nodes.Store
	virtualIPs *virtualips.Store
	audit      *audit.Store
	stores     []namedStore
	parts      []part
	events     *unpublished
	log        *slog.Logger
	fault      atomic.Pointer[error]
	// restoredTo is the last change that the state had before Raft ran, and 0 once Raft
	// has come that far too.
	restoredTo uint64
	progress   *progress
	// changing is held while the state changes, so that a copy is of one moment.
	changing sync.Mutex
	// nodesChanged is called after each change to the nodes. It can be nil.
	nodesChanged func()
	// newest is the newest format that this version reads.
	newest int
	// formatChanged is called after the cluster began to use another format. The state from
	// before is nil if this node only got a copy of the state after it. It can be nil.
	formatChanged func(before *snapshot, at time.Time)
}

func newReplicatedState(stream *events.Stream, log *slog.Logger) *replicatedState {
	groups, policies := filtering.NewStores()
	s := &replicatedState{
		zones: zones.NewStore(), settings: settings.NewStore(), networks: groups, filtering: policies,
		tokens: tokens.NewStore(), updateKeys: updatekeys.NewStore(), identity: identity.NewStore(), nodes: nodes.NewStore(), virtualIPs: virtualips.NewStore(), audit: audit.NewStore(),
		events: &unpublished{stream: stream}, log: log, progress: newProgress(), newest: formats.Newest,
	}
	addStore(s, zones.Name, s.zones, func(of *snapshot) *zones.Snapshot { return &of.Zones })
	addStore(s, settings.Name, s.settings, func(of *snapshot) *settings.Snapshot { return &of.Settings })
	addStore(s, networks.Name, s.networks, func(of *snapshot) *networks.Snapshot { return &of.Networks })
	addStore(s, filtering.Name, s.filtering, func(of *snapshot) *filtering.Snapshot { return &of.Filtering })
	addStore(s, tokens.Name, s.tokens, func(of *snapshot) *tokens.Snapshot { return &of.Tokens })
	addStore(s, updatekeys.Name, s.updateKeys, func(of *snapshot) *updatekeys.Snapshot { return &of.UpdateKeys })
	addStore(s, identity.Name, s.identity, func(of *snapshot) *identity.Snapshot { return &of.Identity })
	addStore(s, nodes.Name, watchedNodes{s.nodes, s}, func(of *snapshot) *nodes.Snapshot { return &of.Nodes })
	addStore(s, virtualips.Name, s.virtualIPs, func(of *snapshot) *virtualips.Snapshot { return &of.VirtualIPs })
	addPart(s, nodes.FormatName, formatInUse{s.nodes}, func(of *snapshot) *nodes.Format { return &of.Format })
	addPart(s, "audit_history", auditHistory{s.audit}, func(of *snapshot) *audit.Snapshot { return &of.Audit })
	return s
}

// unreadable returns why the state stopped, or nil.
func (s *replicatedState) unreadable() error {
	if fault := s.fault.Load(); fault != nil {
		return *fault
	}
	return nil
}

// logEntry is one change to the replicated state, and who makes it. Exactly one
// of the fields after the time is set. An entry from before there were owners has
// no writer, and so changes only objects without an owner. A DNS update has none
// either: its writer is the key that it names, by the name that key has when the
// entry is applied. An entry from before there was an audit history has no time.
type logEntry struct {
	audit.Origin
	// Time is from the clock of the node that wrote the entry, because every node
	// must give the audit entry the same one.
	Time       time.Time          `json:"time,omitzero"`
	Zones      *zones.Change      `json:"zones,omitempty"`
	Settings   *settings.Change   `json:"settings,omitempty"`
	Networks   *networks.Change   `json:"networks,omitempty"`
	Filtering  *filtering.Change  `json:"filtering,omitempty"`
	Tokens     *tokens.Change     `json:"api_tokens,omitempty"`
	UpdateKeys *updatekeys.Change `json:"update_keys,omitempty"`
	Update     *signedUpdate      `json:"update,omitempty"`
	Identity   *identity.Change   `json:"identity,omitempty"`
	Nodes      *nodes.Change      `json:"nodes,omitempty"`
	VirtualIPs *virtualips.Change `json:"virtual_ips,omitempty"`
	Login      *login             `json:"login,omitempty"`
}

// change returns the change of the entry, and the name of the store that it is for. A
// login and a DNS update are for none.
func (e logEntry) change() (store string, change replicated.Change, err error) {
	switch {
	case e.Zones != nil:
		return zones.Name, *e.Zones, nil
	case e.Settings != nil:
		return settings.Name, *e.Settings, nil
	case e.Networks != nil:
		return networks.Name, *e.Networks, nil
	case e.Filtering != nil:
		return filtering.Name, *e.Filtering, nil
	case e.Tokens != nil:
		return tokens.Name, *e.Tokens, nil
	case e.UpdateKeys != nil:
		return updatekeys.Name, *e.UpdateKeys, nil
	case e.Update != nil:
		return "", *e.Update, nil
	case e.Identity != nil:
		return identity.Name, *e.Identity, nil
	case e.Nodes != nil:
		return nodes.Name, *e.Nodes, nil
	case e.VirtualIPs != nil:
		return virtualips.Name, *e.VirtualIPs, nil
	case e.Login != nil:
		return "", *e.Login, nil
	default:
		return "", nil, errUnknownChange
	}
}

func (e logEntry) check() error {
	_, change, err := e.change()
	if err != nil {
		return err
	}
	return change.Check()
}

// result holds what the store of a change returned, whose type depends on its kind.
type result struct {
	change any
	err    error
}

type snapshot struct {
	// Format is left out for the first one. Its form can never change, because an older
	// version has to find it in a snapshot that it cannot read.
	Format     nodes.Format        `json:"format,omitzero"`
	Zones      zones.Snapshot      `json:"zones"`
	Settings   settings.Snapshot   `json:"settings"`
	Networks   networks.Snapshot   `json:"networks,omitzero"`
	Filtering  filtering.Snapshot  `json:"filtering,omitzero"`
	Tokens     tokens.Snapshot     `json:"api_tokens"`
	UpdateKeys updatekeys.Snapshot `json:"update_keys,omitzero"`
	Identity   identity.Snapshot   `json:"identity,omitzero"`
	Nodes      nodes.Snapshot      `json:"nodes,omitzero"`
	VirtualIPs virtualips.Snapshot `json:"virtual_ips,omitzero"`
	Audit      audit.Snapshot      `json:"audit_history,omitzero"`
}

func (s *replicatedState) Apply(log *raft.Log) any {
	s.changing.Lock()
	defer s.changing.Unlock()
	if log.Index <= s.restoredTo {
		if log.Index == s.restoredTo {
			s.restoredTo = 0
		}
		return result{err: errUnseen}
	}
	applied := s.applyLog(log)
	s.progress.record(log.Index, applied)
	return applied
}

func (s *replicatedState) reportNodes() {
	if s.nodesChanged != nil {
		s.nodesChanged()
	}
}

func (s *replicatedState) applyLog(log *raft.Log) result {
	if err := s.unreadable(); err != nil {
		return result{err: fmt.Errorf("%w: %w", ErrUnavailable, err)}
	}
	change, err := s.apply(log)
	var refusal *problem.Problem
	if err != nil && !errors.As(err, &refusal) {
		err = fmt.Errorf("this version of Cadastre cannot read the committed change %d: %w", log.Index, err)
		s.stop(err)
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

func (s *replicatedState) apply(log *raft.Log) (any, error) {
	if format, err := formatOf(log); err != nil {
		return nil, err
	} else if err := tooOldFor(nodes.Format{Number: format}, s.newest); err != nil {
		return nil, err
	}
	var entry logEntry
	if err := decode(bytes.NewReader(log.Data), &entry); err != nil {
		return nil, err
	}
	return s.applyAndRecord(entry, log.Index, log.Term)
}

type appliedUpdate struct {
	outcome zones.Outcome
	// writer is the key. It has no value if there is no such key.
	writer  owners.Owner
	changed []zones.ChangedSet
}

// signingKey returns the key as it is now, or a refusal if it is no longer the
// one that a signature was checked with.
func signingKey(keys updatekeys.Reader, id string, secretVersion int64) (updatekeys.Key, updatekeys.Limits, *zones.Outcome) {
	key, limits, err := keys.Limits(id)
	switch {
	case err != nil:
		return key, limits, &zones.Outcome{Code: wire.BadKey, Reason: err.Error()}
	case secretVersion != key.SecretVersion:
		return key, limits, &zones.Outcome{Code: wire.BadSignature, Reason: "the key has a new secret"}
	}
	return key, limits, nil
}

// applyUpdate returns a refusal as an outcome and not as an error. It remembers
// the signature of a refused update too, because the same message could succeed
// later.
func (s *replicatedState) applyUpdate(u signedUpdate) (appliedUpdate, error) {
	if err := u.Check(); err != nil {
		return appliedUpdate{}, err
	}
	if !s.updateKeys.Use(u.Signature, u.Received, u.ValidUntil) {
		return appliedUpdate{outcome: replayed}, nil
	}
	key, limits, refusal := signingKey(s.updateKeys, u.KeyID, u.SecretVersion)
	if refusal != nil {
		return appliedUpdate{outcome: *refusal}, nil
	}
	outcome, changed, err := s.zones.ApplyUpdate(key.Identity(), limits, u.Update)
	return appliedUpdate{outcome, key.Identity(), changed}, err
}

// Snapshot fails once the state has stopped, because Raft would then delete the
// log entries that a version able to read them still needs.
func (s *replicatedState) Snapshot() (raft.FSMSnapshot, error) {
	if err := s.unreadable(); err != nil {
		return nil, err
	}
	if s.restoredTo != 0 {
		// Raft would label it with an earlier change, and later apply some twice.
		return nil, errors.New("Raft has not yet come to the last change that the state has")
	}
	return s.current(), nil
}

func (s *replicatedState) current() (now snapshot) {
	for _, part := range s.parts {
		part.save(&now)
	}
	return now
}

// Restore stops the state at a snapshot that it cannot read. The changes before that
// are gone from the leader's log, so nothing could follow the state that it has.
func (s *replicatedState) Restore(from io.ReadCloser) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	err := s.restore(from)
	if err != nil {
		s.stop(unreadableSnapshot(err))
	}
	return err
}

func unreadableSnapshot(err error) error {
	return fmt.Errorf("this version of Cadastre cannot read the snapshot: %w", err)
}

func (s *replicatedState) stop(fault error) {
	s.fault.Store(&fault)
	s.log.Error("the replicated state stopped", "error", fault)
}

func (s *replicatedState) restore(from io.ReadCloser) error {
	defer from.Close()
	content, err := io.ReadAll(from)
	if err != nil {
		return fmt.Errorf("reading a snapshot: %w", err)
	}
	format, err := s.formatIn(content)
	if err != nil {
		return err
	}
	var saved snapshot
	if err := decode(bytes.NewReader(content), &saved); err != nil {
		return fmt.Errorf("reading a snapshot: %w", err)
	}
	saved.Format = format
	// Nothing is replaced until every store can read its part, or the node would
	// hold a state that was never committed.
	others := s.othersIn(&saved)
	replace := make([]func(), len(s.parts))
	failed := make([]error, len(s.parts))
	for i, part := range s.parts {
		replace[i], failed[i] = part.prepareRestore(&saved, others)
	}
	if err := errors.Join(failed...); err != nil {
		return err
	}
	for _, replacePart := range replace {
		replacePart()
	}
	s.fault.Store(nil)
	s.restoredTo = 0
	s.reportNodes()
	s.reportFormat(nil, time.Time{})
	return nil
}

func (s snapshot) Persist(sink raft.SnapshotSink) error {
	if err := json.NewEncoder(sink).Encode(s); err != nil {
		return errors.Join(err, sink.Cancel())
	}
	return sink.Close()
}

func (snapshot) Release() {}
