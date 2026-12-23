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
	groups := networks.NewStore()
	return &replicatedState{
		zones: zones.NewStore(), settings: settings.NewStore(), networks: groups, filtering: filtering.NewStore(groups),
		tokens: tokens.NewStore(), updateKeys: updatekeys.NewStore(), identity: identity.NewStore(), nodes: nodes.NewStore(), virtualIPs: virtualips.NewStore(), audit: audit.NewStore(),
		events: &unpublished{stream: stream}, log: log, progress: newProgress(), newest: formats.Newest,
	}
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
	} else if format > s.newest {
		return nil, fmt.Errorf("it is in format %d, and this version reads only formats up to %d", format, s.newest)
	}
	var entry logEntry
	if err := decode(bytes.NewReader(log.Data), &entry); err != nil {
		return nil, err
	}
	return s.applyAndRecord(entry, log.Index, log.Term)
}

func (s *replicatedState) applyChange(entry logEntry, term uint64) (any, error) {
	switch {
	case entry.Zones != nil:
		return s.zones.Apply(entry.Writer, *entry.Zones)
	case entry.Settings != nil:
		return s.settings.Apply(entry.Writer, *entry.Settings)
	case entry.Networks != nil:
		return s.networks.Apply(entry.Writer, *entry.Networks, s.filtering.CheckPolicy)
	case entry.Filtering != nil:
		return s.filtering.Apply(entry.Writer, *entry.Filtering)
	case entry.Tokens != nil:
		return s.applyToTokens(entry.Writer, *entry.Tokens)
	case entry.UpdateKeys != nil:
		return s.applyToUpdateKeys(entry.Writer, *entry.UpdateKeys)
	case entry.Update != nil:
		applied, err := s.applyUpdate(*entry.Update)
		return applied.outcome, err
	case entry.Identity != nil:
		return s.identity.Apply(entry.Writer, *entry.Identity)
	case entry.Nodes != nil:
		defer s.reportNodes()
		if entry.Nodes.Operation == nodes.StartFormat {
			return s.startFormat(entry, term)
		}
		return s.nodes.Apply(*entry.Nodes, term, entry.Time)
	case entry.VirtualIPs != nil:
		return s.virtualIPs.Apply(entry.Writer, *entry.VirtualIPs)
	case entry.Login != nil:
		return nil, nil
	default:
		return nil, errUnknownChange
	}
}

// applyToTokens lets a token that gets another name keep what it owns, which
// can include itself.
func (s *replicatedState) applyToTokens(writer owners.Owner, change tokens.Change) (any, error) {
	var before tokens.Token
	if change.Token != nil {
		before, _ = s.tokens.Token(change.Token.ID)
	}
	applied, err := s.tokens.Apply(writer, change)
	if err != nil || change.Operation != tokens.ReplaceToken || applied.Token.Name == before.Name {
		return applied, err
	}
	s.renameOwner(before.Identity(), applied.Token.Identity())
	renamed, err := s.tokens.Token(applied.Token.ID)
	applied.Token = &renamed
	return applied, err
}

func (s *replicatedState) renameOwner(from, to owners.Owner) {
	s.zones.RenameOwner(from, to)
	s.settings.RenameOwner(from, to)
	s.networks.RenameOwner(from, to)
	s.filtering.RenameOwner(from, to)
	s.tokens.RenameOwner(from, to)
	s.updateKeys.RenameOwner(from, to)
	s.identity.RenameOwner(from, to)
	s.virtualIPs.RenameOwner(from, to)
}

// applyToUpdateKeys lets a key that gets another name keep what it owns.
func (s *replicatedState) applyToUpdateKeys(writer owners.Owner, change updatekeys.Change) (any, error) {
	var before updatekeys.Key
	if change.Key != nil {
		before, _ = s.updateKeys.Key(change.Key.ID)
	}
	applied, err := s.updateKeys.Apply(writer, change)
	if err == nil && change.Operation == updatekeys.ReplaceKey && applied.Key.Identity() != before.Identity() {
		s.renameOwner(before.Identity(), applied.Key.Identity())
	}
	return applied, err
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
	if err := u.check(); err != nil {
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

func (s *replicatedState) current() snapshot {
	var format nodes.Format
	if inUse := s.nodes.Format(); inUse != nodes.First {
		format = inUse
	}
	return snapshot{
		format, s.zones.Snapshot(), s.settings.Snapshot(), s.networks.Snapshot(), s.filtering.Snapshot(),
		s.tokens.Snapshot(), s.updateKeys.Snapshot(), s.identity.Snapshot(), s.nodes.Snapshot(), s.virtualIPs.Snapshot(), s.audit.Snapshot(),
	}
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
	// Nothing is replaced until every store can read its part, or the node would
	// hold a state that was never committed.
	replaceZones, zonesErr := s.zones.PrepareRestore(saved.Zones)
	replaceSettings, settingsErr := s.settings.PrepareRestore(saved.Settings)
	replaceNetworks, networksErr := s.networks.PrepareRestore(saved.Networks)
	replaceFiltering, filteringErr := s.filtering.PrepareRestore(saved.Filtering, saved.Networks.ClientGroups)
	replaceTokens, tokensErr := s.tokens.PrepareRestore(saved.Tokens)
	replaceUpdateKeys, updateKeysErr := s.updateKeys.PrepareRestore(saved.UpdateKeys)
	replaceIdentity, identityErr := s.identity.PrepareRestore(saved.Identity)
	replaceNodes, nodesErr := s.nodes.PrepareRestore(saved.Nodes, format)
	replaceVirtualIPs, virtualIPsErr := s.virtualIPs.PrepareRestore(saved.VirtualIPs)
	if err := errors.Join(zonesErr, settingsErr, networksErr, filteringErr, tokensErr, updateKeysErr, identityErr, nodesErr, virtualIPsErr); err != nil {
		return err
	}
	replaceZones()
	replaceSettings()
	replaceNetworks()
	replaceFiltering()
	replaceTokens()
	replaceUpdateKeys()
	replaceIdentity()
	replaceNodes()
	replaceVirtualIPs()
	s.audit.Restore(saved.Audit)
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

// kind returns what the audit history calls the change, and what finds the parts of
// it that this version cannot read, without the state.
func (e logEntry) kind() (action string, check func() error, err error) {
	switch {
	case e.Zones != nil:
		return string(e.Zones.Operation), e.Zones.Check, nil
	case e.Settings != nil:
		return string(e.Settings.Operation), e.Settings.Check, nil
	case e.Networks != nil:
		return string(e.Networks.Operation), e.Networks.Check, nil
	case e.Filtering != nil:
		return string(e.Filtering.Operation), e.Filtering.Check, nil
	case e.Tokens != nil:
		return string(e.Tokens.Operation), e.Tokens.Check, nil
	case e.UpdateKeys != nil:
		return string(e.UpdateKeys.Operation), e.UpdateKeys.Check, nil
	case e.Update != nil:
		return updateAction, e.Update.check, nil
	case e.Identity != nil:
		return string(e.Identity.Operation), e.Identity.Check, nil
	case e.Nodes != nil:
		return string(e.Nodes.Operation), e.Nodes.Check, nil
	case e.VirtualIPs != nil:
		return string(e.VirtualIPs.Operation), e.VirtualIPs.Check, nil
	case e.Login != nil:
		return loginAction, func() error { return nil }, nil
	default:
		return "", nil, errUnknownChange
	}
}

func (e logEntry) check() error {
	_, check, err := e.kind()
	if err != nil {
		return err
	}
	return check()
}
