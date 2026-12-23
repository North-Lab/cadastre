// Package audit holds the audit history: who changed what in the replicated
// state. It is part of that state, so the same changes in the same order give
// the same history on every node.
package audit

import (
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/wire"
)

// These decide which entries exist, so nodes that have other values keep other
// histories. New values need a change in the log that all nodes can read (ADR 0016).
const (
	// maxValueSize is more than any record set needs whose values are written
	// without padding. Two values fit in the smallest history that can be set, so
	// one change cannot push out everything else.
	maxValueSize    = 384 << 10
	refusalInterval = time.Hour
)

// Route is the way a change came in. It is an open set, like the kinds of owner.
type Route string

const (
	API       Route = "api"
	DNSUpdate Route = "dns-update"
	// Join is how a new node reaches the cluster.
	Join Route = "join"
	// Cluster is for what the nodes do by themselves.
	Cluster Route = "cluster"
)

// Origin is where a change comes from. It is stored with every change.
type Origin struct {
	Writer owners.Owner `json:"writer,omitzero"`
	Route  Route        `json:"route,omitempty"`
	// Client is the address that sent the request.
	Client string `json:"client,omitempty"`
}

type Kind string

const (
	Zone                   Kind = "zone"
	RecordSet              Kind = "record-set"
	Upstream               Kind = "upstream"
	ForwardingRule         Kind = "forwarding-rule"
	ClientAccess           Kind = "client-access"
	StaleAnswers           Kind = "stale-answers"
	Network                Kind = "network"
	ClientGroup            Kind = "client-group"
	FilteringPolicy        Kind = "filtering-policy"
	DefaultFilteringPolicy Kind = "default-filtering-policy"
	Blocklist              Kind = "blocklist"
	AuditRetention         Kind = "audit-retention"
	QueryLog               Kind = "query-log"
	SnapshotSchedule       Kind = "snapshot-schedule"
	APIToken               Kind = "api-token"
	UpdateKey              Kind = "update-key"
	VirtualIP              Kind = "virtual-ip"
	IdentityProvider       Kind = "identity-provider"
	Session                Kind = "session"
	Node                   Kind = "node"
	JoinToken              Kind = "join-token"
	ClusterCA              Kind = "cluster-ca"
	Format                 Kind = "format"
)

// Object says which object an entry is about, also once the object is gone.
type Object struct {
	Kind Kind   `json:"kind"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	// ZoneID and Type are those of a record set.
	ZoneID string `json:"zone_id,omitempty"`
	Type   string `json:"type,omitempty"`
}

func (o Object) is(text string) bool {
	if o.ID == text || o.Name == text {
		return true
	}
	if o.Kind != Zone && o.Kind != RecordSet && o.Kind != ForwardingRule {
		return false
	}
	name, err := wire.ParseName(o.Name)
	wanted, wantedErr := wire.ParseName(text)
	return err == nil && wantedErr == nil && name.Key() == wanted.Key()
}

// Entry is one thing that happened to one object. An entry is never changed.
type Entry struct {
	// ID is higher than that of every earlier entry.
	ID   uint64    `json:"id"`
	Time time.Time `json:"time"`
	Origin
	// Action is the operation that was asked for. It can be one on another
	// object, such as the deletion of the zone that held a record set.
	Action string `json:"action"`
	Object Object `json:"object"`
	// Before and After never hold a secret.
	Before json.RawMessage `json:"before,omitempty"`
	After  json.RawMessage `json:"after,omitempty"`
	// SecretChanged is all that an entry says about a new secret.
	SecretChanged bool `json:"secret_changed,omitempty"`
	// Omitted says that Before, After or both were too large to keep.
	Omitted bool `json:"omitted,omitempty"`
	// Refused is why nothing was changed, or nil.
	Refused *owners.Refusal `json:"refused,omitempty"`
}

// Query chooses entries. A field with its zero value chooses all of them.
type Query struct {
	// Object is an ID or a name.
	Object     string
	Writer     string
	WriterKind owners.Kind
	Since      time.Time
	Until      time.Time
	// Before chooses the entries with a lower ID.
	Before uint64
	Limit  int
}

func (q Query) matches(e Entry) bool {
	return (q.Writer == "" || q.Writer == e.Writer.Name) &&
		(q.WriterKind == "" || q.WriterKind == e.Writer.Kind) &&
		!e.Time.Before(q.Since) &&
		(q.Until.IsZero() || e.Time.Before(q.Until)) &&
		(q.Object == "" || e.Object.is(q.Object))
}

// Store is safe for concurrent use.
type Store struct {
	mu sync.RWMutex
	// entries are in the order of their IDs. The clocks of the nodes differ, so
	// the order of their times can be another one.
	entries []sized
	// minima are the entries that are from before every later one, so the first
	// is the oldest. They save a search through all entries after each change.
	minima []mark
	lastID uint64
	size   int
}

type mark struct {
	id   uint64
	time time.Time
}

type sized struct {
	Entry
	size int
}

func NewStore() *Store { return &Store{} }

// Record adds an entry and returns it with its ID. It adds none for a refusal
// that the history has already.
func (s *Store) Record(e Entry) (recorded Entry, added bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.Refused != nil && s.hasRefused(e) {
		return Entry{}, false
	}
	for _, value := range []*json.RawMessage{&e.Before, &e.After} {
		if len(*value) > maxValueSize {
			*value, e.Omitted = nil, true
		}
	}
	s.lastID++
	e.ID = s.lastID
	s.add(e)
	return e, true
}

// hasRefused reports whether the history has the same refusal from less than an
// interval ago. A tool that never stops trying would otherwise push out
// everything else.
func (s *Store) hasRefused(wanted Entry) bool {
	for _, e := range slices.Backward(s.entries) {
		age := wanted.Time.Sub(e.Time)
		if age >= refusalInterval {
			return false
		}
		if age >= 0 && e.Refused != nil && e.Refused.Equal(*wanted.Refused) && e.Origin == wanted.Origin && e.Action == wanted.Action && e.Object == wanted.Object {
			return true
		}
	}
	return false
}

func (s *Store) add(e Entry) {
	encoded, _ := json.Marshal(e)
	s.entries = append(s.entries, sized{e, len(encoded)})
	s.size += len(encoded)
	s.addToMinima(e)
}

func (s *Store) addToMinima(e Entry) {
	for len(s.minima) > 0 && s.minima[len(s.minima)-1].time.After(e.Time) {
		s.minima = s.minima[:len(s.minima)-1]
	}
	s.minima = append(s.minima, mark{e.ID, e.Time})
}

// Prune removes the entries from before the given time, and those with the
// lowest IDs until the rest fit in maxSize bytes.
func (s *Store) Prune(before time.Time, maxSize int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for _, e := range s.entries {
		if s.size <= maxSize && !e.Time.Before(before) {
			break
		}
		s.size -= e.size
		if s.minima[0].id == e.ID {
			s.minima = s.minima[1:]
		}
		removed++
	}
	clear(s.entries[:removed])
	s.entries = s.entries[removed:]
	if len(s.minima) > 0 && s.minima[0].time.Before(before) {
		s.removeBehindOthers(before)
	}
}

// removeBehindOthers removes what is too old although an entry with a lower ID
// is not.
func (s *Store) removeBehindOthers(before time.Time) {
	s.entries = slices.DeleteFunc(s.entries, func(e sized) bool { return e.Time.Before(before) })
	s.size, s.minima = 0, nil
	for _, e := range s.entries {
		s.size += e.size
		s.addToMinima(e.Entry)
	}
}

// Find returns the matching entries with the highest IDs, highest first, and
// whether there are more.
func (s *Store) Find(q Query) (found []Entry, more bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range slices.Backward(s.entries) {
		if q.Before != 0 && e.ID >= q.Before || !q.matches(e.Entry) {
			continue
		}
		if q.Limit != 0 && len(found) == q.Limit {
			return found, true
		}
		found = append(found, e.Entry)
	}
	return found, false
}

// Latest returns the time of the last entry, or the zero time without one.
func (s *Store) Latest() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.entries) == 0 {
		return time.Time{}
	}
	return s.entries[len(s.entries)-1].Time
}

type Snapshot struct {
	// LastID keeps the IDs rising after every entry has been removed.
	LastID  uint64  `json:"last_id"`
	Entries []Entry `json:"entries"`
}

// IsZero is for omitzero: a snapshot without a history has no field for it.
func (s Snapshot) IsZero() bool { return s.LastID == 0 }

func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snapshot := Snapshot{s.lastID, make([]Entry, len(s.entries))}
	for i, e := range s.entries {
		snapshot.Entries[i] = e.Entry
	}
	return snapshot
}

// Restore replaces the whole history.
func (s *Store) Restore(snapshot Snapshot) {
	restored := Store{lastID: snapshot.LastID}
	for _, e := range snapshot.Entries {
		restored.add(e)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries, s.minima, s.lastID, s.size = restored.entries, restored.minima, restored.lastID, restored.size
}
