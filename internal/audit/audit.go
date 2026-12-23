// Package audit holds the audit history: who changed what in the replicated
// state. It is part of that state, so the same changes in the same order give
// the same history on every node.
package audit

import (
	"cmp"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/wire"
)

const (
	// maxValueSize is more than any record set needs whose values are written
	// without padding. Two values fit in the smallest history that can be set, so
	// one change cannot push out everything else.
	maxValueSize    = 384 << 10
	refusalInterval = time.Hour
)

// Route is the way a change came in. It is an open set, like the kinds of owner.
type Route string

const API Route = "api"

// Origin is where a change comes from. It is stored with every change.
type Origin struct {
	Writer owners.Owner `json:"writer,omitzero"`
	Route  Route        `json:"route,omitempty"`
	// Client is the address that sent the request.
	Client string `json:"client,omitempty"`
}

type Kind string

const (
	Zone           Kind = "zone"
	RecordSet      Kind = "record-set"
	Upstream       Kind = "upstream"
	ClientAccess   Kind = "client-access"
	AuditRetention Kind = "audit-retention"
	APIToken       Kind = "api-token"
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
	if o.Kind != Zone && o.Kind != RecordSet {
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
	// Refused is why nothing was changed, or empty.
	Refused string `json:"refused,omitempty"`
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
	// entries are in the order of their times, then their IDs. The clocks of the
	// nodes differ, so the order of the IDs can be another one.
	entries []sized
	lastID  uint64
	size    int
}

type sized struct {
	Entry
	size int
}

func NewStore() *Store { return &Store{} }

// Record adds an entry and gives it its ID.
func (s *Store) Record(e Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.Refused != "" && s.hasRefused(e) {
		return
	}
	for _, value := range []*json.RawMessage{&e.Before, &e.After} {
		if len(*value) > maxValueSize {
			*value, e.Omitted = nil, true
		}
	}
	s.lastID++
	e.ID = s.lastID
	s.add(e)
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
		if age >= 0 && e.Refused == wanted.Refused && e.Writer == wanted.Writer && e.Action == wanted.Action && e.Object == wanted.Object {
			return true
		}
	}
	return false
}

func (s *Store) add(e Entry) {
	encoded, _ := json.Marshal(e)
	at := len(s.entries)
	for at > 0 && s.entries[at-1].Time.After(e.Time) {
		at--
	}
	s.entries = slices.Insert(s.entries, at, sized{e, len(encoded)})
	s.size += len(encoded)
}

// Prune removes the entries from before the given time, then the oldest until
// all of them fit in maxSize bytes.
func (s *Store) Prune(before time.Time, maxSize int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for _, e := range s.entries {
		if s.size <= maxSize && !e.Time.Before(before) {
			break
		}
		s.size -= e.size
		removed++
	}
	clear(s.entries[:removed])
	s.entries = s.entries[removed:]
}

// Find returns the matching entries with the highest IDs, highest first, and
// whether there are more.
func (s *Store) Find(q Query) (found []Entry, more bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var matching []int
	for i, e := range s.entries {
		if (q.Before == 0 || e.ID < q.Before) && q.matches(e.Entry) {
			matching = append(matching, i)
		}
	}
	slices.SortFunc(matching, func(a, b int) int { return cmp.Compare(s.entries[b].ID, s.entries[a].ID) })
	if q.Limit != 0 && len(matching) > q.Limit {
		matching, more = matching[:q.Limit], true
	}
	for _, i := range matching {
		found = append(found, s.entries[i].Entry)
	}
	return found, more
}

// Latest returns the time of the latest entry, or the zero time without one.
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
	s.entries, s.lastID, s.size = restored.entries, restored.lastID, restored.size
}
